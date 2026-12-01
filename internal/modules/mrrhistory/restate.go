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
// touch true. Each runs from its start to its
// first live change, at what it added then (a scheduled end whose instant
// has passed is one), else to asOf at what it adds now. Its customers'
// earlier histories are written again with it, each movement classified by
// the customer's MRR then, live movements included and left as written.
func Restate(ctx context.Context, q *gen.Queries, merchant uuid.UUID, subscriptions []uuid.UUID, asOf time.Time) error {
	ids := sortedUnique(subscriptions)
	if len(ids) == 0 {
		return nil
	}
	if _, ok := q.DBTX().(pgx.Tx); !ok {
		return ErrNoTransaction
	}
	asOf = truncate(asOf)
	subs, err := q.ListMRRSubscriptions(ctx, gen.ListMRRSubscriptionsParams{MerchantID: merchant, Ids: ids})
	if err != nil {
		return fmt.Errorf("mrr history: read subscriptions: %w", err)
	}
	// What it adds now follows what the read recorded; its history counts
	// it, and what that leaves (its risk) is settled after.
	unsettled, err := refresh(ctx, q, merchant, subs, asOf)
	if err != nil {
		return fmt.Errorf("mrr history: refresh: %w", err)
	}
	if err := writeHistory(ctx, q, merchant, subs, asOf); err != nil {
		return fmt.Errorf("mrr history: %w", err)
	}
	if err := settleLater(ctx, q, merchant, unsettled); err != nil {
		return fmt.Errorf("mrr history: settle: %w", err)
	}
	if err := syncMismatches(ctx, q, merchant, subs, asOf); err != nil {
		return fmt.Errorf("mrr history: price mismatch: %w", err)
	}
	return nil
}

// span is one subscription's history to write: from its start (after any
// trial) to its cutoff, where it adds cut (or nothing), or to its end.
type span struct {
	sub    *gen.BillingSubscription
	price  *gen.BillingPrice
	cutoff time.Time
	cut    struct {
		currency       string
		product, price uuid.UUID
		mrr            int64
	}
	ends  *time.Time
	since time.Time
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

// historyLine is a line a history writes.
type historyLine struct {
	customer     uuid.UUID
	at           time.Time
	subscription uuid.UUID
	currency     string
	product      uuid.UUID
	price        uuid.UUID
	before       int64
	after        int64
	cause        string
}

func writeHistory(ctx context.Context, q *gen.Queries, merchant uuid.UUID, subs []gen.BillingSubscription, asOf time.Time) error {
	ids := make([]uuid.UUID, 0, len(subs))
	named := map[uuid.UUID]bool{}
	for i := range subs {
		ids = append(ids, subs[i].ID)
		named[subs[i].CustomerID] = true
	}
	for _, c := range sortedKeys(named) {
		if err := q.LockCustomerMRR(ctx, gen.LockCustomerMRRParams{MerchantID: merchant, CustomerID: c}); err != nil {
			return err
		}
	}
	rows, err := loadCustomerRows(ctx, q, merchant, sortedKeys(named))
	if err != nil {
		return err
	}
	levels := map[uuid.UUID]*customerRow{}
	for _, rs := range rows {
		for _, r := range rs {
			levels[r.SubscriptionID] = r
		}
	}
	// The customers whose history is written: those of the named
	// subscriptions that have an MRR row (a price).
	customerSet := map[uuid.UUID]bool{}
	for i := range subs {
		if _, ok := levels[subs[i].ID]; ok {
			customerSet[subs[i].CustomerID] = true
		}
	}
	customers := sortedKeys(customerSet)
	if len(customers) == 0 {
		return nil
	}
	live, err := q.ListFirstLiveMRRLines(ctx, gen.ListFirstLiveMRRLinesParams{MerchantID: merchant, SubscriptionIds: ids, AsOf: asOf})
	if err != nil {
		return fmt.Errorf("read live lines: %w", err)
	}
	firstLive := map[uuid.UUID]gen.ListFirstLiveMRRLinesRow{}
	for _, l := range live {
		firstLive[l.SubscriptionID] = l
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
	for _, r := range levels {
		priceIDs = append(priceIDs, r.PriceID)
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

	// The subscriptions named: where each runs to.
	inputs := map[uuid.UUID]bool{}
	var spans []*span
	for i := range subs {
		s := &subs[i]
		m, ok := levels[s.ID]
		if !ok {
			continue
		}
		inputs[s.ID] = true
		sp := &span{sub: s, cutoff: asOf}
		sp.cut.currency, sp.cut.product, sp.cut.price = m.Currency, m.ProductID, m.PriceID
		if m.EndsAt == nil || m.EndsAt.After(asOf) {
			sp.cut.mrr = m.MRR
		}
		if l, ok := firstLive[s.ID]; ok {
			sp.cutoff = l.OccurredAt
			sp.cut.currency, sp.cut.product, sp.cut.price, sp.cut.mrr = l.Currency, l.ProductID, l.PriceID, l.MrrBefore
		}
		if s.Status == "canceled" {
			sp.ends = s.EndedAt
		}
		if s.PriceID == nil || s.StartedAt == nil {
			continue
		}
		if sp.price = prices[*s.PriceID]; sp.price == nil {
			continue
		}
		// One that ended with no bill paid added nothing: its customer's
		// next subscription is new, not a reactivation.
		if sp.ends != nil && !sp.ends.After(asOf) && len(bills[s.ID]) == 0 {
			continue
		}
		spans = append(spans, sp)
	}

	versions, err := loadVersions(ctx, q, merchant, ids)
	if err != nil {
		return err
	}

	var lines []historyLine
	for _, sp := range spans {
		lines = append(lines, spanLines(sp, bills[sp.sub.ID], versions[sp.sub.ID], prices)...)
	}

	// What earlier histories wrote of the customers' other subscriptions.
	imported, err := q.ListImportedMRRLines(ctx, gen.ListImportedMRRLinesParams{MerchantID: merchant, CustomerIds: customers})
	if err != nil {
		return fmt.Errorf("read imported lines: %w", err)
	}
	for _, l := range imported {
		if inputs[l.SubscriptionID] {
			continue
		}
		lines = append(lines, historyLine{customer: l.CustomerID, at: l.OccurredAt, subscription: l.SubscriptionID, currency: l.Currency,
			product: l.ProductID, price: l.PriceID, before: l.MrrBefore, after: l.MrrAfter, cause: l.Cause})
	}

	// The customers' histories and their ends ahead go.
	if err := deleteRewritten(ctx, q, merchant, customers, asOf, true); err != nil {
		return err
	}
	ledgers, err := loadLedgers(ctx, q, merchant, customers)
	if err != nil {
		return err
	}
	var out facts
	byCustomer := map[uuid.UUID][]historyLine{}
	for _, l := range lines {
		byCustomer[l.customer] = append(byCustomer[l.customer], l)
	}
	for _, c := range customers {
		moves, err := classify(ctx, q, merchant, c, byCustomer[c], ledgers[c], &out)
		if err != nil {
			return err
		}
		scheduleEnds(&out, c, rows[c], moves, asOf, moves.active(asOf))
	}
	if err := out.write(ctx, q, merchant); err != nil {
		return err
	}
	// The rows the history counted are recorded; their risk is settled at
	// commit.
	return q.MarkMRRRecorded(ctx, gen.MarkMRRRecordedParams{MerchantID: merchant, SubscriptionIds: sortedKeys(inputs), Risk: false})
}

// spanLines are the lines of one subscription's history: from its start on
// its first bill's terms (its own without one), at each bill that changed
// them and at each later version of its provider terms on its price, and,
// adding MRR at its cutoff, at what it adds then from the cutoff; then its
// end.
func spanLines(sp *span, paid []bill, versions []version, prices map[uuid.UUID]*gen.BillingPrice) []historyLine {
	s := sp.sub
	starts := *s.StartedAt
	if sp.price.TrialDurationHours != nil {
		starts = starts.Add(time.Duration(*sp.price.TrialDurationHours) * time.Hour)
	}
	var ends *time.Time
	if sp.cut.mrr == 0 && sp.ends != nil && !sp.ends.After(sp.cutoff) {
		ends = sp.ends
	}
	// Added MRR at its cutoff, or ended by then after it began.
	if !(sp.cut.mrr > 0 || ends != nil && ends.After(starts)) {
		return nil
	}
	since := starts
	if sp.cut.mrr > 0 && sp.cutoff.Before(since) {
		since = sp.cutoff
	}
	subQuantity := int32(1)
	if s.Quantity != nil {
		subQuantity = *s.Quantity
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
	if sp.cut.mrr > 0 && (len(kept) > 0 || len(versions) > 0) {
		segs = append(segs, segment{at: sp.cutoff, ord: math.MaxInt32, price: sp.cut.price, quantity: subQuantity})
	}
	slices.SortStableFunc(segs, func(a, b segment) int { return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.ord, b.ord)) })

	// What each segment added: a bill what it paid, else the version of its
	// provider terms in force then when it bills the segment's price, else
	// its price's; the last, of one that added MRR at its cutoff, what it
	// added then.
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
		case last && sp.cut.mrr > 0:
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
			out = append(out, historyLine{customer: s.CustomerID, at: at, subscription: s.ID, currency: currency, product: product, price: price,
				before: before, after: after, cause: cause})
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
	// Its end, from what its last segment added.
	if ends != nil && len(steps) > 0 {
		st := steps[len(steps)-1]
		add(*ends, st.currency, st.product, st.price, st.mrr, 0, CancelCause(s.CancelType))
	}
	return out
}

// classify writes a customer's history lines into movements: per instant
// and currency whose MRR changed, one classified by the customer's MRR then
// (the movements that stand dated by then and its history before), its
// logo counted across its currencies. It returns the customer's movements
// with the history's.
func classify(ctx context.Context, q *gen.Queries, merchant, customer uuid.UUID, lines []historyLine, stand ledger, out *facts) (ledger, error) {
	type key struct {
		currency string
		at       time.Time
	}
	groups := map[key][]historyLine{}
	for _, l := range lines {
		k := key{l.currency, l.at}
		groups[k] = append(groups[k], l)
	}
	// Events: the standing movements (by instant) before the history's at
	// the same instant.
	type event struct {
		key
		ord   int
		delta int64
		first time.Time
		lines []historyLine
	}
	var events []event
	standing := map[key]*event{}
	for _, m := range stand {
		k := key{m.currency, m.at}
		e, ok := standing[k]
		if !ok {
			e = &event{key: k, ord: 0, first: m.cohort}
			standing[k] = e
		}
		e.delta += m.delta
		if m.cohort.Before(e.first) {
			e.first = m.cohort
		}
	}
	for _, e := range standing {
		events = append(events, *e)
	}
	for k, ls := range groups {
		var delta int64
		for _, l := range ls {
			delta += l.after - l.before
		}
		events = append(events, event{key: k, ord: 1, delta: delta, first: k.at, lines: ls})
	}
	slices.SortFunc(events, func(a, b event) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.ord, b.ord), cmp.Compare(a.currency, b.currency))
	})
	before := map[string]int64{}
	firsts := map[string]*time.Time{}
	active := 0
	moves := slices.Clone(stand)
	for _, e := range events {
		if e.ord == 1 && e.delta == 0 {
			// A move between products at an equal MRR is lines alone.
			for _, l := range e.lines {
				out.lines = append(out.lines, historyRow(nil, l))
			}
			continue
		}
		b := before[e.currency]
		after := b + e.delta
		lg := logo(b, after)
		active += lg
		prior := firsts[e.currency]
		before[e.currency] = after
		if prior == nil || e.first.Before(*prior) {
			f := e.first
			firsts[e.currency] = &f
		}
		if e.ord == 0 {
			continue
		}
		pl := make([]pendingLine, 0, len(e.lines))
		moving := make([]uuid.UUID, 0, len(e.lines))
		for _, l := range e.lines {
			pl = append(pl, pendingLine{subscription: l.subscription, before: l.before, after: l.after, cause: l.cause})
			moving = append(moving, l.subscription)
		}
		cause := explain(pl)
		kind := "contraction"
		switch {
		case b == 0 && prior == nil:
			kind = "new"
		case b == 0:
			kind = "reactivation"
		case after == 0:
			kind = "churn"
		case e.delta > 0:
			kind = "expansion"
		}
		vol := voluntary(kind, cause)
		if kind == "new" && active-lg == 0 {
			paid, err := q.PaidBefore(ctx, gen.PaidBeforeParams{MerchantID: merchant, CustomerID: customer, At: e.at, Moving: moving})
			if err != nil {
				return nil, err
			}
			if paid {
				kind = "reactivation"
			}
		}
		cohort := e.at
		if prior != nil {
			cohort = *prior
		}
		id := newID()
		out.movements = append(out.movements, movement{ID: id, CustomerID: customer, Currency: e.currency, Kind: kind, Delta: e.delta,
			MRRBefore: b, MRRAfter: after, LogoDelta: lg, CustomerLogoDelta: b2i(active > 0) - b2i(active-lg > 0), CohortAt: cohort,
			Cause: cause, Voluntary: vol, OccurredAt: e.at, Imported: true})
		moves = append(moves, movementFact{currency: e.currency, at: e.at, delta: e.delta, cohort: cohort})
		ls := slices.Clone(e.lines)
		slices.SortFunc(ls, func(a, b historyLine) int { return cmp.Compare(a.subscription.String(), b.subscription.String()) })
		for _, l := range ls {
			out.lines = append(out.lines, historyRow(&id, l))
		}
	}
	return moves, nil
}

func historyRow(movementID *uuid.UUID, l historyLine) line {
	return line{ID: newID(), MovementID: movementID, SubscriptionID: l.subscription, ProductID: l.product, PriceID: l.price,
		MRRBefore: l.before, MRRAfter: l.after, Cause: l.cause, OccurredAt: l.at, Currency: l.currency, Imported: true}
}
