package ledger

import (
	"cmp"
	"context"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// Allowances with overage charge include usage: a metered price rates only
// what of its meter's usage is past them (allowances.Include). What they
// include is decided a quarter hour at a time, under the customer lock, by
// the fold job and by postings, and kept on the usage's lines
// (usage_totals.included) with where each allowance stands
// (included_usage_marks). Pending usage, postings, history and views read
// what is decided and decide the quarter hours since the same way, keeping
// nothing: a gate's view sees the usage an allowance still includes as free
// and the rest at its price.

// includedLines are what allowances include of one customer's usage, by
// currency: all of it (decided, and what a read decides of the rest), and
// what folds and postings decided.
type includedLines struct {
	all, decided map[string]periodTotals
}

func (l *includedLines) of(currency string) (all, decided periodTotals) {
	if l == nil {
		return nil, nil
	}
	return l.all[currency], l.decided[currency]
}

func addLine(t map[string]periodTotals, currency string, period time.Time, k lineKey, quantity, stated int64) {
	if t[currency] == nil {
		t[currency] = periodTotals{}
	}
	t[currency].add(period, k, quantity, stated)
}

// inclusion is what a read of customers' included usage found; with a
// decision, what it adds through its instant, and the marks it moves.
type inclusion struct {
	lines map[uuid.UUID]*includedLines
	// charged are the meters an allowance with overage charge includes.
	charged map[string]bool
	adds    map[uuid.UUID]map[string]periodTotals
	marks   []includedMark
}

type includedMark struct {
	customer uuid.UUID
	meter    string
	allowances.Mark
}

// chargeAllowances are the allowances among defs with overage charge.
func chargeAllowances(defs []allowances.Definition) []allowances.Definition {
	var out []allowances.Definition
	for _, d := range defs {
		if d.Charge() && d.Balanced() {
			out = append(out, d)
		}
	}
	return out
}

// readIncluded reads what allowances with overage charge include of
// customers' usage in the pricing periods still read: what is decided, and
// the quarter hours since, walked from where each allowance stands. With a
// nonzero through it also answers what deciding through it adds. Without
// such an allowance it reads nothing more.
func (s *Service) readIncluded(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, now, through time.Time, history *meterHistory) (*inclusion, error) {
	out := &inclusion{lines: make(map[uuid.UUID]*includedLines, len(customers)), charged: map[string]bool{}, adds: map[uuid.UUID]map[string]periodTotals{}}
	for _, c := range customers {
		out.lines[c] = &includedLines{all: map[string]periodTotals{}, decided: map[string]periodTotals{}}
	}
	if len(customers) == 0 {
		return out, nil
	}
	defs, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	charged := chargeAllowances(defs)
	if len(charged) == 0 {
		return out, nil
	}
	for _, d := range charged {
		out.charged[d.Meter] = true
	}
	since := usageOpenSince(now)
	rows, err := q.ListIncludedUsage(ctx, gen.ListIncludedUsageParams{MerchantID: merchantID, CustomerIds: customers, StartedFrom: since})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if l := out.lines[r.CustomerID]; l != nil {
			k := lineKey{r.MeterKey, r.Cell, r.PriceID}
			addLine(l.decided, r.Currency, r.PeriodStartsAt.UTC(), k, r.Included, r.IncludedStated)
			addLine(l.all, r.Currency, r.PeriodStartsAt.UTC(), k, r.Included, r.IncludedStated)
		}
	}
	store := s.eventStore(q)
	if store == nil {
		return out, nil
	}
	walks, decidedThrough, floors, err := s.includedWalks(ctx, q, merchantID, customers, charged, now, since)
	if err != nil {
		return nil, err
	}
	buckets, err := history.cover(ctx, store, merchantID, floors, chargedMeters(charged))
	if err != nil {
		return nil, err
	}
	type meterOf struct {
		customer uuid.UUID
		meter    string
	}
	byMeter := map[meterOf][]eventstore.UsageBucket{}
	for _, b := range buckets {
		k := meterOf{b.CustomerID.UUID(), b.Meter}
		byMeter[k] = append(byMeter[k], b)
	}
	for _, c := range customers {
		for meter, charged := range walks[c] {
			rows := byMeter[meterOf{c, meter}]
			slices.SortFunc(rows, func(a, b eventstore.UsageBucket) int {
				return cmp.Or(a.BucketAt.Compare(b.BucketAt), strings.Compare(a.Currency, b.Currency), a.PeriodStartsAt.Compare(b.PeriodStartsAt),
					strings.Compare(a.Cell, b.Cell), compareUUID(a.PriceID, b.PriceID))
			})
			var steps []allowances.Bucket
			for _, r := range rows {
				if n := len(steps); n > 0 && steps[n-1].At.Equal(r.BucketAt) {
					steps[n-1].Units = addSat(steps[n-1].Units, max(r.Quantity, 0))
				} else {
					steps = append(steps, allowances.Bucket{At: r.BucketAt, Units: max(r.Quantity, 0)})
				}
			}
			decided, err := allowances.Include(charged, steps, decidedThrough[c][meter], through, now)
			if err != nil {
				return nil, err
			}
			marking := len(decided.Marks) > 0
			for i, row := 0, 0; i < len(steps); i++ {
				left := decided.Included[i]
				for ; row < len(rows) && rows[row].BucketAt.Equal(steps[i].At); row++ {
					r := rows[row]
					take := min(max(r.Quantity, 0), left)
					if take <= 0 {
						continue
					}
					left -= take
					stated := proRata(r.Stated, take, r.Quantity)
					k := lineKey{meter, r.Cell, r.PriceID}
					addLine(out.lines[c].all, r.Currency, r.PeriodStartsAt, k, take, stated)
					if marking && r.BucketAt.Before(through) {
						if out.adds[c] == nil {
							out.adds[c] = map[string]periodTotals{}
						}
						addLine(out.adds[c], r.Currency, r.PeriodStartsAt, k, take, stated)
					}
				}
			}
			for _, key := range slices.Sorted(func(yield func(string) bool) {
				for k := range decided.Marks {
					if !yield(k) {
						return
					}
				}
			}) {
				out.marks = append(out.marks, includedMark{customer: c, meter: meter, Mark: decided.Marks[key]})
			}
		}
	}
	return out, nil
}

// includedWalks are each customer's charge allowances by meter, at the terms
// their levels give it, each resuming where it stands; how far each meter's
// usage is decided (the latest mark on it, a walk's or not); and the floor
// from which each customer's usage history is read.
func (s *Service) includedWalks(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, charged []allowances.Definition, now, since time.Time) (map[uuid.UUID]map[string][]allowances.Charged, map[uuid.UUID]map[string]time.Time, map[billing.CustomerID]time.Time, error) {
	markRows, err := q.ListIncludedUsageMarks(ctx, gen.ListIncludedUsageMarksParams{MerchantID: merchantID, CustomerIds: customers})
	if err != nil {
		return nil, nil, nil, err
	}
	marks := map[uuid.UUID]map[string]allowances.Mark{}
	decided := map[uuid.UUID]map[string]time.Time{}
	for _, r := range markRows {
		if decided[r.CustomerID] == nil {
			decided[r.CustomerID] = map[string]time.Time{}
		}
		decided[r.CustomerID][r.MeterKey] = later(decided[r.CustomerID][r.MeterKey], r.DecidedThrough.UTC())
		w := allowances.Window{StartsAt: r.WindowStartsAt.UTC(), Open: true}
		if r.WindowEndsAt != nil {
			end := r.WindowEndsAt.UTC()
			w.EndsAt, w.Open = &end, end.After(w.StartsAt)
		}
		if marks[r.CustomerID] == nil {
			marks[r.CustomerID] = map[string]allowances.Mark{}
		}
		marks[r.CustomerID][r.AllowanceKey] = allowances.Mark{Through: r.DecidedThrough.UTC(), Used: r.Used, Stored: allowances.Stored{Key: r.AllowanceKey,
			Balance: r.Balance, Window: w, Terms: allowances.Terms{Amount: r.Amount, MaxRollover: r.MaxRolloverAmount, MinRollover: r.MinRolloverAmount}}}
	}
	grants, err := allowances.LoadBalances(ctx, q, merchantID, customers)
	if err != nil {
		return nil, nil, nil, err
	}
	readers, err := s.allowanceReaders(ctx, q, merchantID, customers, charged, now)
	if err != nil {
		return nil, nil, nil, err
	}
	walks := make(map[uuid.UUID]map[string][]allowances.Charged, len(customers))
	floors := make(map[billing.CustomerID]time.Time, len(customers))
	for _, c := range customers {
		reader, resolved, err := readers[c].Resolved(ctx, charged)
		if err != nil {
			return nil, nil, nil, err
		}
		walks[c] = map[string][]allowances.Charged{}
		floor := now
		for _, d := range resolved {
			// One that gives the customer none includes nothing and bounds
			// nothing: a meter with none left is not walked.
			if d.Amount == 0 {
				continue
			}
			anchors, err := reader.Anchors(ctx, d)
			if err != nil {
				return nil, nil, nil, err
			}
			w := allowances.Charged{Def: d, Anchors: anchors, Floor: later(since, d.CreatedAt).UTC().Truncate(eventstore.HistoryBucket)}
			start := w.Floor
			if m, ok := marks[c][d.Key]; ok {
				w.Mark, start = &m, m.Through
			} else if g, ok := grants[c][d.Key]; ok {
				w.Grant, start = &g, g.Window.StartsAt
			}
			floor = earlier(floor, start)
			walks[c][d.Meter] = append(walks[c][d.Meter], w)
		}
		if len(walks[c]) > 0 {
			floors[billing.CustomerID(c)] = floor.UTC().Truncate(eventstore.HistoryBucket)
		}
	}
	return walks, decided, floors, nil
}

// DecideIncluded decides, under the customers' locks, what allowances with
// overage charge include of their usage in the quarter hours before
// through: it adds it to the usage's lines and moves each allowance's mark
// there. Quarter hours decided before stay as they were.
func (s *Service) DecideIncluded(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, now, through time.Time) error {
	return s.decideIncluded(ctx, q, merchantID, customers, now, through, nil)
}

// decideIncluded is DecideIncluded over usage history read before the locks
// where history covers it.
func (s *Service) decideIncluded(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, now, through time.Time, history *meterHistory) error {
	through = through.UTC().Truncate(eventstore.HistoryBucket)
	inc, err := s.readIncluded(ctx, q, merchantID, customers, now, through, history)
	if err != nil || len(inc.marks) == 0 {
		return err
	}
	add := gen.AddIncludedUsageParams{MerchantID: merchantID, Now: now}
	for _, c := range slices.SortedFunc(func(yield func(uuid.UUID) bool) {
		for c := range inc.adds {
			if !yield(c) {
				return
			}
		}
	}, compareUUID) {
		for _, currency := range slices.Sorted(func(yield func(string) bool) {
			for k := range inc.adds[c] {
				if !yield(k) {
					return
				}
			}
		}) {
			periods := inc.adds[c][currency]
			for _, period := range slices.SortedFunc(func(yield func(time.Time) bool) {
				for p := range periods {
					if !yield(p) {
						return
					}
				}
			}, time.Time.Compare) {
				_, end, err := s.PricingPeriod(ctx, q, merchantID, c, currency, period)
				if err != nil {
					return err
				}
				lines := periods.quantities(period)
				slices.SortFunc(lines, func(a, b periodQuantity) int { return compareLineKeys(a.key, b.key) })
				for _, l := range lines {
					add.CustomerIds, add.Currencies = append(add.CustomerIds, c), append(add.Currencies, currency)
					add.PeriodStartsAts, add.PeriodEndsAts = append(add.PeriodStartsAts, period), append(add.PeriodEndsAts, end)
					add.MeterKeys, add.Cells, add.PriceIds = append(add.MeterKeys, l.key.meter), append(add.Cells, l.key.cell), append(add.PriceIds, l.key.version)
					add.Includeds, add.IncludedStateds = append(add.Includeds, l.quantity), append(add.IncludedStateds, l.stated)
				}
			}
		}
	}
	if len(add.CustomerIds) > 0 {
		if err := q.AddIncludedUsage(ctx, add); err != nil {
			return err
		}
	}
	save := gen.SaveIncludedUsageMarksParams{MerchantID: merchantID}
	for _, m := range inc.marks {
		end := allowances.Epoch
		switch {
		case !m.Window.Open:
			end = m.Window.StartsAt
		case m.Window.EndsAt != nil:
			end = *m.Window.EndsAt
		}
		save.CustomerIds, save.AllowanceKeys, save.MeterKeys = append(save.CustomerIds, m.customer), append(save.AllowanceKeys, m.Key), append(save.MeterKeys, m.meter)
		save.DecidedThroughs, save.Balances, save.Useds = append(save.DecidedThroughs, m.Through), append(save.Balances, m.Balance), append(save.Useds, max(m.Used, 0))
		save.Amounts, save.MaxRolloverAmounts, save.MinRolloverAmounts = append(save.Amounts, m.Terms.Amount), append(save.MaxRolloverAmounts, m.Terms.MaxRollover),
			append(save.MinRolloverAmounts, m.Terms.MinRollover)
		save.WindowStartsAts, save.WindowEndsAts = append(save.WindowStartsAts, m.Window.StartsAt), append(save.WindowEndsAts, end)
	}
	for _, c := range customers {
		s.viewPendingIncluded(q, merchantID, c)
	}
	return q.SaveIncludedUsageMarks(ctx, save)
}

// allowanceReaders are customers' allowance readers at at, their trust
// tiers, levels' entitlements and subscriptions read once for all of them:
// what resolves defs' amounts and windows for each.
func (s *Service) allowanceReaders(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, defs []allowances.Definition, at time.Time) (map[uuid.UUID]allowances.Customer, error) {
	svc := s.WithDatabase(s.db.InTx(q))
	tiers := make(map[uuid.UUID][]string, len(customers))
	currencyTiers := make(map[uuid.UUID]map[string][]string, len(customers))
	for _, c := range customers {
		tiers[c], currencyTiers[c] = []string{merchantconfig.DefaultTrustLevel}, map[string][]string{}
	}
	var order []string
	if allowances.Leveled(defs) {
		qualifying, err := svc.CustomersQualifyingTiers(ctx, customers)
		if err != nil {
			return nil, err
		}
		for _, c := range customers {
			currencyTiers[c] = qualifying[c]
			for _, set := range qualifying[c] {
				for _, tier := range set {
					if !slices.Contains(tiers[c], tier) {
						tiers[c] = append(tiers[c], tier)
					}
				}
			}
		}
		if order, err = svc.TierOrder(ctx); err != nil {
			return nil, err
		}
	}
	entitled, err := allowances.LoadEntitled(ctx, q, merchantID, at, customers, tiers)
	if err != nil {
		return nil, err
	}
	var subscriptions map[uuid.UUID][]allowances.Subscription
	if allowances.SubscriptionAnchored(defs) {
		if subscriptions, err = allowances.LoadSubscriptions(ctx, q, merchantID, customers); err != nil {
			return nil, err
		}
	}
	out := make(map[uuid.UUID]allowances.Customer, len(customers))
	for _, c := range customers {
		var held *allowances.Entitled
		if e, ok := entitled[c]; ok {
			held = &e
		}
		out[c] = allowances.Customer{Q: q, MerchantID: merchantID, CustomerID: c, Now: at, Tiers: tiers[c], CurrencyTiers: currencyTiers[c], TierOrder: order,
			Entitled: held, Subscriptions: subscriptions[c],
			Period: func(ctx context.Context, unit string, when time.Time) (time.Time, time.Time, error) {
				return svc.PricingPeriod(ctx, q, merchantID, c, unit, when)
			}}
	}
	return out, nil
}

// proRata is part of whole's share of amount: amount × part ÷ whole, toward
// zero.
func proRata(amount, part, whole int64) int64 {
	if whole <= 0 || part >= whole {
		return amount
	}
	n := new(big.Int).Mul(big.NewInt(amount), big.NewInt(part))
	return n.Quo(n, big.NewInt(whole)).Int64()
}

// chargedMeters are the meters charged allowances count, sorted.
func chargedMeters(charged []allowances.Definition) []string {
	var out []string
	for _, d := range charged {
		if !slices.Contains(out, d.Meter) {
			out = append(out, d.Meter)
		}
	}
	slices.Sort(out)
	return out
}

// meterHistory is customers' usage history of the charged meters, read from
// each one's floor before their locks.
type meterHistory struct {
	meters []string
	floors map[billing.CustomerID]time.Time
	rows   []eventstore.UsageBucket
}

// includedHistory reads, before the customers' locks, the usage history a
// decision of what allowances with overage charge include walks: from where
// each stands now. Marks and grants only move forward, so it covers them
// under the locks; nil when the merchant has no such allowance.
func (s *Service) includedHistory(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, now time.Time) (*meterHistory, error) {
	store := s.eventStore(q)
	if store == nil || len(customers) == 0 {
		return nil, nil
	}
	defs, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	charged := chargeAllowances(defs)
	if len(charged) == 0 {
		return nil, nil
	}
	_, _, floors, err := s.includedWalks(ctx, q, merchantID, customers, charged, now, usageOpenSince(now))
	if err != nil {
		return nil, err
	}
	h := &meterHistory{meters: chargedMeters(charged), floors: floors}
	h.rows, err = store.MeterBuckets(merchant.WithID(ctx, billing.MerchantID(merchantID)), floors, h.meters)
	return h, err
}

// cover is the history of meters from each customer's floor: what h read,
// and a read now of the customers it does not cover (a floor earlier than
// it read from, as when a customer gained an allowance meanwhile).
func (h *meterHistory) cover(ctx context.Context, store *eventstore.Store, merchantID uuid.UUID, floors map[billing.CustomerID]time.Time, meters []string) ([]eventstore.UsageBucket, error) {
	ctx = merchant.WithID(ctx, billing.MerchantID(merchantID))
	if h == nil || !slices.Equal(h.meters, meters) {
		return store.MeterBuckets(ctx, floors, meters)
	}
	missing := map[billing.CustomerID]time.Time{}
	for c, floor := range floors {
		if read, ok := h.floors[c]; !ok || floor.Before(read) {
			missing[c] = floor
		}
	}
	var out []eventstore.UsageBucket
	for _, r := range h.rows {
		if _, ok := floors[r.CustomerID]; ok {
			if _, again := missing[r.CustomerID]; !again {
				out = append(out, r)
			}
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	rows, err := store.MeterBuckets(ctx, missing, meters)
	return append(out, rows...), err
}
