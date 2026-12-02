package mrrhistory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
)

// MRR causes: why a subscription's MRR changed. A level row carries the
// first six; an end, the cause of its cancel type.
const (
	CauseSubscribed       = "subscribed"
	CauseResumed          = "resumed"
	CauseRenewed          = "renewed"
	CausePriceChange      = "price_change"
	CauseSeatChange       = "seat_change"
	CausePrune            = "prune"
	CauseCanceled         = "canceled"
	CauseMerchantCanceled = "merchant_canceled"
	CauseExpired          = "expired"
	CauseChargeback       = "chargeback"
	CauseUpgrade          = "upgrade"
	CauseUnknown          = "unknown"
)

// CancelCause is the MRR cause of a cancel type: expired is a failed payment
// (dunning, a decline, a lapse, an abandoned first payment); unknown is an
// end no one recorded a reason for.
func CancelCause(cancelType *string) string {
	if cancelType == nil {
		return CauseUnknown
	}
	switch *cancelType {
	case "user":
		return CauseCanceled
	case "merchant":
		return CauseMerchantCanceled
	case "chargeback":
		return CauseChargeback
	case "upgrade":
		return CauseUpgrade
	case "expired", "abandoned":
		return CauseExpired
	}
	return CauseUnknown
}

// ErrNoTransaction refuses MRR facts outside the transaction of the write
// that caused them.
var ErrNoTransaction = errors.New("mrr: a subscription's MRR is written in the transaction of its change")

// Who made a change: the origin, actor and, for a cancel, the staff
// member's or system's reason.
type Who struct {
	Origin, Actor, Reason string
}

type restateKey struct{}

// ForRestate marks the writes under ctx as a provider read's that its
// transaction then restates: they leave the subscription's level to the
// history Restate writes.
func ForRestate(ctx context.Context) context.Context {
	return context.WithValue(ctx, restateKey{}, true)
}

func forRestate(ctx context.Context) bool { v, _ := ctx.Value(restateKey{}).(bool); return v }

// Record writes what one write of a subscription changed of its MRR facts,
// in q's transaction under the row lock its writer holds: a level row when
// what it adds while live changed (two for a move to another product or
// currency), a cancel row when a cancel is decided, reversed or amended, and
// a risk row when the reason its MRR is at risk changed. old is the row
// before the write, nil for an insert. No row is dated before the
// subscription's latest fact: the lock orders its writes, whatever clock
// dated them. Nothing is written at an end: reads take it from the cancel
// row.
func Record(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, who Who) error {
	if s == nil || old != nil && !factsDiffer(old, s) && who.Reason == "" {
		return nil
	}
	if _, ok := q.DBTX().(pgx.Tx); !ok {
		return ErrNoTransaction
	}
	latest, err := q.LatestMRRLog(ctx, gen.LatestMRRLogParams{MerchantID: s.MerchantID, SubscriptionID: s.ID})
	if err != nil {
		return fmt.Errorf("mrr: read %s's facts: %w", s.ID, err)
	}
	last := map[string]*gen.LatestMRRLogRow{}
	for i := range latest {
		last[latest[i].Kind] = &latest[i]
	}
	var rows []logRow
	if s.PriceID != nil && !forRestate(ctx) {
		cur, ok, err := levelNow(ctx, q, s, s.UpdatedAt)
		if err != nil {
			return err
		}
		if ok {
			cause := causeOf(old, s)
			rows = append(rows, levelRows(s, prevLevel(last["level"]), cur, changedAt(s, cause), cause, false)...)
		}
	}
	if r, ok := cancelRow(s, last["cancel"], who); ok {
		rows = append(rows, r)
	}
	if r, ok := riskRow(s, last["risk"]); ok {
		rows = append(rows, r)
	}
	return appendRows(ctx, q, s.MerchantID, notBefore(rows, latest))
}

// notBefore dates rows no earlier than the latest of a subscription's facts.
func notBefore(rows []logRow, latest []gen.LatestMRRLogRow) []logRow {
	var floor time.Time
	for _, l := range latest {
		if l.OccurredAt.After(floor) {
			floor = l.OccurredAt
		}
	}
	for i := range rows {
		if rows[i].OccurredAt.Before(floor) {
			rows[i].OccurredAt = floor
		}
	}
	return rows
}

// CancelReason is the staff or system reason of the subscription's open
// cancel decision; nil without one.
func CancelReason(ctx context.Context, q *gen.Queries, merchant, subscription uuid.UUID) (*string, error) {
	latest, err := q.LatestMRRLog(ctx, gen.LatestMRRLogParams{MerchantID: merchant, SubscriptionID: subscription})
	if err != nil {
		return nil, err
	}
	for _, r := range latest {
		if r.Kind == "cancel" && r.Action != nil && *r.Action != "reversed" {
			return r.Reason, nil
		}
	}
	return nil, nil
}

// factsDiffer reports a change of anything the MRR facts read.
func factsDiffer(o, n *gen.BillingSubscription) bool {
	return o.Status != n.Status || !sameUUID(o.PriceID, n.PriceID) || o.ProductID != n.ProductID || !sameInt32(o.Quantity, n.Quantity) ||
		!sameTime(o.StartedAt, n.StartedAt) || !sameTime(o.EndedAt, n.EndedAt) || !sameTime(o.CurrentPeriodStartsAt, n.CurrentPeriodStartsAt) ||
		!sameTime(o.CurrentPeriodEndsAt, n.CurrentPeriodEndsAt) || !sameTime(o.DeletedAt, n.DeletedAt) || !sameString(o.CancelType, n.CancelType) ||
		!sameTime(o.CanceledAt, n.CanceledAt) || !sameString(o.UnverifiedReason, n.UnverifiedReason)
}

// level is what a subscription adds while live: in currency, for product,
// on price.
type level struct {
	currency       string
	product, price uuid.UUID
	mrr            int64
}

func (l level) sameKey(o level) bool { return l.currency == o.currency && l.product == o.product }

// prevLevel is the level the latest level row left; zero without one.
func prevLevel(r *gen.LatestMRRLogRow) level {
	if r == nil || r.Currency == nil || r.ProductID == nil || r.PriceID == nil || r.Mrr == nil {
		return level{}
	}
	return level{currency: *r.Currency, product: *r.ProductID, price: *r.PriceID, mrr: *r.Mrr}
}

// levelNow is what s adds while live at at, and whether its level is its
// writer's to record: a canceled subscription whose MRR has ended keeps the
// level it ended at.
func levelNow(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription, at time.Time) (level, bool, error) {
	if s.PriceID == nil || s.Status == "canceled" && s.DeletedAt == nil && !endAhead(s, at) {
		return level{}, false, nil
	}
	prices, err := loadPrices(ctx, q, s.MerchantID, []uuid.UUID{*s.PriceID})
	if err != nil {
		return level{}, false, err
	}
	p, ok := prices[*s.PriceID]
	if !ok {
		return level{}, false, nil
	}
	versions, err := loadVersions(ctx, q, s.MerchantID, []uuid.UUID{s.ID})
	if err != nil {
		return level{}, false, err
	}
	t := termsAt(versions[s.ID], p.ID, truncate(at))
	l := level{currency: TermsCurrency(p, t), product: s.ProductID, price: *s.PriceID}
	if adds(s, p) {
		l.mrr = TermsMRR(s, p, t)
	}
	return l, true, nil
}

// endAhead reports a cancel at period end whose end is after at; an upgrade
// leaves at once.
func endAhead(s *gen.BillingSubscription, at time.Time) bool {
	return s.EndedAt != nil && s.EndedAt.After(at) && (s.CancelType == nil || *s.CancelType != "upgrade")
}

// adds reports a subscription adding MRR while live: started, not pruned,
// in a status that bills (canceled, its end ahead, included), and past a
// trial. A price with a trial phase counts from the first renewal; only one
// known to be in its first period (or before any) is in its trial.
func adds(s *gen.BillingSubscription, p *gen.BillingPrice) bool {
	if s.DeletedAt != nil || s.StartedAt == nil {
		return false
	}
	switch s.Status {
	case "active", "past_due", "awaiting_method", "unverified", "canceled":
	default:
		return false
	}
	return p.TrialDurationHours == nil ||
		!(s.CurrentPeriodStartsAt == nil && s.CurrentPeriodEndsAt == nil || s.CurrentPeriodStartsAt != nil && !s.CurrentPeriodStartsAt.After(*s.StartedAt))
}

// causeOf is why a write moved a subscription's level.
func causeOf(o, n *gen.BillingSubscription) string {
	switch {
	case n.DeletedAt != nil:
		return CausePrune
	case o == nil || o.StartedAt == nil || o.Status == "pending":
		return CauseSubscribed
	case !sameUUID(o.PriceID, n.PriceID):
		return CausePriceChange
	case !sameInt32(o.Quantity, n.Quantity):
		return CauseSeatChange
	case o.Status == "canceled":
		return CauseResumed
	}
	return CauseRenewed
}

// changedAt is when a write moved s's level: the write, but a subscription
// adds from its start, which its provider may date before the write recorded
// it.
func changedAt(s *gen.BillingSubscription, cause string) time.Time {
	if cause == CauseSubscribed && s.StartedAt != nil && s.StartedAt.Before(s.UpdatedAt) {
		return *s.StartedAt
	}
	return s.UpdatedAt
}

// levelRows are the rows a change of level from prev to cur at at writes:
// one in place, or a leave of prev's product or currency and an entry into
// cur's.
func levelRows(s *gen.BillingSubscription, prev, cur level, at time.Time, cause string, imported bool) []logRow {
	row := func(l level, before, after int64) logRow {
		r := newRow(s, "level", at)
		r.Currency, r.ProductID, r.PriceID = &l.currency, &l.product, &l.price
		r.MRRBefore, r.MRR, r.Cause, r.Imported = &before, &after, &cause, &imported
		return r
	}
	var out []logRow
	switch {
	case prev.mrr == 0 && cur.mrr == 0:
	case cur.mrr == 0:
		out = append(out, row(prev, prev.mrr, 0))
	case prev.mrr == 0 || prev.sameKey(cur):
		if prev.mrr != cur.mrr {
			out = append(out, row(cur, prev.mrr, cur.mrr))
		}
	default:
		out = append(out, row(prev, prev.mrr, 0), row(cur, 0, cur.mrr))
	}
	return out
}

// cancelRow is the cancel row a write makes: a decision when it cancels, a
// reversal when a resume takes the open one back, an amendment when the
// open one's type, decision date, end or reason changed. None is overwritten.
func cancelRow(s *gen.BillingSubscription, prev *gen.LatestMRRLogRow, who Who) (logRow, bool) {
	canceled := s.Status == "canceled" && s.DeletedAt == nil
	open := prev != nil && prev.Action != nil && *prev.Action != "reversed"
	switch {
	case canceled && !open:
		return decision(s, "decided", s.UpdatedAt, who, nil), true
	case canceled:
		base := s.UpdatedAt
		if prev.DecidedAt != nil {
			base = *prev.DecidedAt
		}
		r := decision(s, "amended", base, who, prev.Reason)
		if sameString(r.CancelType, prev.CancelType) && sameTime(r.DecidedAt, prev.DecidedAt) && sameTime(r.EndsAt, prev.EndsAt) && sameString(r.Reason, prev.Reason) {
			return logRow{}, false
		}
		return r, true
	case open && s.DeletedAt == nil:
		r := newRow(s, "cancel", s.UpdatedAt)
		r.Action, r.Actor, r.Origin = text("reversed"), text(who.Actor), text(who.Origin)
		return r, true
	}
	return logRow{}, false
}

// decision is a cancel row stating s's cancel: decided as its source dates
// it, else by the earliest evidence (its end, or base), never after its end.
func decision(s *gen.BillingSubscription, action string, base time.Time, who Who, reason *string) logRow {
	cancelType := "unknown"
	if s.CancelType != nil {
		cancelType = *s.CancelType
	}
	at := base
	if s.CanceledAt != nil {
		at = *s.CanceledAt
	}
	if s.EndedAt != nil && s.EndedAt.Before(at) {
		at = *s.EndedAt
	}
	at = truncate(at)
	r := newRow(s, "cancel", s.UpdatedAt)
	r.Action, r.CancelType, r.DecidedAt, r.EndsAt = &action, &cancelType, &at, truncatePtr(s.EndedAt)
	r.Reason, r.Actor, r.Origin = text(who.Reason), text(who.Actor), text(who.Origin)
	if r.Reason == nil {
		r.Reason = reason
	}
	return r
}

// riskReason is why s's MRR is at risk from its status: past due, needing
// a payment method, unconfirmed by a read (awaiting its provider is our
// stale record, not the merchant's risk); nil when healthy.
func riskReason(s *gen.BillingSubscription) *string {
	switch {
	case s.Status == "past_due":
		return text("past_due")
	case s.Status == "awaiting_method":
		return text("needs_payment_method")
	case s.Status == "unverified" && s.UnverifiedReason != nil && *s.UnverifiedReason == "unconfirmed":
		return text("unverified")
	}
	return nil
}

// riskRow is the risk row a write makes when its reason changed. Canceled
// at its period end it keeps its reason until its MRR ends, and a pruned
// one adds none to keep.
func riskRow(s *gen.BillingSubscription, prev *gen.LatestMRRLogRow) (logRow, bool) {
	if s.DeletedAt != nil || s.Status == "canceled" {
		return logRow{}, false
	}
	reason := riskReason(s)
	var was *string
	if prev != nil {
		was = prev.RiskReason
	}
	if sameString(reason, was) {
		return logRow{}, false
	}
	r := newRow(s, "risk", s.UpdatedAt)
	r.RiskReason = reason
	return r, true
}

// logRow is an mrr_log row as its writer encodes it; ord is its place in
// the write, which its id follows.
type logRow struct {
	Ord            int        `json:"ord"`
	SubscriptionID uuid.UUID  `json:"subscription_id"`
	CustomerID     uuid.UUID  `json:"customer_id"`
	Kind           string     `json:"kind"`
	OccurredAt     time.Time  `json:"occurred_at"`
	Currency       *string    `json:"currency"`
	ProductID      *uuid.UUID `json:"product_id"`
	PriceID        *uuid.UUID `json:"price_id"`
	MRRBefore      *int64     `json:"mrr_before"`
	MRR            *int64     `json:"mrr"`
	Cause          *string    `json:"cause"`
	Imported       *bool      `json:"imported"`
	Returned       *bool      `json:"returned"`
	Action         *string    `json:"action"`
	CancelType     *string    `json:"cancel_type"`
	DecidedAt      *time.Time `json:"decided_at"`
	EndsAt         *time.Time `json:"ends_at"`
	Reason         *string    `json:"reason"`
	Actor          *string    `json:"actor"`
	Origin         *string    `json:"origin"`
	RiskReason     *string    `json:"risk_reason"`
}

func newRow(s *gen.BillingSubscription, kind string, at time.Time) logRow {
	return logRow{SubscriptionID: s.ID, CustomerID: s.CustomerID, Kind: kind, OccurredAt: truncate(at)}
}

// appendRows writes rows, in order, under the transaction's change id.
func appendRows(ctx context.Context, q *gen.Queries, merchant uuid.UUID, rows []logRow) error {
	if len(rows) == 0 {
		return nil
	}
	for i := range rows {
		rows[i].Ord = i
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if err := q.AppendMRRLog(ctx, gen.AppendMRRLogParams{MerchantID: merchant, Rows: body}); err != nil {
		return fmt.Errorf("mrr: write facts: %w", err)
	}
	return nil
}

func text(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func loadPrices(ctx context.Context, q *gen.Queries, merchant uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]*gen.BillingPrice, error) {
	rows, err := q.ListMRRPrices(ctx, gen.ListMRRPricesParams{MerchantID: merchant, Ids: sortedUnique(ids)})
	if err != nil {
		return nil, fmt.Errorf("mrr: read prices: %w", err)
	}
	out := make(map[uuid.UUID]*gen.BillingPrice, len(rows))
	for i := range rows {
		out[rows[i].ID] = &rows[i]
	}
	return out, nil
}

// version is one version of a subscription's provider terms: what its
// provider bills on price from its first due until the next one's.
type version struct {
	from  time.Time
	price uuid.UUID
	terms Terms
}

// inForce is the version of vs (in the order they govern) in force at at:
// the last one due by then, else the first.
func inForce(vs []version, at time.Time) *version {
	if len(vs) == 0 {
		return nil
	}
	in := &vs[0]
	for i := range vs {
		if !vs[i].from.After(at) {
			in = &vs[i]
		}
	}
	return in
}

// termsAt are a subscription's provider terms at at: the version of vs in
// force then, while it bills price; nil without.
func termsAt(vs []version, price uuid.UUID, at time.Time) *Terms {
	if v := inForce(vs, at); v != nil && v.price == price {
		return &v.terms
	}
	return nil
}

// loadVersions reads every version of the named subscriptions' provider
// terms, in the order they govern.
func loadVersions(ctx context.Context, q *gen.Queries, merchant uuid.UUID, ids []uuid.UUID) (map[uuid.UUID][]version, error) {
	rows, err := q.ListProviderTermVersions(ctx, gen.ListProviderTermVersionsParams{MerchantID: merchant, SubscriptionIds: sortedUnique(ids)})
	if err != nil {
		return nil, fmt.Errorf("mrr: read provider terms: %w", err)
	}
	out := map[uuid.UUID][]version{}
	for _, v := range rows {
		out[v.SubscriptionID] = append(out[v.SubscriptionID], version{from: v.FirstDueAt, price: v.PriceID,
			terms: termsOf(v.Amount, v.Currency, v.CadenceMonths, v.CadenceHours)})
	}
	return out, nil
}
