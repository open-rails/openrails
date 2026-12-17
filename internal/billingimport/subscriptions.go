package billingimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// subFact is one declared subscription that passed its checks.
type subFact struct {
	d            DeclaredSubscription
	psp          uuid.UUID
	price        *gen.BillingPrice
	recordSource string
	// product is what it grants: its price's, or the one named.
	product uuid.UUID
}

type subLandingPlan struct {
	fresh      []landRow
	freshFacts map[uuid.UUID]subFact
	byID       map[uuid.UUID]gen.BillingSubscription
	retry      []uuid.UUID
	ends       []endRow
	fills      []endRow
	reopens    []reopenRow
	endFacts   map[uuid.UUID]subFact
	prices     []priceRow
	starts     []startRow
	history    []historyRow
	keptHeld   []heldSub
}

func newSubLandingPlan() *subLandingPlan {
	return &subLandingPlan{
		freshFacts: map[uuid.UUID]subFact{},
		byID:       map[uuid.UUID]gen.BillingSubscription{},
		endFacts:   map[uuid.UUID]subFact{},
	}
}

func (p *subLandingPlan) queuePrice(sub gen.BillingSubscription, price *gen.BillingPrice) {
	if sub.PriceID == nil && price != nil && price.ProductID == sub.ProductID {
		p.prices = append(p.prices, priceRow{
			ID:                            sub.ID,
			PriceID:                       price.ID,
			ProductID:                     price.ProductID,
			AccessDurationHoursSnapshot:   price.AccessDurationHours,
			ProviderAccessDefaultSnapshot: price.ProviderAccessDefault,
		})
	}
}

func (p *subLandingPlan) queueHistory(subID, customerID, productID uuid.UUID, windows []billing.DeclaredAccessWindow) {
	for _, w := range windows {
		p.history = append(p.history, historyRow{
			SubscriptionID: subID,
			CustomerID:     customerID,
			ProductID:      productID,
			StartsAt:       w.StartsAt.UTC(),
			EndsAt:         w.EndsAt.UTC(),
		})
	}
}

// subscriptions lands the book's subscriptions across 4 explicit phases:
// load and lock existing rows, classify each fact into mutations, apply
// mutations in Postgres, and record held/alias outcomes.
func (l *landing) subscriptions(ctx context.Context) error {
	if len(l.book.Subscriptions) == 0 {
		return nil
	}
	facts, err := l.checkSubscriptions(ctx)
	if err != nil || len(facts) == 0 {
		return err
	}
	facts, aliases := l.groupSubscriptions(facts)

	// Phase 1: load import records, existing/pending rows, and lock in canonical order.
	records, held, err := l.loadAndLockSubscriptions(ctx, facts, aliases)
	if err != nil {
		return err
	}

	// Phase 2: classify each declared subscription into fresh inserts, ends, fills, reopens, or refusals.
	plan, err := l.planSubscriptionActions(ctx, facts, aliases, records, held)
	if err != nil {
		return err
	}

	// Phase 3: apply database mutations (fresh lands, raced re-classification, ends, reopens, fills, prices, starts, history).
	filledIDs, pricedIDs, startedIDs, historyIDs, err := l.applySubscriptionMutations(ctx, plan, records)
	if err != nil {
		return err
	}

	// Phase 4: record held/fill outcomes and propagate alias results.
	l.recordSubscriptionOutcomes(plan, aliases, filledIDs, pricedIDs, startedIDs, historyIDs)
	return nil
}

func (l *landing) loadAndLockSubscriptions(ctx context.Context, facts []subFact, aliases map[string][]string) (map[string]gen.BillingImportRecord, map[string]gen.BillingSubscription, error) {
	sources := make([]string, 0, len(facts))
	lookup := gen.ListSubscriptionsByPSPSubIDsParams{MerchantID: l.merchant}
	for _, f := range facts {
		sources = append(sources, f.recordSource)
		if f.d.RailSubscriptionID != "" {
			if f.d.SourceID != f.recordSource {
				sources = append(sources, f.d.SourceID)
			}
			sources = append(sources, aliases[f.d.SourceID]...)
			lookup.PspIds = append(lookup.PspIds, f.psp)
			lookup.Rails = append(lookup.Rails, string(f.d.Rail))
			lookup.Refs = append(lookup.Refs, f.d.RailSubscriptionID)
		}
	}
	records, err := l.recordsOf(ctx, recordSubscription, sources)
	if err != nil {
		return nil, nil, err
	}
	held := map[string]gen.BillingSubscription{}
	var ids []uuid.UUID
	if len(lookup.Refs) > 0 {
		rows, err := l.q.ListSubscriptionsByPSPSubIDs(ctx, lookup)
		if err != nil {
			return nil, nil, fmt.Errorf("read the book's subscriptions: %w", err)
		}
		for _, r := range rows {
			held[subscriptionKey(r.AskedPspID, r.AskedRail, r.AskedRef)] = r.BillingSubscription
			ids = append(ids, r.BillingSubscription.ID)
		}
	}
	var charged []uuid.UUID
	for _, rec := range records {
		if rec.ObjectID != nil && (rec.State == stateAwaitingSchedule || rec.State == stateUnresolved) {
			charged = append(charged, *rec.ObjectID)
		}
	}
	for _, f := range facts {
		if rec, ok := records[f.recordSource]; ok && rec.ObjectID != nil && f.d.RailTransactionID != "" {
			charged = append(charged, *rec.ObjectID)
		}
	}
	if len(charged) > 0 {
		rows, err := l.q.ListSubscriptionsByIDs(ctx, gen.ListSubscriptionsByIDsParams{MerchantID: l.merchant, Ids: charged})
		if err != nil {
			return nil, nil, fmt.Errorf("read the book's pending subscriptions: %w", err)
		}
		for _, r := range rows {
			held[r.ID.String()] = r
			ids = append(ids, r.ID)
		}
	}
	if err := l.lockHeldSubscriptions(ctx, held, ids); err != nil {
		return nil, nil, err
	}
	return records, held, nil
}

// lockHeldSubscriptions locks customers before subscriptions (canonical lock
// order) and refreshes locked subscription columns.
func (l *landing) lockHeldSubscriptions(ctx context.Context, held map[string]gen.BillingSubscription, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	custSet := make(map[uuid.UUID]struct{}, len(held))
	for _, sub := range held {
		if sub.CustomerID != uuid.Nil {
			custSet[sub.CustomerID] = struct{}{}
		}
	}
	custIDs := make([]uuid.UUID, 0, len(custSet))
	for cid := range custSet {
		custIDs = append(custIDs, cid)
	}
	slices.SortFunc(custIDs, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	for _, cid := range custIDs {
		if _, err := l.q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{ID: cid, MerchantID: l.merchant}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lock the book's customer %s: %w", cid, err)
		}
	}
	locked, err := l.q.LockImportSubscriptions(ctx, gen.LockImportSubscriptionsParams{MerchantID: l.merchant, Ids: ids})
	if err != nil {
		return fmt.Errorf("lock the book's subscriptions: %w", err)
	}
	current := make(map[uuid.UUID]gen.LockImportSubscriptionsRow, len(locked))
	for _, r := range locked {
		current[r.ID] = r
	}
	for key, sub := range held {
		c, ok := current[sub.ID]
		if !ok {
			delete(held, key) // pruned meanwhile
			continue
		}
		sub.Status, sub.CancelAtPeriodEnd, sub.ProviderReadAt, sub.CurrentPeriodEndsAt, sub.StartedAt, sub.EndedAt, sub.PriceID, sub.ProductID = c.Status, c.CancelAtPeriodEnd, c.ProviderReadAt, c.CurrentPeriodEndsAt, c.StartedAt, c.EndedAt, c.PriceID, c.ProductID
		held[key] = sub
	}
	return nil
}

func (l *landing) classifyHeldSubscription(ctx context.Context, plan *subLandingPlan, f subFact, sub gen.BillingSubscription, rec gen.BillingImportRecord, newer bool) error {
	switch {
	case f.d.End == nil:
		if newer && isCanceledRow(sub) && sub.ProviderReadAt == nil && (sub.CurrentPeriodEndsAt == nil || sub.CancelAtPeriodEnd) {
			plan.reopens = append(plan.reopens, reopenRow{f: f, sub: sub, rec: rec})
		} else {
			plan.keptHeld = append(plan.keptHeld, heldSub{f: f, sub: sub})
		}
		plan.queuePrice(sub, f.price)
		if canBackfillImportedStart(sub, f.d.StartedAt) {
			plan.starts = append(plan.starts, startRow{ID: sub.ID, StartedAt: f.d.StartedAt.UTC()})
		}
		plan.queueHistory(sub.ID, sub.CustomerID, sub.ProductID, f.d.History)
	case !isCanceledRow(sub) && sub.ProviderReadAt == nil && sub.CurrentPeriodEndsAt == nil:
		e := newEndRow(sub.ID, f.d.End)
		if e.EndedAt != nil && e.EndedAt.After(l.now) && e.EndReason != string(models.EndReasonChargeback) && e.CanceledAt == nil {
			at := scheduledCancelAt(l.book.AsOf, l.now)
			e.CanceledAt = &at
		}
		plan.ends = append(plan.ends, e)
		plan.endFacts[sub.ID] = f
		plan.queuePrice(sub, f.price)
		if sub.StartedAt == nil && f.d.StartedAt != nil {
			plan.starts = append(plan.starts, startRow{ID: sub.ID, StartedAt: f.d.StartedAt.UTC()})
		}
		plan.queueHistory(sub.ID, sub.CustomerID, sub.ProductID, f.d.History)
	case isCanceledRow(sub):
		plan.fills = append(plan.fills, newEndRow(sub.ID, f.d.End))
		plan.endFacts[sub.ID] = f
		plan.queuePrice(sub, f.price)
		if canBackfillImportedStart(sub, f.d.StartedAt) {
			plan.starts = append(plan.starts, startRow{ID: sub.ID, StartedAt: f.d.StartedAt.UTC()})
		}
		plan.queueHistory(sub.ID, sub.CustomerID, sub.ProductID, f.d.History)
	default:
		return l.liveAtProvider(ctx, f, sub)
	}
	return nil
}

func (l *landing) planSubscriptionActions(
	ctx context.Context,
	facts []subFact,
	aliases map[string][]string,
	records map[string]gen.BillingImportRecord,
	held map[string]gen.BillingSubscription,
) (*subLandingPlan, error) {
	plan := newSubLandingPlan()
	for _, f := range facts {
		key := f.key()
		rec, recorded := records[f.recordSource]
		if f.d.RailSubscriptionID != "" && hasPendingChargeSchedule(f, aliases, records, held) {
			l.refuseSubscription(f, billing.ImportReasonScheduleHeld, "its source, named by a charge, still awaits the schedule a read finds")
			continue
		}
		charge := f.d.RailTransactionID != "" && recorded && rec.ObjectID != nil
		if charge {
			if rec.PspID == nil || *rec.PspID != f.psp {
				l.refuseSubscription(f, billing.ImportReasonSourceMoved, "this source already belongs to another payment provider account")
				continue
			}
			key = rec.ObjectID.String()
		}
		sub, exists := held[key]
		if exists {
			plan.byID[sub.ID] = sub
		}
		if recorded && l.bookImport && len(rec.Data) > 0 {
			if rec.ManualCustomerID != nil && *rec.ManualCustomerID != f.d.Customer.UUID() {
				l.refuseSubscription(f, billing.ImportReasonForeignCustomer, "the provider import has a different manual customer link")
				continue
			}
			if rec.ManualPriceID != nil && (f.price == nil || f.price.ID != *rec.ManualPriceID) {
				l.refuseSubscription(f, billing.ImportReasonInvalid, "the provider import has a different manual price")
				continue
			}
		}
		older := recorded && rec.AppliedAsOf != nil && rec.AppliedAsOf.After(l.book.AsOf)
		newer := recorded && rec.AppliedAsOf != nil && l.book.AsOf.After(*rec.AppliedAsOf)
		if recorded && rec.State == stateUnresolved && rec.Reason != nil {
			if l.unresolved == nil {
				l.unresolved = map[string]string{}
			}
			l.unresolved[f.d.SourceID] = strings.TrimPrefix(*rec.Reason, string(billing.ImportReasonUnresolved)+": ")
			if exists && sub.RailSubscriptionID != nil {
				l.reads = append(l.reads, sub.ID)
			} else if exists {
				plan.retry = append(plan.retry, sub.ID)
			}
		}
		switch {
		case charge && (!exists || sub.RailSubscriptionID == nil && models.DerefStr(rec.ProviderRef) != f.d.RailTransactionID):
			l.refuseSubscription(f, billing.ImportReasonSourceMoved, fmt.Sprintf("it landed as subscription %s; it now names another provider subscription", billing.SubscriptionID(*rec.ObjectID)))
		case exists && sub.CustomerID != f.d.Customer.UUID():
			l.refuseSubscription(f, billing.ImportReasonForeignCustomer, "another customer holds the provider subscription")
		case older && !exists:
			l.res.Skipped = append(l.res.Skipped, f.d.SourceID)
		case older && f.d.End == nil:
			plan.queueHistory(sub.ID, sub.CustomerID, sub.ProductID, f.d.History)
			l.keepOlderActive(f, sub, rec)
		case older && isCanceledRow(sub):
			e := newEndRow(sub.ID, f.d.End)
			e.Older = true
			plan.fills = append(plan.fills, e)
			plan.endFacts[sub.ID] = f
			plan.queuePrice(sub, f.price)
		case older:
			if err := l.keepOlderEnd(f, sub, rec); err != nil {
				return nil, err
			}
		case !exists:
			row := newLandRow(len(plan.fresh), f, l.book.AsOf, l.now)
			plan.fresh = append(plan.fresh, row)
			plan.freshFacts[row.ID] = f
		default:
			if err := l.classifyHeldSubscription(ctx, plan, f, sub, rec, newer); err != nil {
				return nil, err
			}
		}
	}
	return plan, nil
}

func hasPendingChargeSchedule(f subFact, aliases map[string][]string, records map[string]gen.BillingImportRecord, held map[string]gen.BillingSubscription) bool {
	pending := func(source string) bool {
		legacy, ok := records[source]
		if !ok || legacy.ObjectID == nil {
			return false
		}
		sub, loaded := held[legacy.ObjectID.String()]
		return loaded && sub.PspID == f.psp && sub.RailSubscriptionID == nil
	}
	return pending(f.d.SourceID) || slices.ContainsFunc(aliases[f.d.SourceID], pending)
}

func (l *landing) applySubscriptionMutations(
	ctx context.Context,
	plan *subLandingPlan,
	records map[string]gen.BillingImportRecord,
) (filledIDs, pricedIDs, startedIDs, historyIDs map[uuid.UUID]bool, err error) {
	freshHistory, raced, err := l.landFresh(ctx, plan.fresh, plan.freshFacts)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	plan.history = append(plan.history, freshHistory...)
	for _, h := range raced {
		plan.byID[h.sub.ID] = h.sub
		rec, recorded := records[h.f.recordSource]
		newer := recorded && rec.AppliedAsOf != nil && l.book.AsOf.After(*rec.AppliedAsOf)
		if err := l.classifyHeldSubscription(ctx, plan, h.f, h.sub, rec, newer); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	if err := l.endUnread(ctx, plan.ends, plan.endFacts, plan.byID); err != nil {
		return nil, nil, nil, nil, err
	}
	if err := l.reopenUnread(ctx, plan.reopens, plan.byID); err != nil {
		return nil, nil, nil, nil, err
	}
	if err := reconcile.QueuePSPReads(ctx, l.db, l.merchant, reconcile.PSPReadResolveSchedule, plan.retry, l.now); err != nil {
		return nil, nil, nil, nil, err
	}
	filledIDs, err = l.applyFillCancels(ctx, plan.fills, plan.endFacts, plan.byID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	pricedIDs, err = l.fillPrices(ctx, plan.prices, plan.byID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	startedIDs, err = l.fillStarts(ctx, plan.starts, plan.byID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	historyIDs, err = l.landHistory(ctx, plan.history)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return filledIDs, pricedIDs, startedIDs, historyIDs, nil
}

func (l *landing) recordSubscriptionOutcomes(
	plan *subLandingPlan,
	aliases map[string][]string,
	filledIDs, pricedIDs, startedIDs, historyIDs map[uuid.UUID]bool,
) {
	l.recordFillCancelOutcomes(plan.fills, plan.endFacts, plan.byID, filledIDs, pricedIDs, startedIDs, historyIDs)
	for _, h := range plan.keptHeld {
		sub := h.sub
		if updated, ok := plan.byID[h.sub.ID]; ok {
			sub = updated
		}
		if pricedIDs[h.sub.ID] || startedIDs[h.sub.ID] || historyIDs[h.sub.ID] {
			l.updated(l.heldOutcome(h.f, sub, ""))
		} else {
			l.skipped(l.heldOutcome(h.f, sub, ""))
		}
	}
	for source, group := range aliases {
		if code, ok := l.res.Reasons[source]; ok {
			for _, alias := range group {
				l.res.Reasons[alias] = code
			}
		}
		if slices.Contains(l.res.Blocked, source) {
			l.res.Blocked = append(l.res.Blocked, group...)
		} else {
			l.res.Skipped = append(l.res.Skipped, group...)
		}
	}
}

// key is where a held row of the fact is found: its provider subscription.
func (f subFact) key() string {
	return subscriptionKey(f.psp, string(f.d.Rail), f.d.RailSubscriptionID)
}

// groupSubscriptions accepts equivalent declarations once. A conflicting set
// is refused as a whole so input order cannot choose a subscription's owner.
func (l *landing) groupSubscriptions(facts []subFact) ([]subFact, map[string][]string) {
	var out []subFact
	groups := make(map[string][]subFact, len(facts))
	for _, f := range facts {
		if f.d.RailSubscriptionID == "" {
			out = append(out, f)
			continue
		}
		groups[f.recordSource] = append(groups[f.recordSource], f)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	aliases := map[string][]string{}
	for _, key := range keys {
		group := groups[key]
		slices.SortFunc(group, func(a, b subFact) int { return strings.Compare(a.d.SourceID, b.d.SourceID) })
		first := group[0]
		if slices.ContainsFunc(group[1:], func(f subFact) bool {
			return first.d.Customer != f.d.Customer || first.d.Price != f.d.Price ||
				first.product != f.product || !sameDeclaredEnd(first.d.End, f.d.End) ||
				!sameTimePtr(first.d.StartedAt, f.d.StartedAt) || !sameDeclaredHistory(first.d.History, f.d.History)
		}) {
			for _, f := range group {
				l.refuseSubscription(f, billing.ImportReasonInvalid, "conflicting declarations for the same provider subscription")
			}
			continue
		}
		out = append(out, first)
		for _, alias := range group[1:] {
			aliases[first.d.SourceID] = append(aliases[first.d.SourceID], alias.d.SourceID)
		}
	}
	return out, aliases
}

func sameDeclaredEnd(a, b *billing.DeclaredEnd) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !a.At.Equal(b.At) || a.EndReason != b.EndReason {
		return false
	}
	return sameTimePtr(a.CanceledAt, b.CanceledAt)
}

func sameTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func sameDeclaredHistory(a, b []billing.DeclaredAccessWindow) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	sa, sb := slices.Clone(a), slices.Clone(b)
	cmpWin := func(x, y billing.DeclaredAccessWindow) int {
		if c := x.StartsAt.Compare(y.StartsAt); c != 0 {
			return c
		}
		return x.EndsAt.Compare(y.EndsAt)
	}
	slices.SortFunc(sa, cmpWin)
	slices.SortFunc(sb, cmpWin)
	for i := range sa {
		if !sa[i].StartsAt.Equal(sb[i].StartsAt) || !sa[i].EndsAt.Equal(sb[i].EndsAt) {
			return false
		}
	}
	return true
}

func (l *landing) refuseSubscription(f subFact, code billing.ImportReason, detail string) {
	l.blocked(recordSubscription, f.d.SourceID, code, detail)
	l.records[len(l.records)-1].recordSource = f.recordSource
}

// checkSubscriptions refuses each row the book cannot land, with its reason,
// and returns the rest. A row whose PSP does not resolve refuses the book.
func (l *landing) checkSubscriptions(ctx context.Context) ([]subFact, error) {
	reads, err := l.readNames(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]int{}
	for _, s := range l.book.Subscriptions {
		seen[s.SourceID]++
	}
	var out []subFact
	for i, s := range l.book.Subscriptions {
		if reason := validSource(s.SourceID); reason != "" {
			return nil, fmt.Errorf("%w: subscriptions[%d]: %s", ErrInvalidDeclaredInput, i, reason)
		}
		if seen[s.SourceID] != 1 {
			if seen[s.SourceID] > 1 {
				l.blocked(recordSubscription, s.SourceID, billing.ImportReasonInvalid, "source_id is repeated in the book")
				seen[s.SourceID] = 0
			}
			continue
		}
		psp, err := l.psps.resolve(s.PSP, string(s.Rail), "subscription "+s.SourceID)
		if err != nil {
			return nil, err
		}
		f := subFact{d: s, psp: psp, recordSource: s.SourceID}
		if s.RailSubscriptionID != "" {
			f.recordSource = psp.String() + ":" + rails.SubscriptionKey(strings.ToLower(string(s.Rail)), s.RailSubscriptionID)
		}
		code, why := billing.ImportReasonInvalid, ""
		switch {
		case s.Customer.IsZero():
			why = "customer is required"
		case !models.ProviderRunRail(models.Rail(strings.ToLower(string(s.Rail)))):
			why = fmt.Sprintf("rail %q runs no provider subscription: a book lands NMI, Stripe and CCBill subscriptions", s.Rail)
		case (strings.TrimSpace(s.RailSubscriptionID) == "") == (strings.TrimSpace(s.RailTransactionID) == ""):
			why = "name its rail_subscription_id, or rail_transaction_id when the source kept only one of its charges: exactly one of the two"
		case s.RailTransactionID != "" && (!strings.EqualFold(string(s.Rail), string(models.RailNMI)) || !providerTransactionID(string(s.Rail), s.RailTransactionID)):
			why = "rail_transaction_id names an NMI transaction id"
		case s.Price.IsZero() == s.Product.IsZero():
			why = "name its price, or the product it grants when the source does not know its price: exactly one of the two"
		case !s.Price.IsZero():
			price, ok := reads.price(s.Price)
			switch {
			case !ok:
				code, why = billing.ImportReasonUnknownPrice, "price not found"
			case !price.ProviderOwned:
				code, why = billing.ImportReasonPriceNotPSPs, "a provider subscription names a provider price; this price is OpenRails' own"
			case !reads.bound(price.ID, psp):
				code, why = billing.ImportReasonPriceNotPSPs, "the provider price is not bound to the subscription's PSP"
			default:
				f.price, f.product = price, price.ProductID
			}
		default:
			if !reads.product(s.Product.UUID()) {
				code, why = billing.ImportReasonUnknownProduct, "product not found"
			}
			f.product = s.Product.UUID()
		}
		if why == "" {
			code, why = billing.ImportReasonInvalid, invalidEnd(s.End, l.book.AsOf)
		}
		if why == "" {
			code, why = billing.ImportReasonInvalid, invalidStartedAt(s.StartedAt, s.End, l.book.AsOf, l.now)
		}
		if why == "" {
			code, why = billing.ImportReasonInvalid, invalidHistory(s.History, l.book.AsOf, l.now)
		}
		if why != "" {
			l.refuseSubscription(f, code, why)
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

// invalidEnd is why a declared end cannot land, "" when it can.
func invalidEnd(e *billing.DeclaredEnd, asOf time.Time) string {
	if e == nil {
		return ""
	}
	switch e.EndReason {
	case "", billing.EndReasonUser, billing.EndReasonMerchant, billing.EndReasonDunningExhausted, billing.EndReasonUnpaidCutoff, billing.EndReasonChargeback, billing.EndReasonRefund:
	default:
		return fmt.Sprintf("end.end_reason %q is none of user, merchant, dunning_exhausted, unpaid_cutoff, chargeback or refund", e.EndReason)
	}
	switch {
	case e.CanceledAt == nil:
	case e.CanceledAt.After(asOf):
		return "end.canceled_at is after as_of: a cancel the book has not seen yet"
	case !e.At.IsZero() && e.CanceledAt.After(e.At):
		return "end.canceled_at is after end.at: a cancel recorded after the end did not cause it"
	}
	return ""
}

// invalidStartedAt is why a declared start cannot land, "" when it can.
func invalidStartedAt(startedAt *time.Time, end *billing.DeclaredEnd, asOf, now time.Time) string {
	if startedAt == nil {
		return ""
	}
	switch {
	case startedAt.IsZero():
		return "started_at must not be zero"
	case startedAt.After(asOf):
		return "started_at is after as_of: a start the book has not seen yet"
	case startedAt.After(now):
		return "started_at is in the future"
	case end != nil && !end.At.IsZero() && startedAt.After(end.At):
		return "started_at is after end.at"
	}
	return ""
}

// invalidHistory is why declared historical access windows cannot land, "" when
// they can.
func invalidHistory(history []billing.DeclaredAccessWindow, asOf, now time.Time) string {
	for i, w := range history {
		switch {
		case w.StartsAt.IsZero() || w.EndsAt.IsZero():
			return fmt.Sprintf("history[%d]: starts_at and ends_at are required", i)
		case !w.StartsAt.Before(w.EndsAt):
			return fmt.Sprintf("history[%d]: starts_at must be before ends_at", i)
		case w.EndsAt.After(asOf):
			return fmt.Sprintf("history[%d]: ends_at is after as_of: historical windows cannot extend past as_of", i)
		case w.EndsAt.After(now):
			return fmt.Sprintf("history[%d]: ends_at is in the future: historical windows cannot grant live or future access", i)
		}
	}
	return ""
}

// needsImportRead reports whether an imported subscription with a provider
// schedule handle requires an automatic read in billing.psp_reads. Live rows
// always require a read; already-canceled rows only require a read when
// incomplete or future-ended (missing ended_at, ended_at > now, missing
// started_at, or missing price_id) so complete past-ended legacy rows stay off
// the read queue and settle in bulk via openrails.psp_history.
func needsImportRead(status string, endedAt, startedAt *time.Time, priceID *uuid.UUID, now time.Time) bool {
	if status != string(models.StatusEnded) {
		return true
	}
	return endedAt == nil || endedAt.After(now) || startedAt == nil || priceID == nil
}

// heldOutcome is the record of a row OpenRails holds: read once a read of
// its provider settled it, landed when a complete past-ended canceled row does
// not queue an automatic read, else awaiting that read.
func (l *landing) heldOutcome(f subFact, sub gen.BillingSubscription, note string) outcome {
	why, unresolved := l.unresolved[f.d.SourceID]
	if unresolved && note == "" {
		note = reason(billing.ImportReasonUnresolved, why)
	}
	if note == "" && (f.product != sub.ProductID || (f.price != nil && sub.PriceID != nil && *sub.PriceID != f.price.ID)) {
		note = reason(billing.ImportReasonTermsKept, "a book does not change its price or product")
	}
	state, ref := stateAwaitingRead, models.DerefStr(sub.RailSubscriptionID)
	switch {
	case sub.RailSubscriptionID == nil:
		state, ref = stateAwaitingSchedule, f.d.RailTransactionID
	case sub.ProviderReadAt != nil && !unresolved:
		// A row a read could not settle stays unresolved until one does.
		state = stateRead
	case !unresolved && !needsImportRead(sub.Status, sub.EndedAt, sub.StartedAt, sub.PriceID, l.now):
		state = stateLanded
	}
	var firstActive *time.Time
	if f.d.End == nil {
		firstActive = &l.book.AsOf
	}
	return outcome{kind: recordSubscription, source: f.d.SourceID, recordSource: f.recordSource, psp: f.psp, providerRef: ref,
		customer: sub.CustomerID, object: sub.ID, state: state, reason: note, observedAt: &l.book.AsOf, firstActiveAsOf: firstActive}
}

// liveAtProvider is a book's end of a subscription OpenRails holds live: it
// ends nothing. Why it ended is kept on its record for when a read ends it,
// its provider is read again, and an operator is told.
func (l *landing) liveAtProvider(ctx context.Context, f subFact, sub gen.BillingSubscription) error {
	pending, err := json.Marshal(newEndRow(sub.ID, f.d.End))
	if err != nil {
		return err
	}
	// One reason for every such row: they count on one finding.
	o := l.heldOutcome(f, sub, reason(billing.ImportReasonLiveAtProvider, liveAtProviderDetail))
	o.state, o.pendingEnd = stateConflict, string(pending)
	l.skipped(o)
	l.reads = append(l.reads, sub.ID)
	l.conflicts = append(l.conflicts, importConflict{psp: f.psp, subscription: sub.ID})
	return nil
}

const liveAtProviderDetail = "the book ends it, but a read of its provider holds it live; its provider is read again"

// keepOlderActive records an older book's active declaration without
// overwriting newer state or applied_as_of so first_active_as_of converges
// via LEAST regardless of book arrival order.
func (l *landing) keepOlderActive(f subFact, sub gen.BillingSubscription, rec gen.BillingImportRecord) {
	o := l.heldOutcome(f, sub, "")
	o.state, o.reason, o.observedAt = rec.State, models.DerefStr(rec.Reason), nil
	l.records = append(l.records, o)
	l.res.Skipped = append(l.res.Skipped, f.d.SourceID)
}

// keepOlderEnd keeps an older book's end of a subscription its newer
// declaration holds live: it ends nothing. Why it ended waits on its record
// for its provider to end it, as a live-at-provider end does, unless a newer
// one waits there already; the record is otherwise unchanged.
func (l *landing) keepOlderEnd(f subFact, sub gen.BillingSubscription, rec gen.BillingImportRecord) error {
	o := l.heldOutcome(f, sub, "")
	o.state, o.reason, o.observedAt = rec.State, models.DerefStr(rec.Reason), nil
	if len(rec.PendingEnd) == 0 {
		pending, err := json.Marshal(newEndRow(sub.ID, f.d.End))
		if err != nil {
			return err
		}
		o.pendingEnd = string(pending)
	}
	l.records = append(l.records, o)
	l.res.Skipped = append(l.res.Skipped, f.d.SourceID)
	l.res.Reasons[f.d.SourceID] = reason(billing.ImportReasonSuperseded, supersededLiveDetail)
	return nil
}

const (
	supersededLiveDetail  = "a newer declaration holds it live; why it ended is kept for when its provider ends it"
	supersededEndedDetail = "a newer declaration dated its end; the book's end.at was not applied"
)

// landRow is one new subscription, as LandImportedSubscriptions inserts it.
type landRow struct {
	Ord                           int        `json:"ord"`
	ID                            uuid.UUID  `json:"id"`
	CustomerID                    uuid.UUID  `json:"customer_id"`
	ProductID                     uuid.UUID  `json:"product_id"`
	PriceID                       *uuid.UUID `json:"price_id"`
	AccessDurationHoursSnapshot   *int32     `json:"access_duration_hours_snapshot"`
	ProviderAccessDefaultSnapshot bool       `json:"provider_access_default_snapshot"`
	Status                        string     `json:"status"`
	CancelAtPeriodEnd             bool       `json:"cancel_at_period_end"`
	CurrentPeriodEndsAt           *time.Time `json:"current_period_ends_at"`
	StartedAt                     *time.Time `json:"started_at"`
	EndedAt                       *time.Time `json:"ended_at"`
	Rail                          string     `json:"rail"`
	RailSubscriptionID            *string    `json:"rail_subscription_id"`
	EndReason                     *string    `json:"end_reason"`
	CanceledAt                    *time.Time `json:"canceled_at"`
	PspID                         uuid.UUID  `json:"psp_id"`
	CollectionPolicy              string     `json:"collection_policy"`
	CardSubscription              bool       `json:"card_subscription"`
}

// priceRow is a declared price to fill on an imported subscription with price_id IS NULL.
type priceRow struct {
	ID                            uuid.UUID `json:"id"`
	PriceID                       uuid.UUID `json:"price_id"`
	ProductID                     uuid.UUID `json:"product_id"`
	AccessDurationHoursSnapshot   *int32    `json:"access_duration_hours_snapshot"`
	ProviderAccessDefaultSnapshot bool      `json:"provider_access_default_snapshot"`
}

// startRow is a declared start to fill on an unread subscription.
type startRow struct {
	ID        uuid.UUID `json:"id"`
	StartedAt time.Time `json:"started_at"`
}

// historyRow is one closed historical access window to insert into product_access.
type historyRow struct {
	SubscriptionID uuid.UUID `json:"subscription_id"`
	CustomerID     uuid.UUID `json:"customer_id"`
	ProductID      uuid.UUID `json:"product_id"`
	StartsAt       time.Time `json:"starts_at"`
	EndsAt         time.Time `json:"ends_at"`
}

func isCanceledRow(sub gen.BillingSubscription) bool {
	return sub.Status == string(models.StatusEnded) || sub.CancelAtPeriodEnd
}

func utcTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func effectiveEnd(sub gen.BillingSubscription) *time.Time {
	if sub.EndedAt != nil {
		return sub.EndedAt
	}
	if sub.CancelAtPeriodEnd {
		return sub.CurrentPeriodEndsAt
	}
	return nil
}

// scheduledCancelAt picks a non-null canceled_at when a book declares a
// future-dated cancel without a cancel timestamp (required by
// subscriptions_cancel_at_period_end_check).
func scheduledCancelAt(asOf, now time.Time) time.Time {
	at := now.UTC()
	if !asOf.IsZero() && asOf.Before(at) {
		at = asOf.UTC()
	}
	return at
}

func newLandRow(ord int, f subFact, asOf, now time.Time) landRow {
	rail := strings.ToLower(string(f.d.Rail))
	r := landRow{Ord: ord, ID: uuidutil.NewV7(), CustomerID: f.d.Customer.UUID(), ProductID: f.product,
		Status: string(models.StatusActive),
		Rail:   rail, RailSubscriptionID: nilIfEmpty(f.d.RailSubscriptionID), PspID: f.psp, CollectionPolicy: string(models.ProviderCollectionPolicy(rail)),
		CardSubscription: models.CardSubscription(models.Rail(rail), models.ProviderCollectionPolicy(rail))}
	if f.price != nil {
		r.PriceID, r.AccessDurationHoursSnapshot, r.ProviderAccessDefaultSnapshot = &f.price.ID, f.price.AccessDurationHours, f.price.ProviderAccessDefault
	} else {
		// No price: access follows the paid period its provider states.
		r.ProviderAccessDefaultSnapshot = true
	}
	if f.d.StartedAt != nil {
		at := f.d.StartedAt.UTC()
		r.StartedAt = &at
	}
	if e := f.d.End; e != nil {
		end := newEndRow(r.ID, e)
		if end.EndedAt != nil && end.EndedAt.After(now) && end.EndReason != string(models.EndReasonChargeback) {
			canceledAt := end.CanceledAt
			if canceledAt == nil {
				at := scheduledCancelAt(asOf, now)
				canceledAt = &at
			}
			r.Status = string(models.StatusActive)
			r.CancelAtPeriodEnd = true
			r.CurrentPeriodEndsAt = end.EndedAt
			r.EndedAt = nil
			r.CanceledAt = canceledAt
			r.EndReason = &end.EndReason
		} else {
			r.Status, r.EndedAt, r.CanceledAt, r.EndReason = string(models.StatusEnded), end.EndedAt, end.CanceledAt, &end.EndReason
		}
	}
	return r
}

// endRow is an end as the book records it, on one subscription.
type endRow struct {
	ID         uuid.UUID  `json:"id"`
	EndedAt    *time.Time `json:"ended_at"`
	CanceledAt *time.Time `json:"canceled_at"`
	EndReason  string     `json:"end_reason"`
	// Older: a newer declaration landed first; the book moves no end and
	// fills only what that left unrecorded.
	Older bool `json:"older,omitempty"`
}

// newEndRow: a reason the source did not record is unknown, never defaulted.
func newEndRow(id uuid.UUID, e *billing.DeclaredEnd) endRow {
	r := endRow{ID: id, EndReason: string(models.EndReasonUnknown)}
	if e.EndReason != "" {
		r.EndReason = string(e.EndReason)
	}
	if !e.At.IsZero() {
		at := importEndTime(e.At)
		r.EndedAt = &at
	}
	if e.CanceledAt != nil {
		at := importEndTime(*e.CanceledAt)
		r.CanceledAt = &at
	}
	return r
}

// Match PostgreSQL's timestamp parsing when landing a book's end dates from JSON.
func importEndTime(t time.Time) time.Time {
	fraction := float64(t.Nanosecond()) / float64(time.Second)
	microseconds := math.RoundToEven(fraction * 1_000_000)
	return t.UTC().Truncate(time.Second).Add(time.Duration(microseconds) * time.Microsecond)
}

type heldSub struct {
	f   subFact
	sub gen.BillingSubscription
}

// landFresh inserts the new rows, each beside any subscription of its
// product the customer holds: the provider bills it either way. When another
// path lands the same provider schedule concurrently, the conflicting row is
// re-queried and locked: if it belongs to the declared customer, it is returned
// so the caller merges it through the existing-subscription path instead of
// refusing it.
func (l *landing) landFresh(ctx context.Context, rows []landRow, facts map[uuid.UUID]subFact) ([]historyRow, []heldSub, error) {
	if len(rows) == 0 {
		return nil, nil, nil
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return nil, nil, err
	}
	inserted, err := subscriptionlog.LandImported(ctx, l.q, subscriptionlog.By(ctx, ""), gen.LandImportedSubscriptionsParams{MerchantID: l.merchant, Rows: body, Now: l.now})
	if err != nil {
		return nil, nil, fmt.Errorf("land the book's subscriptions: %w", err)
	}
	landed := make(map[uuid.UUID]bool, len(inserted))
	for _, s := range inserted {
		landed[s.ID] = true
	}
	var ccbill, pending []uuid.UUID
	var history []historyRow
	var raced []heldSub
	for _, r := range rows {
		f := facts[r.ID]
		if !landed[r.ID] {
			if r.RailSubscriptionID != nil {
				existing, qerr := l.q.GetSubscriptionByPSPSubIDForUpdate(ctx, gen.GetSubscriptionByPSPSubIDForUpdateParams{
					MerchantID:         l.merchant,
					PspID:              r.PspID,
					Rail:               r.Rail,
					RailSubscriptionID: *r.RailSubscriptionID,
				})
				if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
					return nil, nil, fmt.Errorf("lock conflicting subscription %s: %w", f.d.SourceID, qerr)
				}
				if qerr == nil {
					if existing.CustomerID == f.d.Customer.UUID() {
						raced = append(raced, heldSub{f: f, sub: existing})
					} else {
						l.refuseSubscription(f, billing.ImportReasonForeignCustomer, "another customer holds the provider subscription")
					}
					continue
				}
			}
			l.refuseSubscription(f, billing.ImportReasonScheduleHeld, "another subscription landed its provider schedule meanwhile")
			continue
		}
		if r.PriceID != nil && r.StartedAt != nil {
			l.mrrIDs = append(l.mrrIDs, r.ID)
		}
		for _, w := range f.d.History {
			history = append(history, historyRow{
				SubscriptionID: r.ID,
				CustomerID:     r.CustomerID,
				ProductID:      r.ProductID,
				StartsAt:       w.StartsAt.UTC(),
				EndsAt:         w.EndsAt.UTC(),
			})
		}
		var firstActive *time.Time
		if f.d.End == nil {
			firstActive = &l.book.AsOf
		}
		if r.RailSubscriptionID == nil {
			// Named by a charge: it holds its access while a read finds its
			// schedule.
			pending = append(pending, r.ID)
			l.imported(outcome{kind: recordSubscription, source: f.d.SourceID, recordSource: f.recordSource, psp: f.psp, providerRef: f.d.RailTransactionID,
				customer: r.CustomerID, object: r.ID, state: stateAwaitingSchedule, observedAt: &l.book.AsOf, firstActiveAsOf: firstActive})
			continue
		}
		if r.Rail == string(models.RailCCBill) && !slices.Contains(ccbill, r.PspID) {
			ccbill = append(ccbill, r.PspID)
		}
		state := stateLanded
		if needsImportRead(r.Status, r.EndedAt, r.StartedAt, r.PriceID, l.now) {
			l.reads = append(l.reads, r.ID)
			state = stateAwaitingRead
		}
		l.imported(outcome{kind: recordSubscription, source: f.d.SourceID, recordSource: f.recordSource, psp: f.psp, providerRef: f.d.RailSubscriptionID,
			customer: r.CustomerID, object: r.ID, state: state, observedAt: &l.book.AsOf, firstActiveAsOf: firstActive})
	}
	// CCBill's reads state no start or price by id: its DataLink history does.
	if err := reconcile.QueueCCBillHistory(ctx, l.db, ccbill); err != nil {
		return nil, nil, err
	}
	// A charge's schedule is found by a read of its provider.
	if err := reconcile.QueuePSPReads(ctx, l.db, l.merchant, reconcile.PSPReadResolveSchedule, pending, l.now); err != nil {
		return nil, nil, err
	}
	return history, raced, nil
}

// endUnread lands an end on rows no read of their provider has settled.
func (l *landing) endUnread(ctx context.Context, rows []endRow, facts map[uuid.UUID]subFact, held map[uuid.UUID]gen.BillingSubscription) error {
	if len(rows) == 0 {
		return nil
	}
	targets := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		targets = append(targets, r.ID)
	}
	currentRows, err := l.q.ListSubscriptionsByIDs(ctx, gen.ListSubscriptionsByIDsParams{
		MerchantID: l.merchant,
		Ids:        targets,
	})
	if err != nil {
		return fmt.Errorf("land the book's ends: %w", err)
	}
	byID := make(map[uuid.UUID]gen.BillingSubscription, len(currentRows))
	for _, s := range currentRows {
		byID[s.ID] = s
	}
	existingFacts, err := l.q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
		MerchantID:      l.merchant,
		SubscriptionIds: targets,
	})
	if err != nil {
		return fmt.Errorf("land the book's ends: load facts: %w", err)
	}
	maxFactAt := make(map[uuid.UUID]time.Time, len(targets))
	for i := range existingFacts {
		if existingFacts[i].FactType == subscriptionlog.FactProviderTermsObserved {
			continue
		}
		fid := existingFacts[i].SubscriptionID
		if ft := existingFacts[i].EffectiveAt.UTC(); ft.After(maxFactAt[fid]) {
			maxFactAt[fid] = ft
		}
	}

	var toReproject []uuid.UUID
	reprojNow := l.now.UTC()
	for _, r := range rows {
		cur, ok := byID[r.ID]
		if !ok || cur.DeletedAt != nil {
			continue
		}
		if cur.Status == string(models.StatusEnded) || cur.CancelAtPeriodEnd || cur.ProviderReadAt != nil || cur.CurrentPeriodEndsAt != nil {
			continue
		}
		futureCAPE := r.EndedAt != nil && r.EndedAt.UTC().After(l.now.UTC()) && r.EndReason != string(models.EndReasonChargeback)
		status := string(models.StatusEnded)
		cape := false
		periodEnd := cur.CurrentPeriodEndsAt
		endedAt := utcTimePtr(r.EndedAt)
		canceledAt := utcTimePtr(r.CanceledAt)
		if futureCAPE {
			status = string(models.StatusActive)
			cape = true
			periodEnd = utcTimePtr(r.EndedAt)
			endedAt = nil
			if canceledAt == nil {
				at := l.now.UTC()
				canceledAt = &at
			}
		}
		factAt := l.now.UTC()
		if prev := maxFactAt[cur.ID]; !prev.IsZero() && !factAt.After(prev) {
			factAt = prev.Add(time.Microsecond)
		}
		if factAt.After(reprojNow) {
			reprojNow = factAt
		}
		endReason := r.EndReason
		if err := subscriptionlog.AppendFact(ctx, l.q, subscriptionlog.FactParams{
			MerchantID:     l.merchant,
			SubscriptionID: cur.ID,
			FactType:       subscriptionlog.FactImportDeclared,
			EffectiveAt:    factAt,
			ObservedAt:     l.now.UTC(),
			DedupeKey:      fmt.Sprintf("import_end_unread:%s:%s:%s", l.run, cur.ID, uuidutil.NewV7()),
			Source:         "import",
			PriceID:        cur.PriceID,
			ProductID:      &cur.ProductID,
			EndReason:      &endReason,
			Payload: map[string]any{
				"collection_policy":                cur.CollectionPolicy,
				"rail":                             cur.Rail,
				"rail_subscription_id":             cur.RailSubscriptionID,
				"price_id":                         cur.PriceID,
				"product_id":                       cur.ProductID,
				"access_duration_hours_snapshot":   cur.AccessDurationHoursSnapshot,
				"provider_access_default_snapshot": cur.ProviderAccessDefaultSnapshot,
				"status":                           status,
				"started_at":                       utcTimePtr(cur.StartedAt),
				"current_period_starts_at":         utcTimePtr(cur.CurrentPeriodStartsAt),
				"current_period_ends_at":           utcTimePtr(periodEnd),
				"canceled_at":                      utcTimePtr(canceledAt),
				"ended_at":                         utcTimePtr(endedAt),
				"end_reason":                       endReason,
				"cancel_at_period_end":             cape,
			},
		}); err != nil {
			return fmt.Errorf("land the book's ends: %w", err)
		}
		toReproject = append(toReproject, cur.ID)
	}
	ended := make(map[uuid.UUID]gen.BillingSubscription, len(toReproject))
	if len(toReproject) > 0 {
		results, err := subscriptionlog.ReprojectInTx(
			ctx,
			l.db,
			l.merchant,
			toReproject,
			reprojNow,
			subscriptionlog.WithSkipActions(),
			subscriptionlog.WithSkipVerification(),
		)
		if err != nil {
			return fmt.Errorf("land the book's ends: %w", err)
		}
		for _, res := range results {
			s := res.Row
			ended[s.ID] = s
			held[s.ID] = s
			if s.PriceID != nil && s.StartedAt != nil {
				l.mrrIDs = append(l.mrrIDs, s.ID)
			}
		}
	}
	for _, r := range rows {
		f := facts[r.ID]
		if sub, ok := ended[r.ID]; ok {
			if sub.RailSubscriptionID != nil && needsImportRead(sub.Status, sub.EndedAt, sub.StartedAt, sub.PriceID, l.now) {
				l.reads = append(l.reads, r.ID)
			}
			l.updated(l.heldOutcome(f, sub, ""))
		} else {
			o := l.heldOutcome(f, held[r.ID], "")
			o.reason = reason(billing.ImportReasonProviderRead, "a read of its provider settled it first; the book's end was not applied")
			l.skipped(o)
		}
	}
	return nil
}

type reopenRow struct {
	f   subFact
	sub gen.BillingSubscription
	rec gen.BillingImportRecord
}

// reopenUnread restores unread subscriptions that an older book had ended when
// a strictly newer book declares them live, preserving the older book's end in
// pending_end so arrival order of the two books converges identically.
func (l *landing) reopenUnread(ctx context.Context, rows []reopenRow, held map[uuid.UUID]gen.BillingSubscription) error {
	for _, r := range rows {
		if r.sub.CustomerID != uuid.Nil {
			if _, err := l.q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
				ID:         r.sub.CustomerID,
				MerchantID: l.merchant,
			}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("lock customer for reopen %s: %w", r.sub.ID, err)
			}
		}
		full, err := l.q.GetSubscriptionByIDForUpdate(ctx, gen.GetSubscriptionByIDForUpdateParams{
			MerchantID: l.merchant,
			ID:         r.sub.ID,
		})
		if err != nil {
			return fmt.Errorf("lock subscription %s for reopen: %w", r.sub.ID, err)
		}
		if !isCanceledRow(full) || full.ProviderReadAt != nil || (full.CurrentPeriodEndsAt != nil && !full.CancelAtPeriodEnd) {
			l.skipped(l.heldOutcome(r.f, full, ""))
			continue
		}
		var pendingJSON string
		if len(r.rec.PendingEnd) == 0 {
			endReason := models.DerefStr(full.EndReason)
			if endReason == "" {
				endReason = string(models.EndReasonUnknown)
			}
			prior := endRow{
				ID:         full.ID,
				EndedAt:    utcTimePtr(effectiveEnd(full)),
				CanceledAt: utcTimePtr(full.CanceledAt),
				EndReason:  endReason,
			}
			b, err := json.Marshal(prior)
			if err != nil {
				return err
			}
			pendingJSON = string(b)
		}
		factAt := l.now.UTC()
		if existingFacts, ferr := l.q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
			MerchantID:      l.merchant,
			SubscriptionIds: []uuid.UUID{full.ID},
		}); ferr == nil {
			for i := range existingFacts {
				if existingFacts[i].FactType == subscriptionlog.FactProviderTermsObserved {
					continue
				}
				if !existingFacts[i].EffectiveAt.UTC().Before(factAt) {
					factAt = existingFacts[i].EffectiveAt.UTC().Add(time.Microsecond)
				}
			}
		}
		if err := subscriptionlog.AppendFact(ctx, l.q, subscriptionlog.FactParams{
			MerchantID:     l.merchant,
			SubscriptionID: full.ID,
			FactType:       subscriptionlog.FactImportDeclared,
			EffectiveAt:    factAt,
			ObservedAt:     l.now.UTC(),
			DedupeKey:      fmt.Sprintf("import_reopen_unread:%s:%s:%s", l.run, full.ID, uuidutil.NewV7()),
			Source:         "import",
			PriceID:        full.PriceID,
			ProductID:      &full.ProductID,
			Payload: map[string]any{
				"collection_policy":                full.CollectionPolicy,
				"rail":                             full.Rail,
				"rail_subscription_id":             full.RailSubscriptionID,
				"price_id":                         full.PriceID,
				"product_id":                       full.ProductID,
				"access_duration_hours_snapshot":   full.AccessDurationHoursSnapshot,
				"provider_access_default_snapshot": full.ProviderAccessDefaultSnapshot,
				"status":                           string(models.StatusActive),
				"started_at":                       utcTimePtr(full.StartedAt),
				"current_period_starts_at":         utcTimePtr(full.CurrentPeriodStartsAt),
				"current_period_ends_at":           nil,
				"canceled_at":                      nil,
				"ended_at":                         nil,
				"end_reason":                       nil,
				"cancel_at_period_end":             false,
			},
		}); err != nil {
			return fmt.Errorf("reopen subscription %s: %w", full.ID, err)
		}
		reprojNow := l.now.UTC()
		if factAt.After(reprojNow) {
			reprojNow = factAt
		}
		results, err := subscriptionlog.ReprojectInTx(
			ctx,
			l.db,
			l.merchant,
			[]uuid.UUID{full.ID},
			reprojNow,
			subscriptionlog.WithSkipActions(),
			subscriptionlog.WithSkipVerification(),
		)
		if err != nil {
			return fmt.Errorf("reopen subscription %s: %w", full.ID, err)
		}
		if len(results) == 0 || !results[0].Changed {
			l.skipped(l.heldOutcome(r.f, full, ""))
			continue
		}
		updated := results[0].Row
		held[updated.ID] = updated
		if updated.RailSubscriptionID != nil {
			l.reads = append(l.reads, updated.ID)
		}
		if updated.PriceID != nil && updated.StartedAt != nil {
			l.mrrIDs = append(l.mrrIDs, updated.ID)
		}
		o := l.heldOutcome(r.f, updated, "")
		o.pendingEnd = pendingJSON
		l.updated(o)
	}
	return nil
}

// applyFillCancels fills in what the book owns of ended rows: why they ended
// and, on a row no read settled, its end. An older book's row (Older) moves no
// end and fills only what is unrecorded.
func (l *landing) applyFillCancels(ctx context.Context, rows []endRow, facts map[uuid.UUID]subFact, held map[uuid.UUID]gen.BillingSubscription) (map[uuid.UUID]bool, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	targets := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		targets = append(targets, r.ID)
	}
	currentRows, err := l.q.ListSubscriptionsByIDs(ctx, gen.ListSubscriptionsByIDsParams{
		MerchantID: l.merchant,
		Ids:        targets,
	})
	if err != nil {
		return nil, fmt.Errorf("fill in the book's cancels: %w", err)
	}
	byID := make(map[uuid.UUID]gen.BillingSubscription, len(currentRows))
	for _, s := range currentRows {
		byID[s.ID] = s
	}
	accessChangedList, err := l.q.ListImportAccessChangedSubscriptions(ctx, gen.ListImportAccessChangedSubscriptionsParams{
		MerchantID: l.merchant,
		Ids:        targets,
	})
	if err != nil {
		return nil, fmt.Errorf("fill in the book's cancels: access changes: %w", err)
	}
	hasAccessChange := make(map[uuid.UUID]bool, len(accessChangedList))
	for _, id := range accessChangedList {
		hasAccessChange[id] = true
	}
	existingFacts, err := l.q.ListSubscriptionFactsBySubscriptionIDs(ctx, gen.ListSubscriptionFactsBySubscriptionIDsParams{
		MerchantID:      l.merchant,
		SubscriptionIds: targets,
	})
	if err != nil {
		return nil, fmt.Errorf("fill in the book's cancels: load facts: %w", err)
	}
	maxFactAt := make(map[uuid.UUID]time.Time, len(targets))
	hasCancelFact := make(map[uuid.UUID]bool, len(targets))
	for i := range existingFacts {
		if existingFacts[i].FactType == subscriptionlog.FactProviderTermsObserved {
			continue
		}
		fid := existingFacts[i].SubscriptionID
		if ft := existingFacts[i].EffectiveAt.UTC(); ft.After(maxFactAt[fid]) {
			maxFactAt[fid] = ft
		}
		if existingFacts[i].FactType == subscriptionlog.FactCancelRequested {
			hasCancelFact[fid] = true
		}
	}

	var toReproject []uuid.UUID
	reprojNow := l.now.UTC()
	for _, r := range rows {
		s, ok := byID[r.ID]
		if !ok || s.DeletedAt != nil || (s.Status != string(models.StatusEnded) && !s.CancelAtPeriodEnd) {
			continue
		}
		curCanceledAt := utcTimePtr(s.CanceledAt)
		curPeriodEnd := utcTimePtr(s.CurrentPeriodEndsAt)
		curPeriodStart := utcTimePtr(s.CurrentPeriodStartsAt)
		curEndedAt := utcTimePtr(s.EndedAt)
		curEndReason := models.DerefStr(s.EndReason)

		// Compute target end_at matching FillImportedCancels semantics.
		var endAt *time.Time
		if s.CancelAtPeriodEnd {
			endAt = curPeriodEnd
		} else {
			endAt = curEndedAt
		}
		if !r.Older && s.ProviderReadAt == nil && r.EndedAt != nil && !hasAccessChange[s.ID] {
			minDecision := r.EndedAt.UTC()
			if r.CanceledAt != nil {
				minDecision = r.CanceledAt.UTC()
			} else if curCanceledAt != nil {
				minDecision = *curCanceledAt
			}
			if !r.EndedAt.UTC().Before(minDecision) {
				u := r.EndedAt.UTC()
				endAt = &u
			}
		}

		// Compute target end_reason (a chargeback's end is never another kind's).
		nextEndReason := curEndReason
		if r.EndReason != "" && curEndReason != string(models.EndReasonChargeback) {
			if !r.Older {
				nextEndReason = r.EndReason
			} else if r.EndReason != string(models.EndReasonUnknown) &&
				(curEndReason == "" || curEndReason == string(models.EndReasonProviderEnded) || curEndReason == string(models.EndReasonUnknown)) {
				nextEndReason = r.EndReason
			}
		}
		if nextEndReason == "" {
			nextEndReason = string(models.EndReasonUnknown)
		}

		// Compute target canceled_at.
		nextCanceledAt := curCanceledAt
		if r.CanceledAt != nil && (endAt == nil || !r.CanceledAt.UTC().After(*endAt)) {
			if !r.Older || (curCanceledAt == nil && curEndReason != string(models.EndReasonChargeback)) {
				u := r.CanceledAt.UTC()
				nextCanceledAt = &u
			}
		}

		stayScheduled := nextEndReason != string(models.EndReasonChargeback) &&
			endAt != nil &&
			((s.CancelAtPeriodEnd && (endAt.After(l.now.UTC()) || sameTimePtr(endAt, curPeriodEnd))) ||
				(!s.CancelAtPeriodEnd && s.ProviderReadAt == nil && endAt.After(l.now.UTC())))

		nextStatus := string(models.StatusEnded)
		nextEndedAt := endAt
		nextPeriodEnd := curPeriodEnd
		nextPeriodStart := curPeriodStart
		finalCanceledAt := nextCanceledAt
		if stayScheduled {
			nextStatus = string(models.StatusActive)
			nextEndedAt = nil
			nextPeriodEnd = endAt
			if nextPeriodStart != nil && !nextPeriodStart.Before(*endAt) {
				nextPeriodStart = nil
			}
			if finalCanceledAt == nil {
				c := s.CreatedAt.UTC()
				if endAt.Before(c) {
					c = *endAt
				}
				finalCanceledAt = &c
			}
		}

		if s.Status == nextStatus &&
			s.CancelAtPeriodEnd == stayScheduled &&
			curEndReason == nextEndReason &&
			sameTimePtr(curEndedAt, nextEndedAt) &&
			sameTimePtr(curPeriodEnd, nextPeriodEnd) &&
			sameTimePtr(curCanceledAt, finalCanceledAt) {
			continue
		}

		factAt := l.now.UTC()
		if prev := maxFactAt[s.ID]; !prev.IsZero() && !factAt.After(prev) {
			factAt = prev.Add(time.Microsecond)
		}
		if s.ProviderReadAt == nil {
			er := nextEndReason
			if err := subscriptionlog.AppendFact(ctx, l.q, subscriptionlog.FactParams{
				MerchantID:     l.merchant,
				SubscriptionID: s.ID,
				FactType:       subscriptionlog.FactImportDeclared,
				EffectiveAt:    factAt,
				ObservedAt:     l.now.UTC(),
				DedupeKey:      fmt.Sprintf("import_fill_cancel:%s:%s:%s", l.run, s.ID, uuidutil.NewV7()),
				Source:         "import",
				PriceID:        s.PriceID,
				ProductID:      &s.ProductID,
				EndReason:      &er,
				Payload: map[string]any{
					"collection_policy":                s.CollectionPolicy,
					"rail":                             s.Rail,
					"rail_subscription_id":             s.RailSubscriptionID,
					"price_id":                         s.PriceID,
					"product_id":                       s.ProductID,
					"access_duration_hours_snapshot":   s.AccessDurationHoursSnapshot,
					"provider_access_default_snapshot": s.ProviderAccessDefaultSnapshot,
					"status":                           nextStatus,
					"started_at":                       utcTimePtr(s.StartedAt),
					"current_period_starts_at":         utcTimePtr(nextPeriodStart),
					"current_period_ends_at":           utcTimePtr(nextPeriodEnd),
					"canceled_at":                      utcTimePtr(finalCanceledAt),
					"ended_at":                         utcTimePtr(nextEndedAt),
					"end_reason":                       nextEndReason,
					"cancel_at_period_end":             stayScheduled,
				},
			}); err != nil {
				return nil, fmt.Errorf("fill in the book's cancels: %w", err)
			}
			factAt = factAt.Add(time.Microsecond)
		}
		if s.ProviderReadAt != nil || hasCancelFact[s.ID] {
			er := nextEndReason
			imm := false
			payload := map[string]any{
				"reason":           er,
				"immediate":        imm,
				"reason_only":      true,
				"overwrite_import": !r.Older,
			}
			if finalCanceledAt != nil {
				payload["canceled_at"] = *finalCanceledAt
			}
			if err := subscriptionlog.AppendFact(ctx, l.q, subscriptionlog.FactParams{
				MerchantID:     l.merchant,
				SubscriptionID: s.ID,
				FactType:       subscriptionlog.FactCancelRequested,
				EffectiveAt:    factAt,
				ObservedAt:     l.now.UTC(),
				DedupeKey:      fmt.Sprintf("import_fill_cancel_reason:%s:%s:%s", l.run, s.ID, uuidutil.NewV7()),
				Source:         "import",
				EndReason:      &er,
				Immediate:      &imm,
				Payload:        payload,
			}); err != nil {
				return nil, fmt.Errorf("fill in the book's cancels: %w", err)
			}
		}
		if factAt.After(reprojNow) {
			reprojNow = factAt
		}
		toReproject = append(toReproject, s.ID)
	}

	filled := make(map[uuid.UUID]bool, len(toReproject))
	if len(toReproject) > 0 {
		results, err := subscriptionlog.ReprojectInTx(
			ctx,
			l.db,
			l.merchant,
			toReproject,
			reprojNow,
			subscriptionlog.WithSkipActions(),
			subscriptionlog.WithSkipVerification(),
		)
		if err != nil {
			return nil, fmt.Errorf("fill in the book's cancels: %w", err)
		}
		for _, res := range results {
			if !res.Changed {
				continue
			}
			c := res.Row
			filled[c.ID] = true
			prev := held[c.ID]
			held[c.ID] = c
			if prev.ProviderReadAt == nil && c.PriceID != nil && c.StartedAt != nil {
				l.mrrIDs = append(l.mrrIDs, c.ID)
			}
		}
	}
	return filled, nil
}

func (l *landing) recordFillCancelOutcomes(rows []endRow, facts map[uuid.UUID]subFact, held map[uuid.UUID]gen.BillingSubscription, filled, priced, started, history map[uuid.UUID]bool) {
	for _, r := range rows {
		f := facts[r.ID]
		sub := held[r.ID]
		note := ""
		curEnd := effectiveEnd(sub)
		switch moved := r.EndedAt != nil && (curEnd == nil || !curEnd.Equal(*r.EndedAt)); {
		case r.Older && moved:
			note = reason(billing.ImportReasonSuperseded, supersededEndedDetail)
		case sub.ProviderReadAt != nil && moved:
			note = reason(billing.ImportReasonProviderRead, "a read of its provider dated its end; the book's end.at was not applied")
		}
		if filled[r.ID] || priced[r.ID] || started[r.ID] || history[r.ID] {
			l.updated(l.heldOutcome(f, sub, note))
			continue
		}
		if note != "" {
			l.skipped(l.heldOutcome(f, sub, note))
			continue
		}
		l.skipped(l.heldOutcome(f, sub, ""))
	}
}

// fillPrices fills price_id on imported subscriptions whose price was not yet recorded.
func (l *landing) fillPrices(ctx context.Context, rows []priceRow, held map[uuid.UUID]gen.BillingSubscription) (map[uuid.UUID]bool, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	targets := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		targets = append(targets, r.ID)
	}
	updated, err := subscriptionlog.FillImportedPrices(ctx, l.q, targets, subscriptionlog.By(ctx, ""), gen.FillImportedPricesParams{MerchantID: l.merchant, Rows: body, Now: l.now})
	if err != nil {
		return nil, fmt.Errorf("fill in the book's prices: %w", err)
	}
	ids := make(map[uuid.UUID]bool, len(updated))
	for _, s := range updated {
		ids[s.ID] = true
		held[s.ID] = s
		if s.PriceID != nil && s.StartedAt != nil {
			if s.ProviderReadAt != nil {
				l.mrrNowIDs = append(l.mrrNowIDs, s.ID)
			} else {
				l.mrrIDs = append(l.mrrIDs, s.ID)
			}
		}
	}
	return ids, nil
}

func canBackfillImportedStart(sub gen.BillingSubscription, declared *time.Time) bool {
	if declared == nil {
		return false
	}
	if sub.StartedAt == nil {
		return true
	}
	return sub.Rail == string(models.RailCCBill) && sub.StartedAt.Equal(sub.CreatedAt) && declared.UTC().Before(sub.StartedAt.UTC())
}

// fillStarts fills started_at on imported subscriptions whose start was not yet recorded,
// even when a provider read already ran without stating a start date (e.g. CCBill).
func (l *landing) fillStarts(ctx context.Context, rows []startRow, held map[uuid.UUID]gen.BillingSubscription) (map[uuid.UUID]bool, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	targets := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		targets = append(targets, r.ID)
	}
	updated, err := subscriptionlog.FillMissingImportedStarts(ctx, l.q, targets, subscriptionlog.By(ctx, ""), gen.FillMissingImportedStartsParams{MerchantID: l.merchant, Rows: body, Now: l.now})
	if err != nil {
		return nil, fmt.Errorf("fill in the book's starts: %w", err)
	}
	ids := make(map[uuid.UUID]bool, len(updated))
	for _, s := range updated {
		ids[s.ID] = true
		held[s.ID] = s
		if s.PriceID != nil && s.StartedAt != nil {
			if s.ProviderReadAt != nil {
				l.mrrNowIDs = append(l.mrrNowIDs, s.ID)
			} else {
				l.mrrIDs = append(l.mrrIDs, s.ID)
			}
		}
	}
	return ids, nil
}

// dedupHistoryRows removes duplicate (subscription, starts_at) entries within a
// single landing batch, keeping the latest ends_at for each pair.
func dedupHistoryRows(rows []historyRow) []historyRow {
	if len(rows) <= 1 {
		return rows
	}
	type key struct {
		sub   uuid.UUID
		start int64
	}
	pos := make(map[key]int, len(rows))
	out := make([]historyRow, 0, len(rows))
	for _, r := range rows {
		k := key{sub: r.SubscriptionID, start: r.StartsAt.UTC().UnixNano()}
		if idx, exists := pos[k]; exists {
			if r.EndsAt.After(out[idx].EndsAt) {
				out[idx] = r
			}
			continue
		}
		pos[k] = len(out)
		out = append(out, r)
	}
	return out
}

// landHistory persists closed historical access windows into product_access.
func (l *landing) landHistory(ctx context.Context, rows []historyRow) (map[uuid.UUID]bool, error) {
	rows = dedupHistoryRows(rows)
	if len(rows) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	inserted, err := l.q.LandImportedAccessHistory(ctx, gen.LandImportedAccessHistoryParams{
		MerchantID: l.merchant,
		Now:        l.now,
		Rows:       body,
	})
	if err != nil {
		return nil, fmt.Errorf("land the book's access history: %w", err)
	}
	ids := make(map[uuid.UUID]bool, len(inserted))
	for _, id := range inserted {
		ids[id] = true
	}
	return ids, nil
}

func subscriptionKey(psp uuid.UUID, rail, ref string) string {
	return psp.String() + "\x1f" + strings.ToLower(rail) + "\x1f" + rails.SubscriptionKey(strings.ToLower(rail), ref)
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
