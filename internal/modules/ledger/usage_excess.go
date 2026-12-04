package ledger

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/retention"
)

// Allowances with overage charge include usage: a metered price rates only
// what of its meter's usage they leave (allowances.Walk), judged in time
// order over the meter's charged usage in the event store, each use at its
// own instant, in the window its allowance places it in, against the amount
// the definition in force and the customer's levels gave it then. Pending
// usage, postings, history, views and gates compute it alike, so when a fold
// or a posting ran never changes what a period bills. Only a checkpoint per
// customer and meter is kept, older than the ingest window, where a walk
// resumes. A posting's positions are what it billed, and a line's billable
// never falls below them.

// excessLine is what allowances leave billable of one priced line's usage in
// one bucket of its meter's charge grid, which ends at end.
type excessLine struct {
	currency string
	end      time.Time
	line     periodLine
	units    int64
}

// excess is what allowances with overage charge leave billable of customers'
// usage: the meters they include, and by customer each priced line's
// billable usage bucket by bucket (before a checkpoint, at it); where each
// allowance stands now, by customer and allowance; and where each meter's
// walk stood at its stop, by customer and meter.
type excess struct {
	charged   map[string]bool
	lines     map[uuid.UUID][]excessLine
	standings map[uuid.UUID]map[string]allowances.ChargeStanding
	states    map[uuid.UUID]map[string]allowances.ChargeState
}

// of is a customer's billable lines in a currency.
func (e *excess) of(customer uuid.UUID, currency string) []excessLine {
	var out []excessLine
	for _, l := range e.lines[customer] {
		if l.currency == currency {
			out = append(out, l)
		}
	}
	return out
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

// chargedMeters are the meters charge allowances count, sorted.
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

// chargeLookback is how far before the oldest period read a walk starts: the
// longest window of a charge allowance, so the one holding the period's
// start is whole, at most a pricing period's longest.
func chargeLookback(charged []allowances.Definition) time.Duration {
	out := time.Duration(0)
	for _, d := range charged {
		p := d.UsagePeriod
		switch {
		case p.Seconds() > 0:
			out = max(out, time.Duration(p.Seconds())*time.Second)
		case p.Months() > 0:
			out = max(out, time.Duration(p.Months())*31*retention.Day)
		default:
			out = retention.MaxPricingPeriod
		}
	}
	return min(out, retention.MaxPricingPeriod)
}

// chargeRead is what a walk of customers' charged usage starts from and
// answers.
type chargeRead struct {
	// checkpoints resumes each customer's meter from its checkpoint; without,
	// each walk starts at the windows holding the oldest period still read.
	checkpoints bool
	// stop ends the walks there (zero: past every use) and answers each
	// meter's state at it.
	stop time.Time
	// standings answers where each charge allowance stands now.
	standings bool
}

// readExcess reads what allowances with overage charge leave billable of
// customers' usage in the pricing periods still read, each charged meter
// walked from its checkpoint.
func (s *Service) readExcess(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, now time.Time) (*excess, error) {
	return s.walkCharged(ctx, q, merchantID, customers, now, chargeRead{checkpoints: true})
}

// ChargeStandings are where customers' allowances with overage charge stand
// for a use now, by customer and allowance, as billing's walk of their
// meters reaches it: what a gate prices against.
func (s *Service) ChargeStandings(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, now time.Time) (map[uuid.UUID]map[string]allowances.ChargeStanding, error) {
	ex, err := s.walkCharged(ctx, q, merchantID, customers, now, chargeRead{checkpoints: true, standings: true})
	if err != nil {
		return nil, err
	}
	return ex.standings, nil
}

// walkCharged walks customers' charged meters (allowances.Walk): each
// meter's usage from the event store, from its checkpoint (r.checkpoints)
// or the windows holding the oldest period still read, under the amounts
// the definitions in force and the customers' levels gave them as they
// changed, and the first-use windows folds closed. Without an allowance with
// overage charge it reads nothing more.
func (s *Service) walkCharged(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, now time.Time, r chargeRead) (*excess, error) {
	out := &excess{charged: map[string]bool{}, lines: map[uuid.UUID][]excessLine{},
		standings: map[uuid.UUID]map[string]allowances.ChargeStanding{}, states: map[uuid.UUID]map[string]allowances.ChargeState{}}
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
	keys := make([]string, 0, len(charged))
	for _, d := range charged {
		out.charged[d.Meter] = true
		keys = append(keys, d.Key)
	}
	store := s.eventStore(q)
	if store == nil {
		return out, nil
	}
	meters := chargedMeters(charged)
	points := map[uuid.UUID]map[string]chargeCheckpoint{}
	if r.checkpoints {
		if points, err = loadCheckpoints(ctx, q, merchantID, customers); err != nil {
			return nil, err
		}
	}
	base := usageOpenSince(now).Add(-chargeLookback(charged))
	floors := make(map[billing.CustomerID]map[string]time.Time, len(customers))
	from := base
	for _, c := range customers {
		f := make(map[string]time.Time, len(meters))
		for _, m := range meters {
			f[m] = base
			if p, ok := points[c][m]; ok {
				f[m] = p.at
			}
			if f[m].Before(from) {
				from = f[m]
			}
		}
		floors[billing.CustomerID(c)] = f
	}
	readers, err := s.allowanceReaders(ctx, q, merchantID, customers, charged, now)
	if err != nil {
		return nil, err
	}
	history, err := s.levelHistory(ctx, q, merchantID, customers, from)
	if err != nil {
		return nil, err
	}
	versions, err := allowances.LoadVersions(ctx, q, merchantID, keys)
	if err != nil {
		return nil, err
	}
	stored, err := allowances.LoadBalances(ctx, q, merchantID, customers)
	if err != nil {
		return nil, err
	}
	closed, err := allowances.ClosedWindows(ctx, q, merchantID, customers, from)
	if err != nil {
		return nil, err
	}
	rows, err := store.ChargeUsage(merchant.WithID(ctx, billing.MerchantID(merchantID)), floors)
	if err != nil {
		return nil, err
	}
	uses := map[uuid.UUID]map[string][]allowances.ChargeUse{}
	for _, row := range rows {
		c := row.CustomerID.UUID()
		if uses[c] == nil {
			uses[c] = map[string][]allowances.ChargeUse{}
		}
		uses[c][row.Meter] = append(uses[c][row.Meter], allowances.ChargeUse{At: row.At, Line: row.Line, Units: row.Units})
	}
	for _, c := range customers {
		reader, ok := readers[c]
		if !ok {
			continue
		}
		for _, meter := range meters {
			floor := floors[billing.CustomerID(c)][meter]
			var charging []allowances.Charging
			for _, d := range charged {
				if d.Meter != meter {
					continue
				}
				anchors, err := reader.Anchors(ctx, d)
				if err != nil {
					return nil, err
				}
				ch := allowances.Charging{Def: d, Anchors: anchors, Amounts: reader.Steps(d, versions[d.Key], history[c], floor, now), Closed: closed[c][d.Key]}
				if g, ok := stored[c][d.Key]; ok {
					ch.Stored = &g
				}
				charging = append(charging, ch)
			}
			grid := allowances.ChargeGrid(defs, meter)
			var state *allowances.ChargeState
			if p, ok := points[c][meter]; ok {
				state = &allowances.ChargeState{Through: p.at, Windows: p.windows}
				for _, l := range p.excess {
					out.lines[c] = append(out.lines[c], excessLine{currency: l.Currency, end: p.at,
						line: periodLine{l.PeriodStartsAt.UTC(), lineKey{meter, l.Cell, l.PriceID}}, units: l.Units})
				}
			}
			walk := allowances.NewWalk(charging, grid, now, state)
			left, err := walk.Take(uses[c][meter], r.stop)
			if err != nil {
				return nil, err
			}
			for _, e := range left {
				out.lines[c] = append(out.lines[c], excessLine{currency: e.Line.Currency, end: e.At.Add(grid),
					line: periodLine{e.Line.PeriodStartsAt.UTC(), lineKey{meter, e.Line.Cell, e.Line.PriceID}}, units: e.Units})
			}
			if r.standings {
				standings, err := walk.Standings(now)
				if err != nil {
					return nil, err
				}
				if out.standings[c] == nil {
					out.standings[c] = map[string]allowances.ChargeStanding{}
				}
				for _, st := range standings {
					out.standings[c][st.Allowance] = st
				}
			}
			if !r.stop.IsZero() {
				if out.states[c] == nil {
					out.states[c] = map[string]allowances.ChargeState{}
				}
				out.states[c][meter] = walk.State(r.stop)
			}
		}
	}
	return out, nil
}

// levelHistory is what customers' levels read over time, from from on: the
// boolean entitlements their products gave them, the catalog's grants as
// each revision gave them, and the trust tiers they qualified on as their
// receivables' tiers changed, each read in one statement.
func (s *Service) levelHistory(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, from time.Time) (map[uuid.UUID]allowances.History, error) {
	out := make(map[uuid.UUID]allowances.History, len(customers))
	held, err := q.ListCustomersProductEntitlementIntervals(ctx, gen.ListCustomersProductEntitlementIntervalsParams{MerchantID: merchantID, CustomerIds: customers, HeldFrom: from})
	if err != nil {
		return nil, err
	}
	grantRows, err := q.ListCatalogGrantVersions(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	grants := make([]allowances.GrantVersion, len(grantRows))
	for i, g := range grantRows {
		grants[i] = allowances.GrantVersion{Tier: g.Tier, Entitlements: g.Entitlements, From: g.EffectiveFrom.UTC()}
	}
	changes, err := q.ListCustomersTierChanges(ctx, gen.ListCustomersTierChangesParams{MerchantID: merchantID, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	settings, err := s.merchantSettings(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range customers {
		out[c] = allowances.History{Grants: grants}
	}
	for _, r := range held {
		h := out[r.CustomerID]
		e := allowances.Held{Entitlement: r.Entitlement, From: r.StartsAt.UTC()}
		if r.EndsAt != nil {
			end := r.EndsAt.UTC()
			e.To = &end
		}
		h.Held = append(h.Held, e)
		out[r.CustomerID] = h
	}
	// Each change sets its currency's tiers; the customer qualifies on every
	// currency's, from the instant on.
	type pair struct{ assigned, earned *string }
	byCurrency := map[uuid.UUID]map[string]pair{}
	for _, r := range changes {
		if byCurrency[r.CustomerID] == nil {
			byCurrency[r.CustomerID] = map[string]pair{}
		}
		byCurrency[r.CustomerID][r.Currency] = pair{r.AssignedTier, r.EarnedTier}
		tiers := []string{merchantconfig.DefaultTrustLevel}
		for _, cur := range slices.Sorted(maps.Keys(byCurrency[r.CustomerID])) {
			p := byCurrency[r.CustomerID][cur]
			qualifying, err := settings.QualifyingTiers(p.assigned, p.earned, false)
			if err != nil {
				return nil, err
			}
			for _, t := range qualifying {
				if !slices.Contains(tiers, t) {
					tiers = append(tiers, t)
				}
			}
		}
		h := out[r.CustomerID]
		at := r.ChangedAt.UTC()
		if n := len(h.Tiers); n > 0 && h.Tiers[n-1].At.Equal(at) {
			h.Tiers[n-1].Tiers = tiers
		} else {
			h.Tiers = append(h.Tiers, allowances.TierSet{At: at, Tiers: tiers})
		}
		out[r.CustomerID] = h
	}
	return out, nil
}

// chargeCheckpoint is where a customer's charged meter stood at at: its
// allowances' windows, and what they left billable before it of each priced
// line of a period still read.
type chargeCheckpoint struct {
	at      time.Time
	windows []allowances.ChargeWindow
	excess  []checkpointLine
}

// checkpointLine is what allowances left billable before a checkpoint of
// one priced line.
type checkpointLine struct {
	Currency       string    `json:"currency"`
	PeriodStartsAt time.Time `json:"period_starts_at"`
	PriceID        uuid.UUID `json:"price_id"`
	Cell           string    `json:"cell"`
	Units          int64     `json:"units,string"`
}

// loadCheckpoints reads customers' charged meters' checkpoints, by customer
// and meter.
func loadCheckpoints(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID) (map[uuid.UUID]map[string]chargeCheckpoint, error) {
	rows, err := q.ListChargeCheckpoints(ctx, gen.ListChargeCheckpointsParams{MerchantID: merchantID, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]map[string]chargeCheckpoint, len(customers))
	for _, r := range rows {
		p := chargeCheckpoint{at: r.CheckpointAt.UTC()}
		if err := json.Unmarshal(r.Windows, &p.windows); err != nil {
			return nil, fmt.Errorf("charge checkpoint windows: %w", err)
		}
		if err := json.Unmarshal(r.Excess, &p.excess); err != nil {
			return nil, fmt.Errorf("charge checkpoint excess: %w", err)
		}
		if out[r.CustomerID] == nil {
			out[r.CustomerID] = map[string]chargeCheckpoint{}
		}
		out[r.CustomerID][r.MeterKey] = p
	}
	return out, nil
}

// chargeCheckpointAt is where a checkpoint taken at now stands: the UTC
// midnight a day before the oldest instant intake still admits usage at, as
// a read may yet see it, so no usage before it still arrives. Midnight is on
// every charge grid.
func chargeCheckpointAt(now time.Time) time.Time {
	return now.UTC().Add(-retention.UsageIngestWindow - UsageReadLag - retention.Day).Truncate(retention.Day)
}

// chargeCheckpoints are customers' charged meters' checkpoints moved to
// chargeCheckpointAt(now), for those older or missing: each walked from
// where it stood to there, the excess it left added to what it held, and
// the periods no read reaches dropped. Read before the fold job's locks and
// written under them; a write never moves one back.
func (s *Service) chargeCheckpoints(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, now time.Time) ([]byte, error) {
	target := chargeCheckpointAt(now)
	points, err := loadCheckpoints(ctx, q, merchantID, customers)
	if err != nil {
		return nil, err
	}
	var due []uuid.UUID
	for _, c := range customers {
		if len(points[c]) == 0 || slices.ContainsFunc(slices.Collect(maps.Values(points[c])), func(p chargeCheckpoint) bool { return p.at.Before(target) }) {
			due = append(due, c)
		}
	}
	if len(due) == 0 {
		return nil, nil
	}
	ex, err := s.walkCharged(ctx, q, merchantID, due, now, chargeRead{checkpoints: true, stop: target})
	if err != nil {
		return nil, err
	}
	type row struct {
		CustomerID   uuid.UUID                 `json:"customer_id"`
		MeterKey     string                    `json:"meter_key"`
		CheckpointAt time.Time                 `json:"checkpoint_at"`
		Windows      []allowances.ChargeWindow `json:"windows"`
		Excess       []checkpointLine          `json:"excess"`
	}
	read := usageOpenSince(now)
	var rows []row
	for _, c := range due {
		for _, meter := range slices.Sorted(maps.Keys(ex.states[c])) {
			if p, ok := points[c][meter]; ok && !p.at.Before(target) {
				continue
			}
			sums := map[checkpointLine]int64{}
			for _, l := range ex.lines[c] {
				if l.line.key.meter != meter || l.end.After(target) || l.line.period.Before(read) {
					continue
				}
				k := checkpointLine{Currency: l.currency, PeriodStartsAt: l.line.period, PriceID: l.line.key.version, Cell: l.line.key.cell}
				sums[k] = addSat(sums[k], l.units)
			}
			excess := make([]checkpointLine, 0, len(sums))
			for k, units := range sums {
				k.Units = units
				excess = append(excess, k)
			}
			slices.SortFunc(excess, func(a, b checkpointLine) int {
				return cmp.Or(strings.Compare(a.Currency, b.Currency), a.PeriodStartsAt.Compare(b.PeriodStartsAt),
					bytes.Compare(a.PriceID[:], b.PriceID[:]), strings.Compare(a.Cell, b.Cell))
			})
			rows = append(rows, row{CustomerID: c, MeterKey: meter, CheckpointAt: target, Windows: ex.states[c][meter].Windows, Excess: excess})
		}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return json.Marshal(rows)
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
	var subscriptions map[uuid.UUID][]allowances.Subscription
	if allowances.SubscriptionAnchored(defs) {
		var err error
		if subscriptions, err = allowances.LoadSubscriptions(ctx, q, merchantID, customers); err != nil {
			return nil, err
		}
	}
	out := make(map[uuid.UUID]allowances.Customer, len(customers))
	for _, c := range customers {
		periods := map[string]pricingPeriod{}
		out[c] = allowances.Customer{Q: q, MerchantID: merchantID, CustomerID: c, Now: at, Tiers: tiers[c], CurrencyTiers: currencyTiers[c], TierOrder: order,
			Entitled: &allowances.Entitled{Entitlements: map[string]bool{}}, Subscriptions: subscriptions[c],
			Period: func(ctx context.Context, unit string, when time.Time) (time.Time, time.Time, error) {
				// A walk locates its windows in time order: the period it
				// read last holds most.
				if p, ok := periods[unit]; ok && !when.Before(p.start) && when.Before(p.end) {
					return p.start, p.end, nil
				}
				start, end, err := svc.PricingPeriod(ctx, q, merchantID, c, unit, when)
				if err == nil {
					periods[unit] = pricingPeriod{start, end}
				}
				return start, end, err
			}}
	}
	return out, nil
}

type pricingPeriod struct{ start, end time.Time }

// proRata is part's share of amount out of whole: amount × part ÷ whole,
// toward zero.
func proRata(amount, part, whole int64) int64 {
	if whole <= 0 || part >= whole {
		return amount
	}
	n := new(big.Int).Mul(big.NewInt(amount), big.NewInt(part))
	return n.Quo(n, big.NewInt(whole)).Int64()
}
