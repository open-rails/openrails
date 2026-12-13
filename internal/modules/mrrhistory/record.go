package mrrhistory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
)

// MRR causes: why a subscription's MRR changed. A level row carries one of
// the first eight; an end, the cause of its end reason.
const (
	CauseSubscribed       = "subscribed"
	CauseResumed          = "resumed"
	CauseRenewed          = "renewed"
	CausePriceChange      = "price_change"
	CauseSeatChange       = "seat_change"
	CausePrune            = "prune"
	CauseItemAdded        = "item_added"
	CauseItemRemoved      = "item_removed"
	CauseCanceled         = "canceled"
	CauseMerchantCanceled = "merchant_canceled"
	CauseExpired          = "expired"
	CauseChargeback       = "chargeback"
	CauseUpgrade          = "upgrade"
	CauseUnknown          = "unknown"
)

// CancelCause is the MRR cause of an end reason: expired is a failed payment
// (dunning, a decline, a lapse, an abandoned first payment); unknown is an
// end no one recorded a reason for.
func CancelCause(endReason *string) string {
	if endReason == nil {
		return CauseUnknown
	}
	switch *endReason {
	case "user":
		return CauseCanceled
	case "merchant", "refund":
		return CauseMerchantCanceled
	case "chargeback":
		return CauseChargeback
	case "upgrade":
		return CauseUpgrade
	case "dunning_exhausted", "unpaid_cutoff", "abandoned":
		return CauseExpired
	}
	return CauseUnknown
}

// ErrNoTransaction refuses MRR facts outside the transaction of the write
// that caused them.
var ErrNoTransaction = errors.New("mrr: a subscription's MRR is written in the transaction of its change")

// Who made a change: the origin, actor and, for a cancel, the staff
// member's or system's reason. DunningChanged forces risk-reason re-evaluation
// when a past_due subscription's derived dunning_state changed across the write.
type Who struct {
	Origin, Actor, Reason string
	DunningChanged        bool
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
// in q's transaction under the row lock its writer holds: item-scoped level
// rows when what any item adds while live changed (two for a move to another
// product or currency), a cancel row when a cancel is decided, reversed or
// amended, and a risk row when the reason its MRR is at risk changed. old is
// the row before the write, nil for an insert. No row is dated before the
// subscription's latest fact: the lock orders its writes, whatever clock
// dated them. Nothing is written at an end: reads take it from the cancel
// row.
func Record(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, who Who) error {
	if s == nil || old != nil && !factsDiffer(old, s) && !who.DunningChanged && who.Reason == "" {
		return nil
	}
	return record(ctx, q, old, s, s.UpdatedAt, who)
}

// RecordDunningRisk updates billing.mrr_log's risk reason for a past_due
// subscription whose derived dunning_state changed on billing.invoices without
// a billing.subscriptions row write.
func RecordDunningRisk(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription, dunningState string, at time.Time) error {
	if s == nil || s.DeletedAt != nil || s.Status == "ended" || s.CancelAtPeriodEnd {
		return nil
	}
	if _, ok := q.DBTX().(pgx.Tx); !ok {
		return ErrNoTransaction
	}
	if at.IsZero() {
		at = s.UpdatedAt
	}
	latest, err := q.LatestMRRLog(ctx, gen.LatestMRRLogParams{MerchantID: s.MerchantID, SubscriptionID: s.ID})
	if err != nil {
		return fmt.Errorf("mrr: read %s's risk facts: %w", s.ID, err)
	}
	var lastRisk *gen.LatestMRRLogRow
	for i := range latest {
		if latest[i].Kind == "risk" {
			lastRisk = &latest[i]
		}
	}
	reason := riskReasonForDunning(s.Status, dunningState)
	var was *string
	if lastRisk != nil {
		was = lastRisk.RiskReason
	}
	if sameString(reason, was) {
		return nil
	}
	r := newRow(s, "risk", at)
	r.RiskReason = reason
	return appendRows(ctx, q, s.MerchantID, notBefore([]logRow{r}, latest))
}

// RecordUnverifiedRisk enters or exits the 'unverified' risk case in
// billing.mrr_log for subscriptions whose provider read parked as inconclusive
// (enter=true) or settled conclusively (enter=false). A subscription already
// carrying a status risk reason (past_due / needs_payment_method) keeps it;
// ended, period-end canceled, or deleted rows are skipped.
func RecordUnverifiedRisk(ctx context.Context, q *gen.Queries, merchant uuid.UUID, ids []uuid.UUID, enter bool, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	if _, ok := q.DBTX().(pgx.Tx); !ok {
		return ErrNoTransaction
	}
	subs, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: merchant, Ids: sortedUnique(ids)})
	if err != nil {
		return fmt.Errorf("mrr: lock subscriptions for unverified risk: %w", err)
	}
	var out []logRow
	for i := range subs {
		s := &subs[i]
		if s.DeletedAt != nil || s.Status == "ended" || s.CancelAtPeriodEnd {
			continue
		}
		if s.Status == "past_due" {
			continue
		}
		latest, err := q.LatestMRRLog(ctx, gen.LatestMRRLogParams{MerchantID: merchant, SubscriptionID: s.ID})
		if err != nil {
			return fmt.Errorf("mrr: read %s's risk facts: %w", s.ID, err)
		}
		var lastRisk *gen.LatestMRRLogRow
		for j := range latest {
			if latest[j].Kind == "risk" {
				lastRisk = &latest[j]
			}
		}
		var was *string
		if lastRisk != nil {
			was = lastRisk.RiskReason
		}
		var want *string
		if enter {
			want = text("unverified")
		}
		if sameString(want, was) {
			continue
		}
		r := newRow(s, "risk", at)
		r.RiskReason = want
		out = append(out, notBefore([]logRow{r}, latest)...)
	}
	return appendRows(ctx, q, merchant, out)
}

// RecordItems records item-level MRR diffs for s at instant at in q's
// transaction even when no column on billing.subscriptions itself changed
// (for example, adding, updating, or removing an add-on item). If at is zero,
// s.UpdatedAt is used.
func RecordItems(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription, at time.Time, who Who) error {
	if s == nil {
		return nil
	}
	if at.IsZero() {
		at = s.UpdatedAt
	}
	return record(ctx, q, s, s, at, who)
}

func record(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, at time.Time, who Who) error {
	if _, ok := q.DBTX().(pgx.Tx); !ok {
		return ErrNoTransaction
	}
	latest, err := q.LatestMRRLog(ctx, gen.LatestMRRLogParams{MerchantID: s.MerchantID, SubscriptionID: s.ID})
	if err != nil {
		return fmt.Errorf("mrr: read %s's facts: %w", s.ID, err)
	}
	lastLevel := map[uuid.UUID]*gen.LatestMRRLogRow{}
	var lastCancel, lastRisk *gen.LatestMRRLogRow
	for i := range latest {
		r := &latest[i]
		switch r.Kind {
		case "level":
			if r.SubscriptionItemID != nil {
				lastLevel[*r.SubscriptionItemID] = r
			}
		case "cancel":
			lastCancel = r
		case "risk":
			lastRisk = r
		}
	}
	var rows []logRow
	endedBackfill := s.Status == "ended" && s.DeletedAt == nil && !endAhead(s, at) &&
		len(lastLevel) == 0 && s.PriceID != nil && s.StartedAt != nil && s.EndedAt != nil && endOf(s).After(*s.StartedAt)
	if !forRestate(ctx) && (!(s.Status == "ended" && s.DeletedAt == nil && !endAhead(s, at)) || endedBackfill) {
		levelOut, err := recordItemLevels(ctx, q, old, s, at, lastLevel)
		if err != nil {
			return err
		}
		rows = append(rows, levelOut...)
	}
	if r, ok := cancelRow(s, lastCancel, who); ok {
		rows = append(rows, r)
	}
	if r, ok, err := riskRow(ctx, q, s, lastRisk); err != nil {
		return err
	} else if ok {
		rows = append(rows, r)
	}
	return appendRows(ctx, q, s.MerchantID, notBefore(rows, latest))
}

func recordItemLevels(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription, at time.Time, lastLevel map[uuid.UUID]*gen.LatestMRRLogRow) ([]logRow, error) {
	items, err := ensureLiveItemsForMRR(ctx, q, old, s)
	if err != nil {
		return nil, err
	}
	priceIDs := make([]uuid.UUID, 0, len(items))
	hasPrimaryPrice := false
	for i := range items {
		if items[i].PriceID != nil {
			priceIDs = append(priceIDs, *items[i].PriceID)
			if items[i].IsPrimary {
				hasPrimaryPrice = true
			}
		}
	}
	var prices map[uuid.UUID]*gen.BillingPrice
	if len(priceIDs) > 0 {
		prices, err = loadPrices(ctx, q, s.MerchantID, priceIDs)
		if err != nil {
			return nil, err
		}
	}
	var versions map[uuid.UUID][]version
	if hasPrimaryPrice {
		versions, err = loadVersions(ctx, q, s.MerchantID, []uuid.UUID{s.ID})
		if err != nil {
			return nil, err
		}
	}
	var rows []logRow
	liveByID := make(map[uuid.UUID]struct{}, len(items))
	adding := adds(s)
	atTrunc := truncate(at)
	termsAtTime := atTrunc
	if s.Status == "ended" && !endAhead(s, at) && s.StartedAt != nil {
		termsAtTime = truncate(*s.StartedAt)
	}
	for i := range items {
		item := &items[i]
		liveByID[item.ID] = struct{}{}
		prev := prevLevel(lastLevel[item.ID])
		var cur level
		if item.PriceID != nil {
			p, ok := prices[*item.PriceID]
			if !ok {
				continue
			}
			var t *Terms
			if item.IsPrimary {
				t = termsAt(versions[s.ID], p.ID, termsAtTime)
			}
			cur = level{currency: TermsCurrency(p, t), product: item.ProductID, price: *item.PriceID}
			if adding {
				cur.mrr = ItemTermsMRR(item.Quantity, p, t)
			}
		}
		cause := itemCause(old, s, item, prev, cur)
		if item.IsPrimary && lastLevel[item.ID] == nil && prev.mrr == 0 && cur.mrr > 0 && s.DeletedAt == nil {
			cause = CauseSubscribed
		}
		rows = append(rows, levelRows(s, item.ID, prev, cur, changedAt(s, cause, at), cause, false)...)
	}
	// Any item with a prior MRR level that is no longer live (soft-removed)
	// leaves MRR in the same transaction change_id.
	var removedIDs []uuid.UUID
	for id, row := range lastLevel {
		if _, ok := liveByID[id]; !ok && prevLevel(row).mrr > 0 {
			removedIDs = append(removedIDs, id)
		}
	}
	slices.SortFunc(removedIDs, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	for _, id := range removedIDs {
		prev := prevLevel(lastLevel[id])
		cause := CauseItemRemoved
		if s.DeletedAt != nil {
			cause = CausePrune
		}
		rows = append(rows, levelRows(s, id, prev, level{}, at, cause, false)...)
	}
	return rows, nil
}

// ensureLiveItemsForMRR loads s's live subscription items and guarantees the
// primary item exists and matches s's primary columns (protecting callers that
// updated billing.subscriptions directly in a transaction before Record).
func ensureLiveItemsForMRR(ctx context.Context, q *gen.Queries, old, s *gen.BillingSubscription) ([]gen.BillingSubscriptionItem, error) {
	items, err := q.ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{MerchantID: s.MerchantID, SubscriptionID: s.ID})
	if err != nil {
		return nil, fmt.Errorf("mrr: read %s's items: %w", s.ID, err)
	}
	var primary *gen.BillingSubscriptionItem
	for i := range items {
		if items[i].IsPrimary {
			primary = &items[i]
			break
		}
	}
	needsSync := primary == nil || (primary != nil && primaryOutOfSync(primary, s) && (old == nil || primaryFieldsDiffer(old, s)))
	if !needsSync {
		return items, nil
	}
	if _, err := syncPrimaryItemForMRR(ctx, q, s); err != nil {
		return nil, err
	}
	items, err = q.ListLiveSubscriptionItems(ctx, gen.ListLiveSubscriptionItemsParams{MerchantID: s.MerchantID, SubscriptionID: s.ID})
	if err != nil {
		return nil, fmt.Errorf("mrr: reload %s's items: %w", s.ID, err)
	}
	return items, nil
}

func primaryFieldsDiffer(o, n *gen.BillingSubscription) bool {
	return o.ProductID != n.ProductID || !sameUUID(o.PriceID, n.PriceID) || !sameInt32(o.Quantity, n.Quantity) || !sameString(o.TierGroup, n.TierGroup)
}

func primaryOutOfSync(p *gen.BillingSubscriptionItem, s *gen.BillingSubscription) bool {
	if p.ProductID != s.ProductID || !sameUUID(p.PriceID, s.PriceID) {
		return true
	}
	if s.CollectionPolicy == "provider" && s.Rail == "stripe" {
		return false
	}
	return !sameInt32(p.Quantity, s.Quantity)
}

func syncPrimaryItemForMRR(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription) (gen.BillingSubscriptionItem, error) {
	item, err := q.UpsertPrimarySubscriptionItem(ctx, gen.UpsertPrimarySubscriptionItemParams{
		MerchantID:                    s.MerchantID,
		SubscriptionID:                s.ID,
		CustomerID:                    s.CustomerID,
		ProductID:                     s.ProductID,
		PriceID:                       s.PriceID,
		TierGroup:                     s.TierGroup,
		Quantity:                      s.Quantity,
		AccessDurationHoursSnapshot:   s.AccessDurationHoursSnapshot,
		ProviderAccessDefaultSnapshot: s.ProviderAccessDefaultSnapshot,
		PendingPriceID:                s.PendingPriceID,
		PendingQuantity:               s.PendingQuantity,
		PendingEffectiveAt:            s.PendingEffectiveAt,
		PendingAt:                     s.PendingAt,
		CreatedAt:                     s.CreatedAt,
		UpdatedAt:                     s.UpdatedAt,
	})
	if err != nil {
		return gen.BillingSubscriptionItem{}, fmt.Errorf("mrr: ensure primary item for %s: %w", s.ID, err)
	}
	return item, nil
}

func itemCause(o, n *gen.BillingSubscription, item *gen.BillingSubscriptionItem, prev, cur level) string {
	if n.DeletedAt != nil {
		return CausePrune
	}
	if item.IsPrimary {
		return causeOf(o, n)
	}
	switch {
	case prev.mrr == 0 && cur.mrr > 0:
		if o == nil || o.StartedAt == nil {
			return CauseSubscribed
		}
		if (o.Status == "ended" || o.CancelAtPeriodEnd) && n.Status != "ended" && !n.CancelAtPeriodEnd {
			return CauseResumed
		}
		return CauseItemAdded
	case prev.mrr > 0 && cur.mrr == 0:
		return CauseItemRemoved
	case prev.price != cur.price:
		return CausePriceChange
	default:
		return CauseSeatChange
	}
}

// notBefore dates rows no earlier than the latest of a subscription's facts,
// except an item's first subscribed level entry when no prior level row exists
// for that item (so a risk or cancel row recorded before the price/start arrived
// never clamps the initial subscription start forward).
func notBefore(rows []logRow, latest []gen.LatestMRRLogRow) []logRow {
	var floor time.Time
	hasLevel := map[uuid.UUID]bool{}
	for _, l := range latest {
		if l.OccurredAt.After(floor) {
			floor = l.OccurredAt
		}
		if l.Kind == "level" && l.SubscriptionItemID != nil {
			hasLevel[*l.SubscriptionItemID] = true
		}
	}
	for i := range rows {
		r := &rows[i]
		if r.Kind == "level" && r.SubscriptionItemID != nil && !hasLevel[*r.SubscriptionItemID] &&
			r.Cause != nil && *r.Cause == CauseSubscribed && r.MRRBefore != nil && *r.MRRBefore == 0 {
			continue
		}
		if r.OccurredAt.Before(floor) {
			r.OccurredAt = floor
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
	return o.Status != n.Status || o.CancelAtPeriodEnd != n.CancelAtPeriodEnd || !sameUUID(o.PriceID, n.PriceID) || o.ProductID != n.ProductID || !sameInt32(o.Quantity, n.Quantity) ||
		!sameTime(o.StartedAt, n.StartedAt) || !sameTime(o.EndedAt, n.EndedAt) || !sameTime(o.CurrentPeriodStartsAt, n.CurrentPeriodStartsAt) ||
		!sameTime(o.CurrentPeriodEndsAt, n.CurrentPeriodEndsAt) || !sameTime(o.DeletedAt, n.DeletedAt) || !sameString(o.EndReason, n.EndReason) ||
		!sameTime(o.CanceledAt, n.CanceledAt)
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
func levelNow(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription, primaryQty *int32, at time.Time) (level, bool, error) {
	if s.PriceID == nil || s.Status == "ended" && s.DeletedAt == nil && !endAhead(s, at) {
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
	if adds(s) {
		qty := s.Quantity
		if qty == nil {
			qty = primaryQty
		}
		l.mrr = ItemTermsMRR(qty, p, t)
	}
	return l, true, nil
}

// endAhead reports a cancel at period end whose end is after at; an upgrade
// leaves at once.
func endAhead(s *gen.BillingSubscription, at time.Time) bool {
	return s.EndedAt != nil && s.EndedAt.After(at) && (s.EndReason == nil || *s.EndReason != "upgrade")
}

// adds reports a subscription adding MRR while live: started, not pruned and
// in a status that bills (canceled, its end ahead, included).
func adds(s *gen.BillingSubscription) bool {
	if s.DeletedAt != nil || s.StartedAt == nil {
		return false
	}
	switch s.Status {
	case "active", "past_due", "ended":
		return true
	}
	return false
}

// causeOf is why a write moved a subscription's level.
func causeOf(o, n *gen.BillingSubscription) string {
	switch {
	case n.DeletedAt != nil:
		return CausePrune
	case o == nil || o.StartedAt == nil:
		return CauseSubscribed
	case !sameUUID(o.PriceID, n.PriceID):
		return CausePriceChange
	case !sameInt32(o.Quantity, n.Quantity):
		return CauseSeatChange
	case (o.Status == "ended" || o.CancelAtPeriodEnd) && n.Status != "ended" && !n.CancelAtPeriodEnd:
		return CauseResumed
	}
	return CauseRenewed
}

// changedAt is when a write moved s's level: at, but a subscription adds from
// its start, which its provider may date before the write recorded it.
func changedAt(s *gen.BillingSubscription, cause string, at time.Time) time.Time {
	if cause == CauseSubscribed && s.StartedAt != nil && s.StartedAt.Before(at) {
		return *s.StartedAt
	}
	return at
}

// levelRows are the rows a change of level for itemID from prev to cur at at
// writes: one in place, or a leave of prev's product or currency and an entry
// into cur's.
func levelRows(s *gen.BillingSubscription, itemID uuid.UUID, prev, cur level, at time.Time, cause string, imported bool) []logRow {
	row := func(l level, before, after int64) logRow {
		r := newRow(s, "level", at)
		id := itemID
		r.SubscriptionItemID = &id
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
	canceled := (s.Status == "ended" || s.CancelAtPeriodEnd) && s.DeletedAt == nil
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
		if sameString(r.EndReason, prev.EndReason) && sameTime(r.DecidedAt, prev.DecidedAt) && sameTime(r.EndsAt, prev.EndsAt) && sameString(r.Reason, prev.Reason) {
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
	endReason := "unknown"
	if s.EndReason != nil {
		endReason = *s.EndReason
	}
	endsAt := s.EndedAt
	if endsAt == nil && s.CancelAtPeriodEnd {
		endsAt = s.CurrentPeriodEndsAt
	}
	at := base
	if s.CanceledAt != nil {
		at = *s.CanceledAt
	}
	if endsAt != nil && endsAt.Before(at) {
		at = *endsAt
	}
	at = truncate(at)
	occurredAt := s.UpdatedAt
	if action == "decided" && at.Before(occurredAt) {
		occurredAt = at
	}
	r := newRow(s, "cancel", occurredAt)
	r.Action, r.EndReason, r.DecidedAt, r.EndsAt = &action, &endReason, &at, truncatePtr(endsAt)
	r.Reason, r.Actor, r.Origin = text(who.Reason), text(who.Actor), text(who.Origin)
	if r.Reason == nil {
		r.Reason = reason
	}
	return r
}

// riskReasonForDunning maps status and derived dunning_state to an MRR risk reason.
func riskReasonForDunning(status, dunningState string) *string {
	switch {
	case status == "past_due" && dunningState == string(models.DunningStateAwaitingMethod):
		return text("needs_payment_method")
	case status == "past_due":
		return text("past_due")
	}
	return nil
}

// riskReason is why s's MRR is at risk from its status and open renewal invoice:
// past due or needing a payment method; nil when healthy. Unverified/inconclusive
// provider reads are evaluated from live psp_reads state in RiskNowSQL.
func riskReason(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription) (*string, error) {
	if s.Status != "past_due" {
		return nil, nil
	}
	var c collection.Case
	var hasCase bool
	if s.CurrentPeriodEndsAt != nil && (s.CollectionPolicy == string(models.CollectionPolicyEngine) || s.CollectionPolicy == string(models.CollectionPolicyNMISchedule)) {
		inv, err := q.GetSubscriptionCaseAt(ctx, gen.GetSubscriptionCaseAtParams{
			MerchantID:      s.MerchantID,
			SubscriptionID:  s.ID,
			CollectionOwner: s.CollectionPolicy,
			DueAt:           s.CurrentPeriodEndsAt.UTC(),
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("mrr: read %s's dunning case: %w", s.ID, err)
		}
		if err == nil {
			c, hasCase = collection.CaseOf(inv)
		}
	}
	ds := collection.DeriveDunningState(models.SubscriptionStatus(s.Status), models.CollectionPolicy(s.CollectionPolicy), c, hasCase)
	return riskReasonForDunning(s.Status, string(ds)), nil
}

// riskRow is the risk row a write makes when its reason changed. Canceled
// at its period end it keeps its reason until its MRR ends, and a pruned
// one adds none to keep.
func riskRow(ctx context.Context, q *gen.Queries, s *gen.BillingSubscription, prev *gen.LatestMRRLogRow) (logRow, bool, error) {
	if s.DeletedAt != nil || s.Status == "ended" || s.CancelAtPeriodEnd {
		return logRow{}, false, nil
	}
	reason, err := riskReason(ctx, q, s)
	if err != nil {
		return logRow{}, false, err
	}
	var was *string
	if prev != nil {
		was = prev.RiskReason
	}
	if sameString(reason, was) {
		return logRow{}, false, nil
	}
	r := newRow(s, "risk", s.UpdatedAt)
	r.RiskReason = reason
	return r, true, nil
}

// logRow is an mrr_log row as its writer encodes it; ord is its place in
// the write, which its id follows.
type logRow struct {
	Ord                int        `json:"ord"`
	SubscriptionID     uuid.UUID  `json:"subscription_id"`
	SubscriptionItemID *uuid.UUID `json:"subscription_item_id"`
	CustomerID         uuid.UUID  `json:"customer_id"`
	Kind               string     `json:"kind"`
	OccurredAt         time.Time  `json:"occurred_at"`
	Currency           *string    `json:"currency"`
	ProductID          *uuid.UUID `json:"product_id"`
	PriceID            *uuid.UUID `json:"price_id"`
	MRRBefore          *int64     `json:"mrr_before"`
	MRR                *int64     `json:"mrr"`
	Cause              *string    `json:"cause"`
	Imported           *bool      `json:"imported"`
	Returned           *bool      `json:"returned"`
	Action             *string    `json:"action"`
	EndReason          *string    `json:"end_reason"`
	DecidedAt          *time.Time `json:"decided_at"`
	EndsAt             *time.Time `json:"ends_at"`
	Reason             *string    `json:"reason"`
	Actor              *string    `json:"actor"`
	Origin             *string    `json:"origin"`
	RiskReason         *string    `json:"risk_reason"`
}

func newRow(s *gen.BillingSubscription, kind string, at time.Time) logRow {
	return logRow{SubscriptionID: s.ID, CustomerID: s.CustomerID, Kind: kind, OccurredAt: truncate(at)}
}

// appendRows writes rows, in order, under the transaction's change id, and
// enqueues every affected customer into billing.mrr_recompute_queue in the
// same transaction (append-only, no customer-wide lock).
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
	customers := make([]uuid.UUID, 0, len(rows))
	for i := range rows {
		customers = append(customers, rows[i].CustomerID)
	}
	if err := q.EnqueueMRRRecompute(ctx, gen.EnqueueMRRRecomputeParams{
		MerchantID:  merchant,
		CustomerIds: sortedUnique(customers),
	}); err != nil {
		return fmt.Errorf("mrr: enqueue recompute: %w", err)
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
	rows, err := q.ListSubscriptionTerms(ctx, gen.ListSubscriptionTermsParams{MerchantID: merchant, SubscriptionIds: sortedUnique(ids)})
	if err != nil {
		return nil, fmt.Errorf("mrr: read provider terms: %w", err)
	}
	out := map[uuid.UUID][]version{}
	for _, v := range rows {
		out[v.SubscriptionID] = append(out[v.SubscriptionID], version{from: v.FromDueAt, price: v.PriceID,
			terms: termsOf(v.Amount, v.Currency, v.CadenceMonths, v.CadenceHours)})
	}
	return out, nil
}
