package billingimport

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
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

// subscriptions lands the book's subscriptions. A new one lands unverified,
// awaiting its provider's read, with no start or period, and its member keeps
// its product until that read decides it (keepAccess); one with an end lands
// canceled as its source ended it, keeping access until a future end. One
// already held keeps every fact a read of its provider established: the book
// fills in an end on a row no read has settled, and why it ended where
// nothing recorded it. A book never ends a row a read found live: that is a
// conflict for an operator. A book older than a row's latest applied
// declaration moves no end and fills only what that left unrecorded.
func (l *landing) subscriptions(ctx context.Context) error {
	if len(l.book.Subscriptions) == 0 {
		return nil
	}
	facts, err := l.checkSubscriptions(ctx)
	if err != nil || len(facts) == 0 {
		return err
	}
	facts, aliases := l.groupSubscriptions(facts)
	sources := make([]string, 0, len(facts))
	lookup := gen.ListSubscriptionsByPSPSubIDsParams{MerchantID: l.merchant}
	for _, f := range facts {
		sources = append(sources, f.recordSource)
		if f.d.RailSubscriptionID != "" {
			if f.d.SourceID != f.recordSource {
				sources = append(sources, f.d.SourceID)
			}
			sources = append(sources, aliases[f.d.SourceID]...)
			lookup.PspIds, lookup.Rails, lookup.Refs = append(lookup.PspIds, f.psp), append(lookup.Rails, string(f.d.Rail)), append(lookup.Refs, f.d.RailSubscriptionID)
		}
	}
	records, err := l.recordsOf(ctx, recordSubscription, sources)
	if err != nil {
		return err
	}
	held := map[string]gen.BillingSubscription{}
	var ids []uuid.UUID
	if len(lookup.Refs) > 0 {
		rows, err := l.q.ListSubscriptionsByPSPSubIDs(ctx, lookup)
		if err != nil {
			return fmt.Errorf("read the book's subscriptions: %w", err)
		}
		for _, r := range rows {
			held[subscriptionKey(r.AskedPspID, r.AskedRail, r.AskedRef)] = r.BillingSubscription
			ids = append(ids, r.BillingSubscription.ID)
		}
	}
	// A record of a row named by a charge holds the subscription it landed
	// as, pending or resolved.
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
			return fmt.Errorf("read the book's pending subscriptions: %w", err)
		}
		for _, r := range rows {
			held[r.ID.String()] = r
			ids = append(ids, r.ID)
		}
	}
	// Each row is decided as it stands once locked: a provider read lands
	// wholly before the book or after it.
	if len(ids) > 0 {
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
			sub.Status, sub.ProviderReadAt, sub.StartedAt, sub.EndedAt, sub.PriceID, sub.ProductID = c.Status, c.ProviderReadAt, c.StartedAt, c.EndedAt, c.PriceID, c.ProductID
			held[key] = sub
		}
	}

	type heldSub struct {
		f   subFact
		sub gen.BillingSubscription
	}
	var fresh []landRow
	freshFacts := map[uuid.UUID]subFact{}
	byID := map[uuid.UUID]gen.BillingSubscription{}
	var retry []uuid.UUID
	var unread []member
	var ends, fills []endRow
	endFacts := map[uuid.UUID]subFact{}
	var prices []priceRow
	var starts []startRow
	var history []historyRow
	var keptHeld []heldSub
	queuePrice := func(sub gen.BillingSubscription, price *gen.BillingPrice) {
		if sub.PriceID == nil && price != nil && price.ProductID == sub.ProductID {
			prices = append(prices, priceRow{
				ID:                            sub.ID,
				PriceID:                       price.ID,
				ProductID:                     price.ProductID,
				AccessDurationHoursSnapshot:   price.AccessDurationHours,
				ProviderAccessDefaultSnapshot: price.ProviderAccessDefault,
			})
		}
	}
	queueHistory := func(subID, customerID, productID uuid.UUID, windows []billing.DeclaredAccessWindow) {
		for _, w := range windows {
			history = append(history, historyRow{
				SubscriptionID: subID,
				CustomerID:     customerID,
				ProductID:      productID,
				StartsAt:       w.StartsAt.UTC(),
				EndsAt:         w.EndsAt.UTC(),
			})
		}
	}
	for _, f := range facts {
		key := f.key()
		rec, recorded := records[f.recordSource]
		if f.d.RailSubscriptionID != "" {
			pending := func(source string) bool {
				legacy, ok := records[source]
				if !ok || legacy.ObjectID == nil {
					return false
				}
				sub, loaded := held[legacy.ObjectID.String()]
				return loaded && sub.PspID == f.psp && sub.RailSubscriptionID == nil
			}
			if pending(f.d.SourceID) || slices.ContainsFunc(aliases[f.d.SourceID], pending) {
				l.refuseSubscription(f, billing.ImportReasonScheduleHeld, "its source, named by a charge, still awaits the schedule a read finds")
				continue
			}
		}
		// A row named by one of its charges is the subscription its record
		// landed as, pending or resolved; a new one lands awaiting its schedule.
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
			byID[sub.ID] = sub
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
		if recorded && rec.State == stateUnresolved && rec.Reason != nil {
			if l.unresolved == nil {
				l.unresolved = map[string]string{}
			}
			l.unresolved[f.d.SourceID] = strings.TrimPrefix(*rec.Reason, string(billing.ImportReasonUnresolved)+": ")
			// A row a read could not settle is read again with each book
			// that names it: its catalog may have changed since.
			if exists && sub.RailSubscriptionID != nil {
				l.reads = append(l.reads, sub.ID)
			} else if exists {
				retry = append(retry, sub.ID)
			}
		}
		switch {
		case charge && (!exists || sub.RailSubscriptionID == nil && models.DerefStr(rec.ProviderRef) != f.d.RailTransactionID):
			l.refuseSubscription(f, billing.ImportReasonSourceMoved, fmt.Sprintf("it landed as subscription %s; it now names another provider subscription", billing.SubscriptionID(*rec.ObjectID)))
		case exists && sub.CustomerID != f.d.Customer.UUID():
			l.refuseSubscription(f, billing.ImportReasonForeignCustomer, "another customer holds the provider subscription")
		case older && (!exists || f.d.End == nil):
			// A newer declaration landed first; this one adds nothing.
			l.res.Skipped = append(l.res.Skipped, f.d.SourceID)
		case older && sub.Status == string(models.StatusEnded):
			e := newEndRow(sub.ID, f.d.End)
			e.Older = true
			fills = append(fills, e)
			endFacts[sub.ID] = f
			queuePrice(sub, f.price)
		case older:
			if err := l.keepOlderEnd(f, sub, rec); err != nil {
				return err
			}
		case !exists:
			row := newLandRow(len(fresh), f)
			fresh = append(fresh, row)
			freshFacts[row.ID] = f
		case f.d.End == nil:
			if sub.SyncStatus != string(models.SyncStatusVerified) && sub.Status != string(models.StatusEnded) && sub.ProviderReadAt == nil && keepsProvisionalAccess(f.d.History, l.accessStart()) {
				unread = append(unread, member{sub.ID, sub.CustomerID, sub.ProductID, nil})
			}
			queuePrice(sub, f.price)
			if sub.ProviderReadAt == nil {
				if sub.StartedAt == nil && f.d.StartedAt != nil {
					starts = append(starts, startRow{ID: sub.ID, StartedAt: f.d.StartedAt.UTC()})
				}
			}
			queueHistory(sub.ID, sub.CustomerID, sub.ProductID, f.d.History)
			keptHeld = append(keptHeld, heldSub{f: f, sub: sub})
		case sub.SyncStatus != string(models.SyncStatusVerified) && sub.Status != string(models.StatusEnded) && sub.ProviderReadAt == nil:
			ends = append(ends, newEndRow(sub.ID, f.d.End))
			endFacts[sub.ID] = f
			queuePrice(sub, f.price)
			if sub.StartedAt == nil && f.d.StartedAt != nil {
				starts = append(starts, startRow{ID: sub.ID, StartedAt: f.d.StartedAt.UTC()})
			}
			queueHistory(sub.ID, sub.CustomerID, sub.ProductID, f.d.History)
		case sub.Status == string(models.StatusEnded):
			fills = append(fills, newEndRow(sub.ID, f.d.End))
			endFacts[sub.ID] = f
			queuePrice(sub, f.price)
			if sub.ProviderReadAt == nil {
				if sub.StartedAt == nil && f.d.StartedAt != nil {
					starts = append(starts, startRow{ID: sub.ID, StartedAt: f.d.StartedAt.UTC()})
				}
			}
			queueHistory(sub.ID, sub.CustomerID, sub.ProductID, f.d.History)
		default:
			if err := l.liveAtProvider(ctx, f, sub); err != nil {
				return err
			}
		}
	}
	freshHistory, err := l.landFresh(ctx, fresh, freshFacts)
	if err != nil {
		return err
	}
	history = append(history, freshHistory...)
	if err := l.keepAccess(ctx, unread); err != nil {
		return err
	}
	if err := l.endUnread(ctx, ends, endFacts, byID); err != nil {
		return err
	}
	if err := reconcile.QueuePSPReads(ctx, l.db, l.merchant, reconcile.PSPReadResolveSchedule, retry, l.now); err != nil {
		return err
	}
	filledIDs, err := l.applyFillCancels(ctx, fills, endFacts, byID)
	if err != nil {
		return err
	}
	pricedIDs, err := l.fillPrices(ctx, prices, byID)
	if err != nil {
		return err
	}
	startedIDs, err := l.fillStarts(ctx, starts, byID)
	if err != nil {
		return err
	}
	historyIDs, err := l.landHistory(ctx, history)
	if err != nil {
		return err
	}
	l.recordFillCancelOutcomes(fills, endFacts, byID, filledIDs, pricedIDs, startedIDs, historyIDs)
	for _, h := range keptHeld {
		sub := h.sub
		if updated, ok := byID[h.sub.ID]; ok {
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
	return nil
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
	if !a.At.Equal(b.At) || a.CancelType != b.CancelType {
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
	for _, s := range l.book.Subscriptions {
		if reason := validSource(s.SourceID); reason != "" {
			return nil, fmt.Errorf("%w: subscriptions: %s", ErrInvalidDeclaredInput, reason)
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
	switch e.CancelType {
	case "", billing.CancelTypeUser, billing.CancelTypeMerchant, billing.CancelTypeExpired, billing.CancelTypeChargeback:
	default:
		return fmt.Sprintf("end.cancel_type %q is none of user, merchant, expired or chargeback", e.CancelType)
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
	return outcome{kind: recordSubscription, source: f.d.SourceID, recordSource: f.recordSource, psp: f.psp, providerRef: ref,
		customer: sub.CustomerID, object: sub.ID, state: state, reason: note, observedAt: &l.book.AsOf}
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
	SubStatus                     *string    `json:"sub_status"`
	SyncStatus                    string     `json:"sync_status"`
	StartedAt                     *time.Time `json:"started_at"`
	EndedAt                       *time.Time `json:"ended_at"`
	Rail                          string     `json:"rail"`
	RailSubscriptionID            *string    `json:"rail_subscription_id"`
	CancelType                    *string    `json:"cancel_type"`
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

func newLandRow(ord int, f subFact) landRow {
	rail := strings.ToLower(string(f.d.Rail))
	r := landRow{Ord: ord, ID: uuidutil.NewV7(), CustomerID: f.d.Customer.UUID(), ProductID: f.product,
		Status: string(models.StatusActive), SyncStatus: string(models.SyncStatusUnverified),
		Rail: rail, RailSubscriptionID: nilIfEmpty(f.d.RailSubscriptionID), PspID: f.psp, CollectionPolicy: string(models.ProviderCollectionPolicy(rail)),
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
		ss := string(models.EndedSubStatusForCancelType(models.CancelType(end.CancelType)))
		r.Status, r.SubStatus, r.SyncStatus, r.EndedAt, r.CanceledAt, r.CancelType = string(models.StatusEnded), &ss, string(models.SyncStatusVerified), end.EndedAt, end.CanceledAt, &end.CancelType
	}
	return r
}

// endRow is an end as the book records it, on one subscription.
type endRow struct {
	ID         uuid.UUID  `json:"id"`
	EndedAt    *time.Time `json:"ended_at"`
	CanceledAt *time.Time `json:"canceled_at"`
	CancelType string     `json:"cancel_type"`
	// Older: a newer declaration landed first; the book moves no end and
	// fills only what that left unrecorded.
	Older bool `json:"older,omitempty"`
}

// newEndRow: a reason the source did not record is unknown, never defaulted.
func newEndRow(id uuid.UUID, e *billing.DeclaredEnd) endRow {
	r := endRow{ID: id, CancelType: string(models.CancelTypeUnknown)}
	if e.CancelType != "" {
		r.CancelType = string(e.CancelType)
	}
	if !e.At.IsZero() {
		at := e.At.UTC()
		r.EndedAt = &at
	}
	if e.CanceledAt != nil {
		at := e.CanceledAt.UTC()
		r.CanceledAt = &at
	}
	return r
}

// landFresh inserts the new rows, each beside any subscription of its
// product the customer holds: the provider bills it either way. One whose
// schedule another landing took meanwhile is blocked alone.
func (l *landing) landFresh(ctx context.Context, rows []landRow, facts map[uuid.UUID]subFact) ([]historyRow, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	inserted, err := subscriptionlog.Write(mrrhistory.ForRestate(ctx), l.q, l.merchant, nil, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.LandImportedSubscriptions(ctx, gen.LandImportedSubscriptionsParams{MerchantID: l.merchant, Rows: body, Now: l.now})
	})
	if err != nil {
		return nil, fmt.Errorf("land the book's subscriptions: %w", err)
	}
	landed := make(map[uuid.UUID]bool, len(inserted))
	for _, s := range inserted {
		landed[s.ID] = true
	}
	var ccbill, pending []uuid.UUID
	var kept []member
	var history []historyRow
	for _, r := range rows {
		f := facts[r.ID]
		if !landed[r.ID] {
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
		accessStart := l.accessStart()
		if r.Status == string(models.StatusEnded) {
			if f.d.End.At.After(accessStart) {
				kept = append(kept, member{r.ID, r.CustomerID, r.ProductID, &f.d.End.At})
			}
		} else if keepsProvisionalAccess(f.d.History, accessStart) {
			kept = append(kept, member{r.ID, r.CustomerID, r.ProductID, nil})
		}
		if r.RailSubscriptionID == nil {
			// Named by a charge: it holds its access while a read finds its
			// schedule.
			pending = append(pending, r.ID)
			l.imported(outcome{kind: recordSubscription, source: f.d.SourceID, recordSource: f.recordSource, psp: f.psp, providerRef: f.d.RailTransactionID,
				customer: r.CustomerID, object: r.ID, state: stateAwaitingSchedule, observedAt: &l.book.AsOf})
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
			customer: r.CustomerID, object: r.ID, state: state, observedAt: &l.book.AsOf})
	}
	if err := l.keepAccess(ctx, kept); err != nil {
		return nil, err
	}
	// CCBill's reads state no start or price by id: its DataLink history does.
	if err := reconcile.QueueCCBillHistory(ctx, l.db, ccbill); err != nil {
		return nil, err
	}
	// A charge's schedule is found by a read of its provider.
	if err := reconcile.QueuePSPReads(ctx, l.db, l.merchant, reconcile.PSPReadResolveSchedule, pending, l.now); err != nil {
		return nil, err
	}
	return history, nil
}

// member is a subscription's customer and the product it grants.
type member struct {
	subscription, customer, product uuid.UUID
	until                           *time.Time
}

// accessStart is when provisional grace access begins for imported
// subscriptions: book.AsOf when the dump predates now, so historical access
// clamped to as_of hands off cleanly to projected provisional access without
// an artificial cliff between as_of and now.
func (l *landing) accessStart() time.Time {
	if !l.book.AsOf.IsZero() && l.book.AsOf.Before(l.now) {
		return l.book.AsOf.UTC()
	}
	return l.now.UTC()
}

// keepsProvisionalAccess reports whether a live (non-ended) imported
// subscription should open provisional grace from accessStart. A book that
// declares no access history fails open until a provider read decides it; a
// book that declares access history keeps provisional access only when at least
// one window reaches accessStart (if every declared window already ended
// strictly before accessStart, the source itself recorded that the customer had
// no access at book.AsOf).
func keepsProvisionalAccess(history []billing.DeclaredAccessWindow, accessStart time.Time) bool {
	if len(history) == 0 {
		return true
	}
	for _, w := range history {
		if !w.EndsAt.Before(accessStart) {
			return true
		}
	}
	return false
}

// keepAccess opens each row's product to its member from book.AsOf (capped at
// now) as renewal grace: until its book's end, or open-ended until a read of
// its provider decides it (its paid period supersedes the window from its
// start; its end revokes it). The window is provisional: the read that dates
// the row's paid-through ends it there (subscriptions.SettleBookAccess). A row
// whose window is open keeps it.
func (l *landing) keepAccess(ctx context.Context, rows []member) error {
	return l.keepAccessFrom(ctx, rows, l.accessStart())
}

func (l *landing) keepAccessFrom(ctx context.Context, rows []member, start time.Time) error {
	at := start.UTC()
	for _, r := range rows {
		if _, err := l.ent.PushAccess(ctx, entitlements.PushAccessParams{UserID: r.customer.String(), CustomerID: r.customer, ProductID: r.product,
			NotBefore: &at, Indefinite: r.until == nil, EndsAt: r.until, SourceType: models.AccessSourceGrace, SourceID: r.subscription.String(),
			Provisional: true}); err != nil {
			return fmt.Errorf("keep subscription %s's access: %w", billing.SubscriptionID(r.subscription), err)
		}
	}
	return nil
}

// endAccess ends, from now, the access an unread row kept: its book ended it.
// An end still ahead keeps its product until then.
func (l *landing) endAccess(ctx context.Context, sub gen.BillingSubscription, end *billing.DeclaredEnd) error {
	reason := models.AccessRevokeAdmin
	if end.CancelType == billing.CancelTypeChargeback {
		reason = models.AccessRevokeChargeback
	}
	if err := l.ent.RevokeSourcesForSubscriptionAsOf(ctx, sub.CustomerID.String(), sub.ID, l.now, reason, models.AccessSourceGrace); err != nil {
		return err
	}
	if end.At.After(l.now) {
		return l.keepAccessFrom(ctx, []member{{sub.ID, sub.CustomerID, sub.ProductID, &end.At}}, l.now)
	}
	return nil
}

// endUnread lands an end on rows no read of their provider has settled.
func (l *landing) endUnread(ctx context.Context, rows []endRow, facts map[uuid.UUID]subFact, held map[uuid.UUID]gen.BillingSubscription) error {
	if len(rows) == 0 {
		return nil
	}
	body, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	targets := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		targets = append(targets, r.ID)
	}
	endedRows, err := subscriptionlog.Write(mrrhistory.ForRestate(ctx), l.q, l.merchant, targets, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.EndUnreadSubscriptions(ctx, gen.EndUnreadSubscriptionsParams{MerchantID: l.merchant, Rows: body, Now: l.now})
	})
	if err != nil {
		return fmt.Errorf("land the book's ends: %w", err)
	}
	ended := make(map[uuid.UUID]gen.BillingSubscription, len(endedRows))
	for _, s := range endedRows {
		ended[s.ID] = s
		held[s.ID] = s
		if s.PriceID != nil && s.StartedAt != nil {
			l.mrrIDs = append(l.mrrIDs, s.ID)
		}
	}
	for _, r := range rows {
		f := facts[r.ID]
		if sub, ok := ended[r.ID]; ok {
			if sub.RailSubscriptionID != nil && needsImportRead(sub.Status, sub.EndedAt, sub.StartedAt, sub.PriceID, l.now) {
				l.reads = append(l.reads, r.ID)
			}
			if err := l.endAccess(ctx, sub, f.d.End); err != nil {
				return err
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

// applyFillCancels fills in what the book owns of ended rows: why they ended
// and, on a row no read settled, its end. An older book's row (Older) moves no
// end and fills only what is unrecorded.
func (l *landing) applyFillCancels(ctx context.Context, rows []endRow, facts map[uuid.UUID]subFact, held map[uuid.UUID]gen.BillingSubscription) (map[uuid.UUID]bool, error) {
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
	changed, err := subscriptionlog.WriteIDs(mrrhistory.ForRestate(ctx), l.q, l.merchant, targets, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]uuid.UUID, error) {
		return q.FillImportedCancels(ctx, gen.FillImportedCancelsParams{MerchantID: l.merchant, Rows: body})
	})
	if err != nil {
		return nil, fmt.Errorf("fill in the book's cancels: %w", err)
	}
	filled := make(map[uuid.UUID]bool, len(changed))
	for _, c := range changed {
		filled[c.ID] = true
		sub := held[c.ID]
		if sub.ProviderReadAt == nil && c.PriceID != nil && c.StartedAt != nil {
			l.mrrIDs = append(l.mrrIDs, c.ID)
		}
		if sub.ProviderReadAt == nil && c.EndedAt != nil && (sub.EndedAt == nil || !sub.EndedAt.Equal(*c.EndedAt)) {
			if err := l.endAccess(ctx, sub, facts[c.ID].d.End); err != nil {
				return nil, err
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
		switch moved := r.EndedAt != nil && (sub.EndedAt == nil || !sub.EndedAt.Equal(*r.EndedAt)); {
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
	updated, err := subscriptionlog.Write(mrrhistory.ForRestate(ctx), l.q, l.merchant, targets, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.FillImportedPrices(ctx, gen.FillImportedPricesParams{MerchantID: l.merchant, Rows: body, Now: l.now})
	})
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

// fillStarts fills started_at on unread subscriptions whose start was not yet recorded.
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
	updated, err := subscriptionlog.Write(mrrhistory.ForRestate(ctx), l.q, l.merchant, targets, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.FillImportedStarts(ctx, gen.FillImportedStartsParams{MerchantID: l.merchant, Rows: body, Now: l.now})
	})
	if err != nil {
		return nil, fmt.Errorf("fill in the book's starts: %w", err)
	}
	ids := make(map[uuid.UUID]bool, len(updated))
	for _, s := range updated {
		ids[s.ID] = true
		held[s.ID] = s
		if s.PriceID != nil && s.StartedAt != nil {
			l.mrrIDs = append(l.mrrIDs, s.ID)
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
