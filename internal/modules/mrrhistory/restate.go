package mrrhistory

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// Restate writes the named subscriptions' MRR history again from the facts
// a read of their provider recorded (start, paid bills, end, the versions of
// their provider terms), in q's transaction, and keeps the
// life.subscription.price_mismatch finding of each price and terms they
// touch true. Each replaces its own imported level rows: from its start to
// its first live change, at what it added then, else to asOf at what it adds
// now. Its end is its cancel row's. Running it twice writes the same history.
func Restate(ctx context.Context, q *gen.Queries, merchant uuid.UUID, subscriptions []uuid.UUID, asOf time.Time) error {
	ids := sortedUnique(subscriptions)
	if len(ids) == 0 {
		return nil
	}
	if _, ok := q.DBTX().(pgx.Tx); !ok {
		return ErrNoTransaction
	}
	asOf = truncate(asOf)
	subs, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: merchant, Ids: ids})
	if err != nil {
		return fmt.Errorf("mrr history: lock subscriptions: %w", err)
	}
	if err := writeHistory(ctx, q, merchant, subs, asOf); err != nil {
		return fmt.Errorf("mrr history: %w", err)
	}
	if err := syncMismatches(ctx, q, merchant, subs, asOf); err != nil {
		return fmt.Errorf("mrr history: price mismatch: %w", err)
	}
	return nil
}

// span is one subscription's history to write: from its start to its
// cutoff, where it adds cut (or nothing), or to its end.
type span struct {
	sub      *gen.BillingSubscription
	quantity *int32
	cutoff   time.Time
	cut      level
	ends     *time.Time
}

// bill is a paid bill of a subscription, valued by what it paid.
type bill struct {
	at       time.Time
	price    uuid.UUID
	quantity int32
	mrr      int64
}

// segment is a stretch of a subscription at one set of terms.
type segment struct {
	at       time.Time
	ord      int
	price    uuid.UUID
	quantity int32
	billed   *int64
}

// historyLine is a level change a history writes.
type historyLine struct {
	at       time.Time
	currency string
	product  uuid.UUID
	price    uuid.UUID
	before   int64
	after    int64
	cause    string
}

func writeHistory(ctx context.Context, q *gen.Queries, merchant uuid.UUID, subs []gen.BillingSubscription, asOf time.Time) error {
	ids := make([]uuid.UUID, 0, len(subs))
	for i := range subs {
		ids = append(ids, subs[i].ID)
	}
	live, err := q.FirstLiveMRRLevels(ctx, gen.FirstLiveMRRLevelsParams{MerchantID: merchant, SubscriptionIds: ids})
	if err != nil {
		return fmt.Errorf("read live levels: %w", err)
	}
	firstLive := map[uuid.UUID]gen.FirstLiveMRRLevelsRow{}
	for _, l := range live {
		firstLive[l.SubscriptionItemID] = l
	}
	liveItems, err := q.ListLiveSubscriptionItemsBySubscriptions(ctx, gen.ListLiveSubscriptionItemsBySubscriptionsParams{MerchantID: merchant, SubscriptionIds: ids})
	if err != nil {
		return fmt.Errorf("read subscription items: %w", err)
	}
	primaryItemBySub := map[uuid.UUID]gen.BillingSubscriptionItem{}
	for _, it := range liveItems {
		if it.IsPrimary {
			primaryItemBySub[it.SubscriptionID] = it
		}
	}
	billRows, err := q.ListPaidSubscriptionBills(ctx, gen.ListPaidSubscriptionBillsParams{MerchantID: merchant, SubscriptionIds: ids})
	if err != nil {
		return fmt.Errorf("read bills: %w", err)
	}
	priceIDs := make([]uuid.UUID, 0, len(subs)+len(billRows))
	for i := range subs {
		if subs[i].PriceID != nil {
			priceIDs = append(priceIDs, *subs[i].PriceID)
		}
	}
	for _, b := range billRows {
		priceIDs = append(priceIDs, b.PriceID)
	}
	for _, l := range live {
		priceIDs = append(priceIDs, l.PriceID)
	}
	prices, err := loadPrices(ctx, q, merchant, priceIDs)
	if err != nil {
		return err
	}
	bills := map[uuid.UUID][]bill{}
	for _, b := range billRows {
		p := prices[b.PriceID]
		if p == nil {
			continue
		}
		quantity := int32(1)
		if b.Quantity != nil {
			quantity = *b.Quantity
		}
		bills[b.SubscriptionID] = append(bills[b.SubscriptionID], bill{at: b.PeriodStartsAt, price: b.PriceID, quantity: quantity,
			mrr: LineMRR(b.Amount, quantity, b.BillingIntervalMonths, b.BillingIntervalHours, p)})
	}
	versions, err := loadVersions(ctx, q, merchant, ids)
	if err != nil {
		return err
	}
	var rows []logRow
	var deletedCustomers []uuid.UUID
	for i := range subs {
		s := &subs[i]
		primaryItem, ok := primaryItemBySub[s.ID]
		if !ok {
			item, err := syncPrimaryItemForMRR(ctx, q, s)
			if err != nil {
				return err
			}
			primaryItem = item
			primaryItemBySub[s.ID] = primaryItem
		}
		primaryID := primaryItem.ID
		if err := q.NameRestatedSubscription(ctx, s.ID.String()); err != nil {
			return err
		}
		deleted, err := q.DeleteImportedMRRLevels(ctx, gen.DeleteImportedMRRLevelsParams{
			MerchantID:         merchant,
			SubscriptionID:     s.ID,
			SubscriptionItemID: primaryID,
		})
		if err != nil {
			return fmt.Errorf("delete %s's history: %w", s.ID, err)
		}
		if len(deleted) > 0 {
			deletedCustomers = append(deletedCustomers, s.CustomerID)
		}
		// An entry its history said was a return stays one even when
		// StartedAt pulls back: the payments that showed it may since have
		// been pruned. Key by (item, currency, product) earliest entry.
		type earliestReturned struct {
			at       time.Time
			returned bool
		}
		earliest := map[entry]earliestReturned{}
		for _, d := range deleted {
			k := entry{d.SubscriptionItemID, d.Currency, d.ProductID}
			at := truncate(d.OccurredAt)
			if cur, ok := earliest[k]; !ok || at.Before(cur.at) || (at.Equal(cur.at) && d.Returned) {
				earliest[k] = earliestReturned{at: at, returned: d.Returned}
			}
		}
		returned := map[entry]bool{}
		for k, v := range earliest {
			if v.returned {
				returned[k] = true
			}
		}
		if s.PriceID == nil || prices[*s.PriceID] == nil {
			continue
		}
		now, adding, err := levelNow(ctx, q, s, primaryItem.Quantity, asOf)
		if err != nil {
			return err
		}
		sp := &span{sub: s, quantity: primaryItem.Quantity, cutoff: asOf, cut: now}
		l, hasLive := firstLive[primaryID]
		if hasLive {
			sp.cutoff, sp.cut = l.OccurredAt, level{currency: l.Currency, product: l.ProductID, price: l.PriceID, mrr: l.MrrBefore}
		} else if !adding {
			sp.cut.mrr = 0
		}
		if s.Status == "ended" {
			if s.EndedAt == nil {
				// An end no source dated: nothing to write until one does.
				continue
			}
			if end := endOf(s); !end.After(sp.cutoff) {
				sp.ends = &end
			}
		}
		// One that ended with no bill paid added nothing once its provider's
		// read has settled it or once it has been soft-deleted: its customer's
		// next subscription is new, not a reactivation. Before a read
		// (ProviderReadAt == nil) and while not soft-deleted, a book-imported
		// canceled subscription with a recorded start still reconstructs its
		// imported MRR history through its end.
		if s.StartedAt != nil && !(sp.ends != nil && len(bills[s.ID]) == 0 && (s.ProviderReadAt != nil || s.DeletedAt != nil)) {
			for _, h := range spanLines(sp, bills[s.ID], versions[s.ID], prices) {
				// History precedes the first live change: its step there is
				// dated a microsecond before it.
				if hasLive && !h.at.Before(sp.cutoff) {
					h.at = sp.cutoff.Add(-time.Microsecond)
				}
				written := levelRows(s, primaryID, level{currency: h.currency, product: h.product, price: h.price, mrr: h.before},
					level{currency: h.currency, product: h.product, price: h.price, mrr: h.after}, h.at, h.cause, true)
				ek := entry{primaryID, h.currency, h.product}
				if h.before == 0 && returned[ek] {
					delete(returned, ek)
					for j := range written {
						yes := true
						written[j].Returned = &yes
					}
				}
				rows = append(rows, written...)
			}
		}
		// A level the read changed after the subscription's live writes: the
		// level now, recorded as a renewal would be.
		if hasLive && adding {
			latest, err := q.LatestMRRLog(ctx, gen.LatestMRRLogParams{MerchantID: merchant, SubscriptionID: s.ID})
			if err != nil {
				return err
			}
			for j := range latest {
				if latest[j].Kind == "level" && latest[j].SubscriptionItemID != nil && *latest[j].SubscriptionItemID == primaryID {
					rows = append(rows, notBefore(levelRows(s, primaryID, prevLevel(&latest[j]), now, asOf, CauseRenewed, false), latest)...)
				}
			}
		}
	}
	if err := q.NameRestatedSubscription(ctx, ""); err != nil {
		return err
	}
	if err := appendRows(ctx, q, merchant, rows); err != nil {
		return err
	}
	if len(deletedCustomers) > 0 {
		written := make(map[uuid.UUID]struct{}, len(rows))
		for i := range rows {
			written[rows[i].CustomerID] = struct{}{}
		}
		var extra []uuid.UUID
		for _, cid := range deletedCustomers {
			if _, ok := written[cid]; !ok {
				extra = append(extra, cid)
			}
		}
		if len(extra) > 0 {
			if err := q.EnqueueMRRRecompute(ctx, gen.EnqueueMRRRecomputeParams{
				MerchantID:  merchant,
				CustomerIds: sortedUnique(extra),
			}); err != nil {
				return fmt.Errorf("mrr: enqueue restate recompute: %w", err)
			}
		}
	}
	return nil
}

// entry is a history's earliest level entering a product in a currency.
type entry struct {
	item     uuid.UUID
	currency string
	product  uuid.UUID
}

// endOf is when a canceled subscription's MRR ends: an upgrade at its
// decision, else at its end.
func endOf(s *gen.BillingSubscription) time.Time {
	if s.CancelType != nil && *s.CancelType == "upgrade" && s.CanceledAt != nil && s.CanceledAt.Before(*s.EndedAt) {
		return truncate(*s.CanceledAt)
	}
	return truncate(*s.EndedAt)
}

// spanLines are the level changes of one subscription's history: from its
// start on its first bill's terms (its own without one), at each bill that
// changed them and at each later version of its provider terms on its
// price, and, adding MRR at its cutoff, at what it adds then from the
// cutoff. Its end is its cancel row's.
func spanLines(sp *span, paid []bill, versions []version, prices map[uuid.UUID]*gen.BillingPrice) []historyLine {
	s := sp.sub
	starts := *s.StartedAt
	ends := sp.ends
	adding := sp.cut.mrr > 0 && ends == nil
	// Added MRR at its cutoff, or ended by then after it began.
	if !(adding || ends != nil && ends.After(starts)) {
		return nil
	}
	since := starts
	if adding && sp.cutoff.Before(since) {
		since = sp.cutoff
	}
	subQuantity := int32(1)
	if s.Quantity != nil {
		subQuantity = *s.Quantity
	} else if sp.quantity != nil && *sp.quantity > 0 {
		subQuantity = *sp.quantity
	}
	// Each bill's MRR is its own: what it paid over the cycle its line
	// states, never its price's amount today.
	var kept []bill
	for _, b := range paid {
		if !b.at.After(sp.cutoff) && (ends == nil || b.at.Before(*ends)) {
			kept = append(kept, b)
		}
	}
	first := segment{at: since, ord: 0, price: *s.PriceID, quantity: subQuantity}
	if len(kept) > 0 {
		first.price, first.quantity, first.billed = kept[0].price, kept[0].quantity, &kept[0].mrr
	}
	segs := []segment{first}
	for n := 1; n < len(kept); n++ {
		b, prev := kept[n], kept[n-1]
		if b.price == prev.price && b.quantity == prev.quantity && b.mrr == prev.mrr {
			continue
		}
		at := b.at
		if since.After(at) {
			at = since
		}
		segs = append(segs, segment{at: at, ord: n + 1, price: b.price, quantity: b.quantity, billed: &kept[n].mrr})
	}
	// A later version of its terms on its price governs from its first due.
	for n := 1; n < len(versions); n++ {
		v := versions[n]
		if v.price == *s.PriceID && v.from.After(since) && !v.from.After(sp.cutoff) && (ends == nil || v.from.Before(*ends)) {
			segs = append(segs, segment{at: v.from, ord: 1, price: v.price, quantity: subQuantity})
		}
	}
	if adding && (len(kept) > 0 || len(versions) > 0) {
		segs = append(segs, segment{at: sp.cutoff, ord: math.MaxInt32, price: sp.cut.price, quantity: subQuantity})
	}
	slices.SortStableFunc(segs, func(a, b segment) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.ord, b.ord)) })

	// What each segment added: a bill what it paid, else the version of its
	// provider terms in force then when it bills the segment's price, else
	// its price's; the last, of one adding MRR at its cutoff, what it adds
	// then.
	type step struct {
		currency       string
		product, price uuid.UUID
		billed         uuid.UUID
		quantity       int32
		mrr            int64
		at             time.Time
	}
	var steps []step
	for i, g := range segs {
		pr := prices[g.price]
		if pr == nil {
			continue
		}
		last := i == len(segs)-1
		var termed *Terms
		if g.billed == nil {
			termed = termsAt(versions, g.price, g.at)
		}
		st := step{currency: models.DerefStr(pr.Currency), product: pr.ProductID, price: g.price, billed: g.price, quantity: g.quantity, at: g.at}
		switch {
		case last && adding:
			st.currency, st.product, st.price, st.mrr = sp.cut.currency, sp.cut.product, sp.cut.price, sp.cut.mrr
		case termed != nil:
			st.currency = termed.Currency
			st.mrr = LineMRR(termed.Amount, g.quantity, termed.Months, termed.Hours, pr)
		case g.billed != nil:
			st.mrr = *g.billed
		default:
			st.mrr = PriceMRR(pr, &g.quantity)
		}
		steps = append(steps, st)
	}
	var out []historyLine
	add := func(at time.Time, currency string, product, price uuid.UUID, before, after int64, cause string) {
		if before != after {
			out = append(out, historyLine{at: truncate(at), currency: currency, product: product, price: price, before: before, after: after, cause: cause})
		}
	}
	// Entering, changing, or leaving one product and entering another.
	for n, st := range steps {
		if n == 0 {
			add(st.at, st.currency, st.product, st.price, 0, st.mrr, CauseSubscribed)
			continue
		}
		prev := steps[n-1]
		if st.currency == prev.currency && st.product == prev.product {
			cause := CausePriceChange
			if st.billed == prev.billed && st.quantity != prev.quantity {
				cause = CauseSeatChange
			}
			add(st.at, st.currency, st.product, st.price, prev.mrr, st.mrr, cause)
			continue
		}
		add(st.at, prev.currency, prev.product, prev.price, prev.mrr, 0, CausePriceChange)
		add(st.at, st.currency, st.product, st.price, 0, st.mrr, CausePriceChange)
	}
	return out
}
