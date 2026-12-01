package mrrhistory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
)

// MRR causes: why a subscription's MRR changed.
const (
	CauseSubscribed       = "subscribed"
	CauseResumed          = "resumed"
	CauseRenewed          = "renewed"
	CausePriceChange      = "price_change"
	CauseSeatChange       = "seat_change"
	CauseCanceled         = "canceled"
	CauseMerchantCanceled = "merchant_canceled"
	CauseExpired          = "expired"
	CauseChargeback       = "chargeback"
	CauseUpgrade          = "upgrade"
	CausePrune            = "prune"
	CauseUndo             = "undo"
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

// Change is one write of a subscription row: Old before it (nil on insert),
// New after it.
type Change struct {
	Old, New *gen.BillingSubscription
	// Undo restores what a destructive run removed: its MRR moves as a
	// correction.
	Undo bool
}

// ErrNoTransaction refuses MRR work outside the transaction of the write
// that caused it.
var ErrNoTransaction = errors.New("mrr: a subscription's MRR is written in the transaction of its change")

// Track records what a subscription's write changed of its MRR, in q's
// transaction: its level now, and its customer's movements and risk episodes
// before the transaction commits. Every writer of a subscription calls it.
func Track(ctx context.Context, q *gen.Queries, old, new *gen.BillingSubscription, undo bool) error {
	return TrackAll(ctx, q, []Change{{Old: old, New: new, Undo: undo}})
}

// TrackAll is Track for several writes, in order.
func TrackAll(ctx context.Context, q *gen.Queries, changes []Change) error {
	var work []levelWork
	for _, c := range changes {
		if c.New == nil {
			continue
		}
		if cause, ok := changeCause(c); ok {
			work = append(work, levelWork{sub: c.New, at: changedAt(c.New, cause), cause: cause})
		}
	}
	changed, err := writeLevels(ctx, q, work)
	if err != nil {
		return err
	}
	for _, merchant := range sortedKeys(changed) {
		if err := settleLater(ctx, q, merchant, sortedKeys(changed[merchant])); err != nil {
			return err
		}
	}
	return nil
}

// changedAt is when a write moved s's MRR: the write, but a subscription adds
// from its start, which its provider may date before the write recorded it
// (a provider's sale, a read), as a read's history does.
func changedAt(s *gen.BillingSubscription, cause string) time.Time {
	if cause == CauseSubscribed && s.StartedAt != nil && s.StartedAt.Before(s.UpdatedAt) {
		return *s.StartedAt
	}
	return s.UpdatedAt
}

// refresh recomputes the named subscriptions' levels at at, as their own
// writer would, and answers the customers whose rows its movements or
// episodes have yet to count.
func refresh(ctx context.Context, q *gen.Queries, merchant uuid.UUID, subs []gen.BillingSubscription, at time.Time) ([]uuid.UUID, error) {
	work := make([]levelWork, 0, len(subs))
	for i := range subs {
		if subs[i].PriceID != nil && subs[i].MerchantID == merchant {
			work = append(work, levelWork{sub: &subs[i], at: at, cause: CauseRenewed})
		}
	}
	changed, err := writeLevels(ctx, q, work)
	return sortedKeys(changed[merchant]), err
}

// changeCause is why c moves MRR, and whether it can: the subscription has a
// price, and its write changed what its MRR reads (a canceled row whose end
// no source dated moves nothing until the end is dated).
func changeCause(c Change) (string, bool) {
	o, n := c.Old, c.New
	if n.PriceID == nil {
		return "", false
	}
	if endUnknown(n) && (o == nil || endUnknown(o)) {
		return "", false
	}
	if o != nil && !levelInputsDiffer(o, n) {
		// A read that makes an unverified subscription unconfirmed changes
		// its risk alone.
		if o.Status == n.Status && !sameString(o.UnverifiedReason, n.UnverifiedReason) {
			return CauseRenewed, true
		}
		return "", false
	}
	switch {
	case c.Undo:
		return CauseUndo, true
	case o != nil && !sameTime(o.DeletedAt, n.DeletedAt):
		if n.DeletedAt == nil {
			return CauseUndo, true
		}
		return CausePrune, true
	case n.Status == "canceled":
		return CancelCause(n.CancelType), true
	case o == nil || o.StartedAt == nil:
		return CauseSubscribed, true
	case !sameUUID(o.PriceID, n.PriceID):
		return CausePriceChange, true
	case !sameInt32(o.Quantity, n.Quantity):
		return CauseSeatChange, true
	case o.Status == "canceled":
		return CauseResumed, true
	case o.Status == "pending":
		return CauseSubscribed, true
	}
	return CauseRenewed, true
}

// levelInputsDiffer reports a change of anything a subscription's MRR reads.
func levelInputsDiffer(o, n *gen.BillingSubscription) bool {
	return o.Status != n.Status || !sameUUID(o.PriceID, n.PriceID) || o.ProductID != n.ProductID || !sameInt32(o.Quantity, n.Quantity) ||
		!sameTime(o.StartedAt, n.StartedAt) || !sameTime(o.EndedAt, n.EndedAt) || !sameTime(o.CurrentPeriodStartsAt, n.CurrentPeriodStartsAt) ||
		!sameTime(o.CurrentPeriodEndsAt, n.CurrentPeriodEndsAt) || !sameTime(o.DeletedAt, n.DeletedAt) || !sameString(o.CancelType, n.CancelType)
}

// endUnknown is a canceled subscription whose end no source dated: it adds
// nothing until one does.
func endUnknown(s *gen.BillingSubscription) bool { return s.Status == "canceled" && s.EndedAt == nil }

// levelWork is one subscription's level to compute at an instant.
type levelWork struct {
	sub   *gen.BillingSubscription
	at    time.Time
	cause string
}

// mrrRow is a subscription_mrr row as its writer encodes it.
type mrrRow struct {
	SubscriptionID    uuid.UUID  `json:"subscription_id"`
	CustomerID        uuid.UUID  `json:"customer_id"`
	Currency          string     `json:"currency"`
	ProductID         uuid.UUID  `json:"product_id"`
	PriceID           uuid.UUID  `json:"price_id"`
	MRR               int64      `json:"mrr"`
	EndsAt            *time.Time `json:"ends_at"`
	ChangedAt         time.Time  `json:"changed_at"`
	Cause             string     `json:"cause"`
	RecordedCurrency  string     `json:"recorded_currency"`
	RecordedProductID uuid.UUID  `json:"recorded_product_id"`
	RecordedPriceID   uuid.UUID  `json:"recorded_price_id"`
	RecordedMRR       int64      `json:"recorded_mrr"`
	RecordedEndsAt    *time.Time `json:"recorded_ends_at"`
	Risk              []string   `json:"risk"`
	RecordedRisk      []string   `json:"recorded_risk"`
	RiskChangedAt     *time.Time `json:"risk_changed_at"`
}

func rowOf(m gen.BillingSubscriptionMrr) mrrRow {
	return mrrRow{SubscriptionID: m.SubscriptionID, CustomerID: m.CustomerID, Currency: m.Currency, ProductID: m.ProductID, PriceID: m.PriceID,
		MRR: m.Mrr, EndsAt: m.EndsAt, ChangedAt: m.ChangedAt, Cause: m.Cause, RecordedCurrency: m.RecordedCurrency,
		RecordedProductID: m.RecordedProductID, RecordedPriceID: m.RecordedPriceID, RecordedMRR: m.RecordedMrr, RecordedEndsAt: m.RecordedEndsAt,
		Risk: nonNil(m.Risk), RecordedRisk: nonNil(m.RecordedRisk), RiskChangedAt: m.RiskChangedAt}
}

// levelDirty reports a change of what the row adds that its movements have
// not counted.
func (r *mrrRow) levelDirty() bool {
	return r.Currency != r.RecordedCurrency || r.ProductID != r.RecordedProductID || r.PriceID != r.RecordedPriceID ||
		r.MRR != r.RecordedMRR || !sameTime(r.EndsAt, r.RecordedEndsAt)
}

// riskDirty reports a change of its reasons its episodes have not recorded.
func (r *mrrRow) riskDirty() bool { return !slices.Equal(r.Risk, r.RecordedRisk) }

// writeLevels computes each subscription's level and writes the rows that
// changed. It answers, by merchant, the customers whose rows their movements
// or risk episodes have yet to count.
func writeLevels(ctx context.Context, q *gen.Queries, work []levelWork) (map[uuid.UUID]map[uuid.UUID]bool, error) {
	changed := map[uuid.UUID]map[uuid.UUID]bool{}
	if len(work) == 0 {
		return changed, nil
	}
	if _, ok := q.DBTX().(pgx.Tx); !ok {
		return nil, ErrNoTransaction
	}
	byMerchant := map[uuid.UUID][]levelWork{}
	for _, w := range work {
		byMerchant[w.sub.MerchantID] = append(byMerchant[w.sub.MerchantID], w)
	}
	for _, merchant := range sortedKeys(byMerchant) {
		customers, err := writeMerchantLevels(ctx, q, merchant, byMerchant[merchant])
		if err != nil {
			return nil, err
		}
		if len(customers) > 0 {
			changed[merchant] = customers
		}
	}
	return changed, nil
}

func writeMerchantLevels(ctx context.Context, q *gen.Queries, merchant uuid.UUID, work []levelWork) (map[uuid.UUID]bool, error) {
	subIDs, priceIDs := make([]uuid.UUID, 0, len(work)), make([]uuid.UUID, 0, len(work))
	for _, w := range work {
		subIDs = append(subIDs, w.sub.ID)
		priceIDs = append(priceIDs, *w.sub.PriceID)
	}
	prevRows, err := q.ListSubscriptionMRRForUpdate(ctx, gen.ListSubscriptionMRRForUpdateParams{MerchantID: merchant, SubscriptionIds: sortedUnique(subIDs)})
	if err != nil {
		return nil, fmt.Errorf("mrr: read levels: %w", err)
	}
	prev := make(map[uuid.UUID]*mrrRow, len(prevRows))
	for _, m := range prevRows {
		r := rowOf(m)
		prev[m.SubscriptionID] = &r
	}
	prices, err := loadPrices(ctx, q, merchant, priceIDs)
	if err != nil {
		return nil, err
	}
	versions, err := loadVersions(ctx, q, merchant, subIDs)
	if err != nil {
		return nil, err
	}
	written := map[uuid.UUID]*mrrRow{}
	var order []uuid.UUID
	for _, w := range work {
		p, ok := prices[*w.sub.PriceID]
		if !ok {
			continue
		}
		at := truncate(w.at)
		next, changed := level(w.sub, p, termsAt(versions[w.sub.ID], p.ID, at), prev[w.sub.ID], at, w.cause)
		if !changed {
			continue
		}
		prev[w.sub.ID] = next
		if _, seen := written[w.sub.ID]; !seen {
			order = append(order, w.sub.ID)
		}
		written[w.sub.ID] = next
	}
	if len(order) == 0 {
		return nil, nil
	}
	rows := make([]*mrrRow, 0, len(order))
	customers := map[uuid.UUID]bool{}
	for _, id := range order {
		r := written[id]
		rows = append(rows, r)
		if r.levelDirty() || r.riskDirty() {
			customers[r.CustomerID] = true
		}
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	if err := q.PutSubscriptionMRR(ctx, gen.PutSubscriptionMRRParams{MerchantID: merchant, Rows: body}); err != nil {
		return nil, fmt.Errorf("mrr: write levels: %w", err)
	}
	return customers, nil
}

// level is what s adds to MRR at at on its provider terms t (nil without),
// from prev (nil before its first), and whether the row changes.
func level(s *gen.BillingSubscription, p *gen.BillingPrice, t *Terms, prev *mrrRow, at time.Time, cause string) (*mrrRow, bool) {
	live := false
	var ends *time.Time
	// One whose start no source recorded adds nothing until a read of its
	// provider states it.
	if s.DeletedAt == nil && s.StartedAt != nil {
		if s.Status == "canceled" {
			// A cancellation at period end adds until it ends; an end no
			// source dated adds nothing until it is dated; one replaced by
			// its upgrade leaves at once.
			ends = s.EndedAt
			live = (s.CancelType == nil || *s.CancelType != "upgrade") && ends != nil && ends.After(at)
		} else {
			live = s.Status == "active" || s.Status == "past_due" || s.Status == "awaiting_method" || s.Status == "unverified"
		}
		// A trial adds from its conversion: the first renewal of a price
		// with a trial phase. Only one known to be in its first period (or
		// before any) is in its trial.
		if live && p.TrialDurationHours != nil &&
			(s.CurrentPeriodStartsAt == nil && s.CurrentPeriodEndsAt == nil || s.CurrentPeriodStartsAt != nil && !s.CurrentPeriodStartsAt.After(*s.StartedAt)) {
			live = false
		}
	}
	var amount int64
	if live {
		amount = TermsMRR(s, p, t)
	} else {
		ends = nil
	}
	var prevRisk []string
	if prev != nil {
		prevRisk = prev.Risk
	}
	next := mrrRow{SubscriptionID: s.ID, CustomerID: s.CustomerID, Currency: TermsCurrency(p, t), ProductID: s.ProductID, PriceID: *s.PriceID,
		MRR: amount, EndsAt: truncatePtr(ends), Risk: riskReasons(s, amount, prevRisk)}
	// An end that has come is history: until the subscription adds MRR
	// again its row keeps what it added and when that ended, which a
	// settlement dated before the end writes again.
	if !live && prev != nil && prev.EndsAt != nil && !prev.EndsAt.After(at) && !endUnknown(s) {
		next.Currency, next.ProductID, next.PriceID, next.MRR, next.EndsAt = prev.Currency, prev.ProductID, prev.PriceID, prev.MRR, prev.EndsAt
	}
	if prev == nil {
		next.ChangedAt, next.Cause = at, cause
		next.RecordedCurrency, next.RecordedProductID, next.RecordedPriceID, next.RecordedRisk = next.Currency, next.ProductID, next.PriceID, []string{}
		if len(next.Risk) > 0 {
			next.RiskChangedAt = &at
		}
		return &next, true
	}
	levelChanged := next.Currency != prev.Currency || next.ProductID != prev.ProductID || next.PriceID != prev.PriceID ||
		next.MRR != prev.MRR || !sameTime(next.EndsAt, prev.EndsAt)
	riskChanged := !slices.Equal(next.Risk, prev.Risk)
	if !levelChanged && !riskChanged {
		return prev, false
	}
	next.RecordedCurrency, next.RecordedProductID, next.RecordedPriceID = prev.RecordedCurrency, prev.RecordedProductID, prev.RecordedPriceID
	next.RecordedMRR, next.RecordedEndsAt, next.RecordedRisk = prev.RecordedMRR, prev.RecordedEndsAt, prev.RecordedRisk
	next.ChangedAt, next.Cause, next.RiskChangedAt = prev.ChangedAt, prev.Cause, prev.RiskChangedAt
	if levelChanged {
		next.ChangedAt, next.Cause = at, cause
	}
	if riskChanged {
		t := at
		if prev.RiskChangedAt != nil && prev.RiskChangedAt.After(t) {
			t = *prev.RiskChangedAt
		}
		next.RiskChangedAt = &t
	}
	return &next, true
}

// riskReasons is why s's MRR is at risk from its status, in order: past due,
// needing a payment method, unconfirmed by a read (awaiting its provider is
// our stale record, not the merchant's risk). Canceled at its period end it
// keeps its reasons until its MRR ends.
func riskReasons(s *gen.BillingSubscription, amount int64, prev []string) []string {
	switch {
	case amount == 0 || s.DeletedAt != nil:
		return []string{}
	case s.Status == "canceled":
		return nonNil(prev)
	case s.Status == "past_due":
		return []string{"past_due"}
	case s.Status == "awaiting_method":
		return []string{"needs_payment_method"}
	case s.Status == "unverified" && s.UnverifiedReason != nil && *s.UnverifiedReason == "unconfirmed":
		return []string{"unverified"}
	}
	return []string{}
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
