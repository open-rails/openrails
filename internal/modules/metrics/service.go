package metrics

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// Service executes validated metrics plans. Merchant scoping is structural:
// every statement runs inside MerchantTx with an explicit merchant predicate.
type Service struct {
	db    *db.DB
	cache *resultCache
}

// NewService binds the metrics engine to the database.
func NewService(database *db.DB) *Service {
	return &Service{db: database}
}

// Column describes one result column.
type Column = billing.MetricsColumn

// MoneyCell is a money measure cell: an exact int64 of the row's currency's
// native units with that currency's decimal scale, encoded as a major-unit
// decimal JSON string like every other monetary value on the wire.
type MoneyCell struct {
	Amount int64
	Scale  int
}

func (c MoneyCell) MarshalJSON() ([]byte, error) {
	return json.Marshal(catalog.FormatDecimal(c.Amount, c.Scale))
}

// RangeOut echoes the resolved query window.
type RangeOut = billing.MetricsResultRange

// Result is the tabular query response: token-lean columns + rows. Leaf
// measures aggregate exactly (int64; money and counts are bigint sums in SQL),
// ratios divide after aggregation. A money cell is a MoneyCell, a count an
// int64, a ratio a float64 (nil when its denominator is zero).
type Result = billing.MetricsResult

// Zone is the accounting timezone of the merchant in context, UTC when no
// settings are bound.
func (s *Service) Zone(ctx context.Context) (*time.Location, error) {
	zone, _, err := s.zoneAndRegistry(ctx)
	return zone, err
}

func (s *Service) zoneAndRegistry(ctx context.Context) (*time.Location, currency.Registry, error) {
	settings, err := merchantconfig.NewStore(s.db).Settings(ctx)
	if errors.Is(err, merchantconfig.ErrNoSettings) {
		return time.UTC, currency.Registry{}, nil
	}
	if err != nil {
		return nil, currency.Registry{}, err
	}
	zone, err := time.LoadLocation(settings.Config.AccountingTimezone)
	if err != nil {
		return nil, currency.Registry{}, err
	}
	return zone, settings.Currencies, nil
}

// Execute runs a validated plan and returns the merged tabular result; a
// plan reading the MRR facts or the live revenue schedules may take its
// figures from the cache (Cache). Every read reports the known-throughs at
// it, never cached, and what they leave unknown (freshness.go).
func (s *Service) Execute(ctx context.Context, plan *Plan) (*Result, error) {
	plan = alignCohortPlan(plan)
	k, err := s.knownAt(ctx, plan)
	if err != nil {
		return nil, err
	}
	figuresFn := s.figures
	if k.hasUndatedHeld(plan) {
		figuresFn = s.execute
	}
	res, err := figuresFn(ctx, plan)
	if err != nil {
		return nil, err
	}
	return s.finalizeFreshness(ctx, plan, k, res, figuresFn)
}

func (s *Service) finalizeFreshness(ctx context.Context, plan *Plan, k *known, res *Result, figures func(context.Context, *Plan) (*Result, error)) (*Result, error) {
	if plan.HasTime {
		k.markSeries(plan, res.Rows)
		k.markSeries(plan, res.CompareRows)
		if err := s.heldBucketsWith(ctx, plan, k, res.Rows, figures); err != nil {
			return nil, err
		}
	} else {
		var err error
		res, err = s.lastKnownWith(ctx, plan, k, res, figures)
		if err != nil {
			return nil, err
		}
	}
	k.gateCohortLTV(plan, res)
	res.Freshness, res.KnownThrough = slices.Clone(k.list), utcPtr(k.knownThrough(plan))
	return res, nil
}

// figures is the plan's result, from the cache when it may answer: a copy
// the caller may change.
func (s *Service) figures(ctx context.Context, plan *Plan) (*Result, error) {
	return s.figuresWith(ctx, plan, false, s.catchUpMRR)
}

func (s *Service) figuresWith(ctx context.Context, plan *Plan, batch bool, catchUp func(context.Context, uuid.UUID, time.Time) bool) (*Result, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if ttl := s.cacheTTL(plan, mid.UUID(), batch); ttl > 0 {
		res, err := s.cache.doTTL(ctx, cacheKey(s.db.DataPool().Schema(), mid.UUID(), plan), ttl, func(ctx context.Context) (*Result, error) {
			return s.executeWithCatchUp(ctx, plan, catchUp)
		})
		return clone(res), err
	}
	return s.executeWithCatchUp(ctx, plan, catchUp)
}

// clone is a copy of res whose rows the caller may change: a computation
// answers every caller waiting on it with one result.
func clone(res *Result) *Result {
	if res == nil {
		return nil
	}
	out := *res
	out.Rows = cloneRows(res.Rows)
	out.CompareRows = cloneRows(res.CompareRows)
	return &out
}

func cloneRows(rows [][]any) [][]any {
	if rows == nil {
		return nil
	}
	out := make([][]any, len(rows))
	for i, row := range rows {
		out[i] = append([]any(nil), row...)
	}
	return out
}

// ExecuteCTE runs a validated plan strictly via direct CTEs (never temp tables
// or the result cache). Intended for parity verification against the temp-table
// execution path.
func (s *Service) ExecuteCTE(ctx context.Context, plan *Plan) (*Result, error) {
	plan = alignCohortPlan(plan)
	k, err := s.knownAt(ctx, plan)
	if err != nil {
		return nil, err
	}
	res, err := s.executeCTE(ctx, plan)
	if err != nil {
		return nil, err
	}
	return s.finalizeFreshness(ctx, plan, k, res, s.executeCTE)
}

func (s *Service) figuresCTE(ctx context.Context, plan *Plan) (*Result, error) {
	return s.figuresCTEWith(ctx, plan, false)
}

func (s *Service) figuresCTEWith(ctx context.Context, plan *Plan, batch bool) (*Result, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if ttl := s.cacheTTL(plan, mid.UUID(), batch); ttl > 0 {
		res, err := s.cache.doTTL(ctx, cacheKey(s.db.DataPool().Schema(), mid.UUID(), plan), ttl, func(ctx context.Context) (*Result, error) {
			return s.executeCTE(ctx, plan)
		})
		return clone(res), err
	}
	return s.executeCTE(ctx, plan)
}

func (s *Service) executeCTE(ctx context.Context, plan *Plan) (*Result, error) {
	return s.executeInSession(ctx, nil, plan)
}

var errProjectionStale = errors.New("metrics: mrr projection changed before snapshot")

func (s *Service) catchUpMRR(ctx context.Context, merchantID uuid.UUID, asOf time.Time) bool {
	if s.db == nil || s.db.DataPool() == nil {
		return false
	}
	ready, err := mrrhistory.CatchUpIfSmall(ctx, s.db.DataPool(), merchantID, asOf, mrrhistory.DefaultInlineCatchUpLimit)
	if err != nil {
		return false
	}
	return ready
}

func (s *Service) execute(ctx context.Context, plan *Plan) (*Result, error) {
	return s.executeWithCatchUp(ctx, plan, s.catchUpMRR)
}

func (s *Service) executeWithCatchUp(ctx context.Context, plan *Plan, catchUp func(context.Context, uuid.UUID, time.Time) bool) (*Result, error) {
	if catchUp == nil {
		catchUp = s.catchUpMRR
	}
	if !usesEventStore(plan) && needsMRRLog(plan) {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, err
		}
		useTemps := !s.db.HasReadPool() && mrrLogExecutions(plan) >= 2
		catchUpReady := canUseProjection(plan) && catchUp(ctx, mid.UUID(), plan.AsOf)
		if catchUpReady || useTemps {
			var del delinquentSet
			hasDel := false
			if needsDelinquent(plan) {
				del, err = s.delinquent(ctx, plan)
				if err != nil {
					return nil, err
				}
				hasDel = true
			}
			reg, hasReg, err := s.preloadRegistry(ctx, plan)
			if err != nil {
				return nil, err
			}
			if catchUpReady {
				var res *Result
				err = s.readSnapshotTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					consistent, chkErr := mrrhistory.IsProjectedSnapshotConsistent(ctx, tx, mid.UUID(), plan.AsOf)
					if chkErr != nil || !consistent {
						return errProjectionStale
					}
					sess := newMRRSession(tx, mid.UUID(), plan.AsOf, del, hasDel, reg, hasReg, true, false)
					var execErr error
					res, execErr = s.executeInSession(ctx, sess, plan)
					return execErr
				})
				if err == nil {
					return res, nil
				}
				if !errors.Is(err, errProjectionStale) {
					return nil, err
				}
			}
			if useTemps {
				var res *Result
				err = s.readTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					sess := newMRRSession(tx, mid.UUID(), plan.AsOf, del, hasDel, reg, hasReg, false, true)
					var execErr error
					res, execErr = s.executeInSession(ctx, sess, plan)
					if execErr != nil {
						return execErr
					}
					return sess.drop(ctx)
				})
				if errors.Is(err, mrrhistory.ErrTempTableUnavailable) {
					return s.executeCTE(ctx, plan)
				}
				return res, err
			}
		}
	}
	return s.executeCTE(ctx, plan)
}

func (s *Service) executeInSession(ctx context.Context, sess *mrrSession, plan *Plan) (*Result, error) {
	plan = alignCohortPlan(plan)
	rows, truncated, err := s.runCutInSession(ctx, sess, plan)
	if err != nil {
		return nil, err
	}
	res := &Result{
		Timezone:  plan.zone().String(),
		Range:     RangeOut{From: plan.From.UTC(), To: plan.To.UTC()},
		Columns:   columns(plan),
		Rows:      rows,
		Truncated: truncated,
	}
	if plan.HasTime {
		res.Grain = plan.Grain
	}
	if plan.Compare != "" {
		prev := *plan
		if plan.Compare == "previous_year" {
			prev.From, prev.To = yearBefore(plan.From, plan.zone()), yearBefore(plan.To, plan.zone())
		} else {
			prev.From, prev.To = plan.From.Add(-plan.To.Sub(plan.From)), plan.From
		}
		prev.Compare = ""
		if prev.HasTime {
			prev.Buckets, _ = calendarutil.Buckets(prev.From, prev.To, prev.Grain, prev.zone(), MaxBuckets)
		}
		prevRows, prevTruncated, err := s.runCutInSession(ctx, sess, &prev)
		if err != nil {
			return nil, err
		}
		res.CompareRange = &RangeOut{From: prev.From.UTC(), To: prev.To.UTC()}
		res.CompareRows = prevRows
		res.Truncated = res.Truncated || prevTruncated
		if !plan.HasTime {
			if err := s.levelChangesInSession(ctx, sess, plan, prev.To, res); err != nil {
				return nil, err
			}
		}
	}
	return res, nil
}

// riskHasStateOnlyReasons reports whether an mrr_at_risk query's current point
// reads state-only risk reasons (card_expiring, delinquent) that mrr_rk and
// net_new_mrr_at_risk do not track historically, and whether it also includes
// historically tracked status reasons (past_due, needs_payment_method,
// unverified).
func riskHasStateOnlyReasons(plan *Plan) (hasStateOnly, hasHistorical bool) {
	if plan.To.Before(plan.AsOf) {
		return false, true
	}
	reasons := plan.Filters["risk_reason"]
	if len(reasons) == 0 {
		return true, true
	}
	for _, r := range reasons {
		switch r {
		case "card_expiring", "delinquent":
			hasStateOnly = true
		default:
			hasHistorical = true
		}
	}
	return hasStateOnly, hasHistorical
}

// levelChangesInSession compares a figure's levels by their change: each
// level's comparison is the level less its change since the comparison
// window's end, read from the measure its registry entry names (Change), so
// the difference is the business's: a correction is no growth. A level whose
// change cannot be read under the query's dimensions and filters has no
// comparison: never the level then.
func (s *Service) levelChangesInSession(ctx context.Context, sess *mrrSession, plan *Plan, since time.Time, res *Result) error {
	type pair struct{ level, change int }
	var pairs []pair
	var changes []*Measure
	var blank []int
	for i, m := range plan.Measures {
		if m.Name == "mrr_at_risk" || m.Name == "subscribers_at_risk" {
			hasStateOnly, _ := riskHasStateOnlyReasons(plan)
			if hasStateOnly {
				// RiskNowSQL includes state-only reasons (card_expiring,
				// delinquent) that mrr_rk and net_new_mrr_at_risk do not track
				// historically. Comparing live RiskNowSQL against historical
				// mrr_rk (or subtracting status-only net_new_mrr_at_risk) is
				// apples-to-oranges and fabricates jumps from $0.00 / 0 users;
				// blank the comparison instead.
				blank = append(blank, i)
				continue
			}
		}
		if m.Change == "" {
			continue
		}
		c := measureByName[m.Change]
		takes := !slices.ContainsFunc(plan.Dims, func(d string) bool { return !c.allowsDim(d) })
		for d := range plan.Filters {
			takes = takes && c.allowsDim(d)
		}
		if !takes {
			blank = append(blank, i)
			continue
		}
		pairs = append(pairs, pair{level: i, change: len(changes)})
		changes = append(changes, c)
	}
	if len(pairs) == 0 && len(blank) == 0 {
		return nil
	}
	n := len(plan.Dims)
	key := func(row []any) string { return fmt.Sprint(row[:n]) }
	moved := map[string][]any{}
	if len(changes) > 0 {
		sub := *plan
		sub.Measures, sub.From, sub.To, sub.Compare, sub.Order = changes, since, plan.To, "", nil
		rows, _, err := s.runCutInSession(ctx, sess, &sub)
		if err != nil {
			return fmt.Errorf("metrics: level changes: %w", err)
		}
		for _, row := range rows {
			moved[key(row)] = row[n:]
		}
	}
	before := map[string][]any{}
	for _, row := range res.CompareRows {
		before[key(row)] = row
	}
	out := make([][]any, 0, len(res.Rows))
	for _, row := range res.Rows {
		k := key(row)
		cmp := make([]any, len(row))
		if prev, ok := before[k]; ok {
			copy(cmp, prev)
		} else {
			copy(cmp[:n], row[:n])
		}
		delete(before, k)
		for _, i := range blank {
			cmp[n+i] = nil
		}
		for _, p := range pairs {
			var change any
			if m, ok := moved[k]; ok {
				change = m[p.change]
			}
			cmp[n+p.level] = less(row[n+p.level], change)
		}
		out = append(out, cmp)
	}
	for _, prev := range res.CompareRows {
		if _, left := before[key(prev)]; !left {
			continue
		}
		for _, p := range pairs {
			prev[n+p.level] = nil
		}
		for _, i := range blank {
			prev[n+i] = nil
		}
		out = append(out, prev)
	}
	res.CompareRows = out
	return nil
}

// less is a level cell less a change cell of its unit; a missing change is
// none, an unknown level unknown.
func less(level, change any) any {
	switch v := level.(type) {
	case MoneyCell:
		c, _ := change.(MoneyCell)
		return MoneyCell{Amount: v.Amount - c.Amount, Scale: v.Scale}
	case int64:
		c, _ := change.(int64)
		return v - c
	}
	return nil
}

// yearBefore is t a year earlier on zone's calendar: a day's start is the
// same date's start, by date rather than wall clock.
func yearBefore(t time.Time, zone *time.Location) time.Time {
	if t.Equal(calendarutil.DateStart(t, zone)) {
		y, m, d := t.In(zone).Date()
		return calendarutil.DayStart(y-1, m, d, zone).UTC()
	}
	return t.In(zone).AddDate(-1, 0, 0).UTC()
}

func columns(plan *Plan) []Column {
	var cols []Column
	if plan.HasTime {
		cols = append(cols, Column{Name: "time", Kind: "time"})
	}
	for _, d := range plan.Dims {
		cols = append(cols, Column{Name: d, Kind: "dimension"})
	}
	for _, m := range plan.Measures {
		col := Column{Name: m.Name, Kind: "measure", Unit: m.Unit}
		if m.prior() || m.forecast() {
			from, to := priorWindow(plan)
			col.Period = &RangeOut{From: from.UTC(), To: to.UTC()}
		}
		cols = append(cols, col)
	}
	return cols
}

// leaf is one aggregated leaf value: money and counts are exact int64 (their
// statements cast to bigint); the duration measures (days, seconds) are
// float8 and stay floats.
type leaf struct {
	n     int64
	f     float64
	float bool
	// unknown: no value can be told (a forecast without a rate's history).
	unknown bool
}

func (l leaf) add(o leaf) (leaf, error) {
	if l.float || o.float {
		return leaf{f: l.value() + o.value(), float: true}, nil
	}
	if (o.n > 0 && l.n > math.MaxInt64-o.n) || (o.n < 0 && l.n < math.MinInt64-o.n) {
		return leaf{}, fmt.Errorf("balance aggregate does not fit int64")
	}
	return leaf{n: l.n + o.n}, nil
}

func (l leaf) value() float64 {
	if l.float {
		return l.f
	}
	return float64(l.n)
}

// toLeaf reads a scanned aggregate exactly; a non-numeric type is a registry
// bug, not data.
func toLeaf(v any) (leaf, error) {
	switch x := v.(type) {
	case nil:
		return leaf{}, nil
	case int64:
		return leaf{n: x}, nil
	case int32:
		return leaf{n: int64(x)}, nil
	case int16:
		return leaf{n: int64(x)}, nil
	case float64:
		return leaf{f: x, float: true}, nil
	case float32:
		return leaf{f: float64(x), float: true}, nil
	default:
		return leaf{}, fmt.Errorf("leaf measure returned %T, want bigint or float8", v)
	}
}

// group accumulates leaf values for one (bucket, dims...) key.
type group struct {
	bucket time.Time // zero when the plan has no time grouping
	dims   []string
	vals   map[string]leaf // leaf measure -> value
	// months is the group's period in calendar months, trailing the three
	// months ending at its end and prior the three before the range, for
	// PerMonth rates.
	months, trailing, prior float64
}

func groupKey(bucket time.Time, dims []string) string {
	var b strings.Builder
	b.WriteString(bucket.UTC().Format(time.RFC3339))
	for _, d := range dims {
		b.WriteByte(0)
		b.WriteString(d)
	}
	return b.String()
}

func ensureGroup(groups map[string]*group, bucket time.Time, dims []string) *group {
	k := groupKey(bucket, dims)
	g, ok := groups[k]
	if !ok {
		g = &group{bucket: bucket, dims: append([]string(nil), dims...), vals: map[string]leaf{}}
		groups[k] = g
	}
	return g
}

// mrrSession pins a single transaction-local set of ON COMMIT DROP temp tables
// to one merchant and as-of instant, along with pre-fetched per-instant state
// so statements inside the transaction never open nested transactions.
type mrrSession struct {
	tx         pgx.Tx
	merchantID uuid.UUID
	asOf       time.Time
	temps      *mrrhistory.TempTables
	del        delinquentSet
	hasDel     bool
	reg        currency.Registry
	hasReg     bool
	projected  bool
	useTemps   bool
}

func newMRRSession(tx pgx.Tx, merchantID uuid.UUID, asOf time.Time, del delinquentSet, hasDel bool, reg currency.Registry, hasReg bool, projected, useTemps bool) *mrrSession {
	var temps *mrrhistory.TempTables
	if useTemps {
		temps = mrrhistory.NewTempTables(tx, merchantID, asOf)
	}
	return &mrrSession{
		tx:         tx,
		merchantID: merchantID,
		asOf:       asOf,
		temps:      temps,
		del:        del,
		hasDel:     hasDel,
		reg:        reg,
		hasReg:     hasReg,
		projected:  projected,
		useTemps:   useTemps,
	}
}

func (m *mrrSession) matches(merchantID uuid.UUID, asOf time.Time) bool {
	return m != nil && m.merchantID == merchantID && m.asOf.Equal(asOf)
}

func (m *mrrSession) wrap(ctx context.Context, st stmt) (stmt, error) {
	if m.projected && mrrhistory.CanServeLayer2(st.sql) {
		st.args = append(st.args, m.merchantID)
		st.sql = mrrhistory.WithLayer2(st.sql, fmt.Sprintf("$%d::uuid", len(st.args)))
		return st, nil
	}
	if !m.useTemps || m.temps == nil {
		return onLog(st, m.merchantID, m.asOf), nil
	}
	refs := mrrhistory.ReferencedTables(st.sql)
	if len(refs) == 0 {
		return st, nil
	}
	if err := m.temps.Ensure(ctx, refs...); err != nil {
		return stmt{}, err
	}
	st.sql = m.temps.Wrap(st.sql, refs...)
	st.usesTemp = true
	return st, nil
}

func (m *mrrSession) drop(ctx context.Context) error {
	if m == nil || m.temps == nil {
		return nil
	}
	return m.temps.Drop(ctx)
}

func (s *Service) preloadRegistry(ctx context.Context, plan *Plan) (currency.Registry, bool, error) {
	if s.db == nil || !slices.ContainsFunc(plan.Measures, func(m *Measure) bool { return m.Unit == UnitMoney }) {
		return currency.Registry{}, false, nil
	}
	reg, err := merchantconfig.NewStore(s.db).Registry(ctx)
	if err != nil {
		return currency.Registry{}, false, err
	}
	return reg, true, nil
}

func (s *Service) run(ctx context.Context, plan *Plan) ([][]any, error) {
	rows, _, err := s.runCut(ctx, plan)
	return rows, err
}

func (s *Service) runCutInSession(ctx context.Context, sess *mrrSession, plan *Plan) ([][]any, bool, error) {
	if sess == nil {
		return s.runCut(ctx, plan)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	if !sess.matches(mid.UUID(), plan.AsOf) || usesEventStore(plan) {
		return s.runCut(ctx, plan)
	}
	var del delinquentSet
	if needsDelinquent(plan) {
		if !sess.hasDel {
			return s.runCut(ctx, plan)
		}
		del = sess.del
	}
	dunningPolicy, err := entitlements.LoadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return nil, false, err
	}
	stmts, err := compileRawWithProjection(plan, mid.UUID(), nil, del, sess.projected, dunningPolicy)
	if err != nil {
		return nil, false, err
	}
	groups := map[string]*group{}
	if err := s.runForecastInSession(ctx, sess, plan, groups); err != nil {
		return nil, false, err
	}
	for _, st := range stmts {
		if st.loader {
			continue
		}
		if st.usesLog {
			st, err = sess.wrap(ctx, st)
			if err != nil {
				return nil, false, fmt.Errorf("metrics %s: %w", st.family, err)
			}
		}
		if err := scanStmt(ctx, sess.tx, plan, st, groups); err != nil {
			return nil, false, fmt.Errorf("metrics %s: %w", st.family, err)
		}
	}
	if err := s.runRevenue(ctx, sess.tx, plan, mid.UUID(), groups); err != nil {
		return nil, false, fmt.Errorf("metrics revenue: %w", err)
	}
	if err := s.runNewSalesForecast(ctx, sess.tx, plan, mid.UUID(), groups); err != nil {
		return nil, false, fmt.Errorf("metrics new_sales_forecast: %w", err)
	}
	zeroFill(plan, groups)
	reg := sess.reg
	if !sess.hasReg {
		reg, err = s.moneyRegistry(ctx, plan, groups)
		if err != nil {
			return nil, false, err
		}
	}
	rows, err := assemble(plan, groups, reg)
	if err != nil {
		return nil, false, err
	}
	orderRows(plan, rows)
	if len(rows) > plan.Limit {
		return rows[:plan.Limit], true, nil
	}
	return rows, false, nil
}

// runCut is the plan's rows in its order, at most its limit, and whether
// rows past the limit were cut.
func (s *Service) runCut(ctx context.Context, plan *Plan) ([][]any, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	burns, err := s.depletionBurns(ctx, plan)
	if err != nil {
		return nil, false, err
	}
	del, err := s.delinquent(ctx, plan)
	if err != nil {
		return nil, false, err
	}
	dunningPolicy, err := entitlements.LoadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return nil, false, err
	}
	stmts, err := compile(plan, mid.UUID(), burns, del, dunningPolicy)
	if err != nil {
		return nil, false, err
	}

	groups := map[string]*group{}
	if err := s.runUsage(ctx, plan, groups); err != nil {
		return nil, false, err
	}
	if err := s.runForecast(ctx, plan, groups); err != nil {
		return nil, false, err
	}
	err = s.readTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		for _, st := range stmts {
			if st.loader {
				continue
			}
			if err := scanStmt(ctx, tx, plan, st, groups); err != nil {
				return fmt.Errorf("metrics %s: %w", st.family, err)
			}
		}
		if err := s.runRevenue(ctx, tx, plan, mid.UUID(), groups); err != nil {
			return fmt.Errorf("metrics revenue: %w", err)
		}
		if err := s.runNewSalesForecast(ctx, tx, plan, mid.UUID(), groups); err != nil {
			return fmt.Errorf("metrics new_sales_forecast: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}

	zeroFill(plan, groups)
	reg, err := s.moneyRegistry(ctx, plan, groups)
	if err != nil {
		return nil, false, err
	}
	rows, err := assemble(plan, groups, reg)
	if err != nil {
		return nil, false, err
	}
	orderRows(plan, rows)
	if len(rows) > plan.Limit {
		return rows[:plan.Limit], true, nil
	}
	return rows, false, nil
}

// readSnapshotTx opens a REPEATABLE READ, READ ONLY snapshot transaction with
// JIT disabled and a 32MB work_mem floor so projected Layer-2/Layer-3 reads
// (watermark check, queue check, checkpoints, rollups, and multi-tile batches)
// all observe one consistent MVCC snapshot without torn reads.
func (s *Service) readSnapshotTx(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if s.db == nil || s.db.ReadPool() == nil {
		return errProjectionStale
	}
	return s.db.ReadOnlySnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('jit', 'off', true), CASE WHEN pg_size_bytes(current_setting('work_mem')) < 33554432 THEN set_config('work_mem', '32MB', true) END"); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// readTx is the merchant's transaction the plan's statements read in, with
// no JIT and a 32MB work_mem floor: aggregates over one merchant's facts run in
// milliseconds (avoiding JIT compilation overhead and disk spills on mrr_log
// sorts/hash joins, without lowering any higher DBA-configured work_mem).
func (s *Service) readTx(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return s.db.ReadMerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('jit', 'off', true), CASE WHEN pg_size_bytes(current_setting('work_mem')) < 33554432 THEN set_config('work_mem', '32MB', true) END"); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// Explain is EXPLAIN (ANALYZE, FORMAT JSON) of each of the plan's
// statements (Statements) as Execute runs them, in the transaction it reads
// in: what a slow read costs.
func (s *Service) Explain(ctx context.Context, plan *Plan) ([]string, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	del, err := s.delinquent(ctx, plan)
	if err != nil {
		return nil, err
	}
	dunningPolicy, err := entitlements.LoadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return nil, err
	}
	stmts, err := compile(plan, mid.UUID(), nil, del, dunningPolicy)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(stmts))
	err = s.readTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		for i, st := range stmts {
			if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+st.sql, st.args...).Scan(&out[i]); err != nil {
				return fmt.Errorf("metrics %s: %w", st.family, err)
			}
		}
		return nil
	})
	return out, err
}

// rawRow is one scanned SQL row before merging.
type rawRow struct {
	bucket  *time.Time
	nullDim bool
	dims    []string
	vals    []leaf
}

func scanStmt(ctx context.Context, tx pgx.Tx, plan *Plan, st stmt, groups map[string]*group) error {
	args := st.args
	if st.usesTemp {
		args = make([]any, 0, len(st.args)+1)
		args = append(args, pgx.QueryExecModeDescribeExec)
		args = append(args, st.args...)
	}
	rows, err := tx.Query(ctx, st.sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	nDims := len(plan.Dims)
	if st.family == FamDepletion {
		nDims = 0 // depletion supports no dims by construction
	}
	var raws []rawRow
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return err
		}
		r := rawRow{dims: make([]string, nDims), vals: make([]leaf, len(st.leaves))}
		i := 0
		if st.hasTime {
			switch t := vals[i].(type) {
			case time.Time:
				tt := t.UTC()
				r.bucket = &tt
			case nil:
				r.bucket = nil // balance base row
			default:
				return fmt.Errorf("unexpected bucket type %T", vals[i])
			}
			i++
		}
		for d := 0; d < nDims; d++ {
			switch v := vals[i].(type) {
			case string:
				r.dims[d] = v
			case nil:
				r.nullDim = true
			default:
				r.dims[d] = fmt.Sprint(v)
			}
			i++
		}
		for v := 0; v < len(st.leaves); v++ {
			value, err := toLeaf(vals[i])
			if err != nil {
				return fmt.Errorf("measure %s: %w", st.leaves[v].Name, err)
			}
			value.unknown = st.unknownNull && vals[i] == nil
			r.vals[v] = value
			i++
		}
		raws = append(raws, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	// A series read at each bucket's end names the bucket by its start.
	var labels map[int64]time.Time
	if st.atEnd {
		labels = map[int64]time.Time{}
		for i, end := range bucketEnds(plan) {
			labels[end.UnixMicro()] = plan.Buckets[i]
		}
	}
	for _, r := range raws {
		if r.nullDim {
			// Snapshot LEFT JOIN artifact: an empty edge yields NULL dims; the
			// zero-filled bucket is produced later.
			continue
		}
		var bucket time.Time
		if st.hasTime {
			if r.bucket == nil {
				continue
			}
			// Snapshot statements always carry the evaluation edge; without a
			// time grouping it is the plan's single edge — fold into the one
			// zero-bucket group so families merge on the same key.
			if plan.HasTime {
				bucket = *r.bucket
			}
			if labels != nil {
				label, ok := labels[bucket.UnixMicro()]
				if !ok {
					return fmt.Errorf("metrics: %s read at %s, no bucket's end", st.family, bucket.Format(time.RFC3339Nano))
				}
				bucket = label
			}
		}
		g := ensureGroup(groups, bucket, r.dims)
		for i, m := range st.leaves {
			g.vals[m.Name] = r.vals[i]
		}
	}
	return nil
}

// toFloat reads a cell for ordering; money and counts compare exactly as
// integers, ratios as floats.
func toFloat(v any) float64 {
	switch x := v.(type) {
	case nil:
		return 0
	case MoneyCell:
		return float64(x.Amount)
	case int64:
		return float64(x)
	case float64:
		return x
	default:
		return 0
	}
}

// zeroFill guarantees every bucket in range appears for every observed
// dimension combo (a gap is data, not an omission).
func zeroFill(plan *Plan, groups map[string]*group) {
	if !plan.HasTime {
		return
	}
	combos := map[string][]string{}
	for _, g := range groups {
		combos[strings.Join(g.dims, "\x00")] = g.dims
	}
	if len(combos) == 0 && len(plan.Dims) == 0 {
		combos[""] = nil
	}
	for _, dims := range combos {
		if dims == nil {
			dims = make([]string, len(plan.Dims))
		}
		for _, b := range plan.Buckets {
			ensureGroup(groups, b, dims)
		}
	}
}

func (s *Service) moneyRegistry(ctx context.Context, plan *Plan, groups map[string]*group) (currency.Registry, error) {
	hasMoney := slices.ContainsFunc(plan.Measures, func(m *Measure) bool { return m.Unit == UnitMoney })
	if !hasMoney {
		return currency.Registry{}, nil
	}
	needsUnits := false
	if curIdx := slices.Index(plan.Dims, "currency"); curIdx >= 0 {
		for _, g := range groups {
			if curIdx < len(g.dims) && currency.IsUnitCode(g.dims[curIdx]) {
				needsUnits = true
				break
			}
		}
	} else if f := plan.Filters["currency"]; len(f) == 1 && currency.IsUnitCode(f[0]) {
		needsUnits = true
	}
	if !needsUnits || s.db == nil {
		return currency.Registry{}, nil
	}
	return merchantconfig.NewStore(s.db).Registry(ctx)
}

func rowCurrencyScale(plan *Plan, g *group, reg currency.Registry) int {
	var code string
	if curIdx := slices.Index(plan.Dims, "currency"); curIdx >= 0 && curIdx < len(g.dims) {
		code = g.dims[curIdx]
	} else if f := plan.Filters["currency"]; len(f) == 1 {
		code = f[0]
	}
	if u, ok := reg.Lookup(code); ok {
		return u.Decimals
	}
	return 0
}

// assemble builds output rows: time, dims..., then measures in request order.
// Ratios divide after aggregation (zero denominator: null). A dimension combo
// with no non-zero leaf in the range (a measure-level FILTER artifact) is
// dropped; buckets inside a kept combo still zero-fill.
func assemble(plan *Plan, groups map[string]*group, reg currency.Registry) ([][]any, error) {
	signal := map[string]bool{}
	if len(plan.Dims) > 0 {
		for _, g := range groups {
			key := strings.Join(g.dims, "\x00")
			for _, v := range g.vals {
				if v.value() != 0 || v.unknown {
					signal[key] = true
				}
			}
		}
	}
	rows := make([][]any, 0, len(groups))
	// Each bucket ends where the next starts, the last at the range end.
	ends := map[int64]time.Time{}
	for i, b := range plan.Buckets {
		ends[b.UnixNano()] = plan.To
		if i+1 < len(plan.Buckets) {
			ends[b.UnixNano()] = plan.Buckets[i+1]
		}
	}
	for _, g := range groups {
		if len(plan.Dims) > 0 && !signal[strings.Join(g.dims, "\x00")] {
			continue
		}
		start, end := plan.From, plan.To
		if plan.HasTime {
			start, end = later(g.bucket, plan.From), earlier(ends[g.bucket.UnixNano()], plan.To)
		}
		g.months = monthsIn(start, end, plan.zone())
		label := plan.To
		if plan.HasTime {
			label = g.bucket
		}
		from, to := trailingWindow(plan, label)
		g.trailing = monthsIn(from, to, plan.zone())
		from, to = priorWindow(plan)
		g.prior = monthsIn(from, to, plan.zone())
		row := make([]any, 0, 1+len(plan.Dims)+len(plan.Measures))
		if plan.HasTime {
			row = append(row, g.bucket.UTC().Format(time.RFC3339))
		}
		for _, d := range g.dims {
			row = append(row, d)
		}
		scale := rowCurrencyScale(plan, g, reg)
		for _, m := range plan.Measures {
			cell, err := measureValue(m, g, scale)
			if err != nil {
				return nil, err
			}
			row = append(row, cell)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// measureValue renders one cell. A difference of counts is a count. Ratios
// divide exactly (big.Rat) and products multiply so: a money-unit one (an
// average amount, an amount expected) rounds half away from zero to whole
// native units and stays a MoneyCell, checked to fit int64; every other is
// the correctly rounded float of the exact value. Money and counts never
// pass through a float.
func measureValue(m *Measure, g *group, scale int) (any, error) {
	if m.composite() {
		v, ok := componentRat(m, g)
		if !ok {
			return nil, nil
		}
		if m.Unit == UnitMoney {
			cell, err := moneyCellFromRat(v, scale)
			if err != nil {
				return nil, fmt.Errorf("metrics %s: %w", m.Name, err)
			}
			return cell, nil
		}
		if m.Class == ClassDifference && v.IsInt() && v.Num().IsInt64() {
			return v.Num().Int64(), nil
		}
		f, _ := v.Float64()
		return f, nil
	}
	v := g.vals[m.Name]
	switch {
	case v.unknown:
		return nil, nil
	case m.Unit == UnitMoney:
		return MoneyCell{Amount: v.n, Scale: scale}, nil
	case v.float:
		return v.f, nil
	default:
		return v.n, nil
	}
}

// componentRat is a measure as an exact rational; a ratio with a zero
// denominator, or a composite over one, is absent (false).
func componentRat(m *Measure, g *group) (*big.Rat, bool) {
	if m == nil {
		return new(big.Rat), true
	}
	if m.composite() {
		num, ok := componentRat(measureByName[m.Num], g)
		if !ok {
			return nil, false
		}
		den, ok := componentRat(measureByName[m.Den], g)
		if !ok {
			return nil, false
		}
		switch m.Class {
		case ClassDifference:
			return num.Sub(num, den), true
		case ClassProduct:
			return num.Mul(num, den), true
		}
		if den.Sign() == 0 {
			return nil, false
		}
		num.Quo(num, den)
		if m.PerMonth {
			num = perMonth(num, g.period(m))
		}
		if m.Complement {
			num.Sub(big.NewRat(1, 1), num)
		}
		return num, true
	}
	v := g.vals[m.Name]
	if v.unknown {
		return nil, false
	}
	if v.float {
		r, ok := new(big.Rat).SetString(strconv.FormatFloat(v.f, 'f', -1, 64))
		if !ok {
			return nil, false
		}
		return r, true
	}
	return new(big.Rat).SetInt64(v.n), true
}

// period is m's period in months for g: the bucket's, the trailing
// window's, or the three months before the range.
func (g *group) period(m *Measure) float64 {
	switch {
	case m.Prior:
		return g.prior
	case m.Trailing:
		return g.trailing
	}
	return g.months
}

// perMonth is a rate p over a period of months as a monthly rate,
// 1 - (1 - p)^(1/months): a calendar month's rate is itself.
func perMonth(p *big.Rat, months float64) *big.Rat {
	if months <= 0 || months == 1 {
		return p
	}
	f, _ := p.Float64()
	if f >= 1 {
		return big.NewRat(1, 1)
	}
	return new(big.Rat).SetFloat64(-math.Expm1(math.Log1p(-f) / months))
}

// rescalePerMonth re-expresses a monthly-normalized rate computed over
// fromMonths as though the same underlying period rate spanned toMonths:
// 1 - (1 - r)^(fromMonths/toMonths) = 1 - (1 - p)^(1/toMonths).
func rescalePerMonth(r, fromMonths, toMonths float64) float64 {
	if fromMonths <= 0 || toMonths <= 0 || fromMonths == toMonths || r <= 0 || r >= 1 {
		return r
	}
	return -math.Expm1(math.Log1p(-r) * (fromMonths / toMonths))
}

// rescaleCutCell restores an in-progress time-series bucket's PerMonth cell
// read from a freshness-cut bucket window (cutMonths) back to the bucket's
// full length (origMonths) in heldBuckets so an early mid-month bucket does
// not spike; KPI headline figures in lastKnown keep their true monthly rate
// symmetrically across primary and compare windows.
func rescaleCutCell(m *Measure, cell any, cutMonths, origMonths float64) any {
	if !m.PerMonth || m.Prior || m.Trailing || cutMonths <= 0 || origMonths <= 0 || cutMonths == origMonths {
		return cell
	}
	var f float64
	switch v := cell.(type) {
	case float64:
		f = v
	case json.Number:
		var err error
		f, err = v.Float64()
		if err != nil {
			return cell
		}
	default:
		return cell
	}
	if m.Complement {
		return 1 - rescalePerMonth(1-f, cutMonths, origMonths)
	}
	return rescalePerMonth(f, cutMonths, origMonths)
}

// monthsIn is how many calendar months of zone [start, end) spans: each
// month counts the share of its days covered, a day whatever its hours.
func monthsIn(start, end time.Time, zone *time.Location) float64 {
	var n float64
	y, m, _ := start.In(zone).Date()
	for cur := calendarutil.DayStart(y, m, 1, zone); cur.Before(end); {
		ny, nm, _ := time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC).Date()
		next := calendarutil.DayStart(ny, nm, 1, zone)
		days := float64(time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day())
		lo, hi := 0.0, days
		if start.After(cur) {
			lo = dayOfMonth(start, zone)
		}
		if end.Before(next) {
			hi = dayOfMonth(end, zone)
		}
		if hi > lo {
			n += (hi - lo) / days
		}
		cur, y, m = next, ny, nm
	}
	return n
}

// dayOfMonth is t's place in its month in zone, in days: its date's day
// less one, plus the share of that day gone.
func dayOfMonth(t time.Time, zone *time.Location) float64 {
	y, m, d := t.In(zone).Date()
	start := calendarutil.DayStart(y, m, d, zone)
	ny, nm, nd := time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC).Date()
	return float64(d-1) + float64(t.Sub(start))/float64(calendarutil.DayStart(ny, nm, nd, zone).Sub(start))
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// moneyCellFromRat rounds an exact quotient half away from zero to whole
// native units and refuses one outside int64.
func moneyCellFromRat(q *big.Rat, scale int) (MoneyCell, error) {
	num := new(big.Int).Set(q.Num())
	den := q.Denom()
	// Round half away from zero: (2|num| + den) / (2 den), sign restored.
	twice := new(big.Int).Abs(num)
	twice.Mul(twice, big.NewInt(2)).Add(twice, den)
	rounded := twice.Quo(twice, new(big.Int).Mul(den, big.NewInt(2)))
	if num.Sign() < 0 {
		rounded.Neg(rounded)
	}
	if !rounded.IsInt64() {
		return MoneyCell{}, fmt.Errorf("money ratio %s does not fit int64", rounded)
	}
	return MoneyCell{Amount: rounded.Int64(), Scale: scale}, nil
}

// orderRows sorts by the user's order terms, then time asc + dims asc for
// stability and determinism.
func orderRows(plan *Plan, rows [][]any) {
	timeIdx := -1
	base := 0
	if plan.HasTime {
		timeIdx = 0
		base = 1
	}
	dimIdx := map[string]int{}
	for i, d := range plan.Dims {
		dimIdx[d] = base + i
	}
	measureIdx := map[string]int{}
	for i, m := range plan.Measures {
		measureIdx[m.Name] = base + len(plan.Dims) + i
	}

	cmpAt := func(a, b []any, idx int, desc bool) int {
		// nil (null ratio) sorts last regardless of direction.
		if a[idx] == nil || b[idx] == nil {
			return compareVals(a[idx], b[idx])
		}
		c := compareVals(a[idx], b[idx])
		if desc {
			return -c
		}
		return c
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		for _, o := range plan.Order {
			var idx int
			if o.Measure != "" {
				idx = measureIdx[o.Measure]
			} else if o.Dimension == "time" {
				idx = timeIdx
			} else {
				idx = dimIdx[o.Dimension]
			}
			if idx < 0 {
				continue
			}
			if c := cmpAt(a, b, idx, o.Dir == "desc"); c != 0 {
				return c < 0
			}
		}
		if timeIdx >= 0 {
			if c := compareVals(a[timeIdx], b[timeIdx]); c != 0 {
				return c < 0
			}
		}
		for _, d := range plan.Dims {
			if c := compareVals(a[dimIdx[d]], b[dimIdx[d]]); c != 0 {
				return c < 0
			}
		}
		return false
	})
}

// compareVals orders strings lexically and numbers numerically (integer
// cells exactly); nil sorts last.
func compareVals(a, b any) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return 1
	}
	if b == nil {
		return -1
	}
	switch av := a.(type) {
	case string:
		bv, _ := b.(string)
		return strings.Compare(av, bv)
	case MoneyCell:
		if bv, ok := b.(MoneyCell); ok {
			return cmp.Compare(av.Amount, bv.Amount)
		}
	case int64:
		if bv, ok := b.(int64); ok {
			return cmp.Compare(av, bv)
		}
	}
	return cmp.Compare(toFloat(a), toFloat(b))
}
