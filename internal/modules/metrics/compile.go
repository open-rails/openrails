package metrics

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// stmt is one compiled family statement.
type stmt struct {
	family   Family
	sql      string
	args     []any
	leaves   []*Measure // measure columns, in select order
	hasTime  bool
	snapshot bool // snapshot/depletion: bucket column is the edge; balance: cumulative
	// atEnd: a snapshot series read at each bucket's end (snapshotEdges),
	// its rows labelled back to the bucket's start.
	atEnd bool
	// unknownNull: a NULL leaf is unknown, not zero.
	unknownNull bool
	// loader: a revenue statement whose rows runRevenue folds in Go.
	loader bool
	// usesLog: reads the MRR log's derived relations (wrapped by onLog or
	// WithTemp before execution).
	usesLog bool
	// usesTemp: wrapped with WithTemp against transaction-local pg_temp
	// tables (executes with QueryExecModeDescribeExec to avoid statement
	// caching against ephemeral pg_temp OIDs).
	usesTemp bool
}

// Statement is one SQL statement Execute runs for a plan, in the billing
// schema, with its arguments.
type Statement struct {
	Family Family
	SQL    string
	Args   []any
}

// Statements are the plan's statements for merchantID, the depletion
// family's prior read aside: what a plan reads, for EXPLAIN.
func Statements(plan *Plan, merchantID uuid.UUID) ([]Statement, error) {
	stmts, err := compile(plan, merchantID, nil, delinquentSet{})
	if err != nil {
		return nil, err
	}
	out := make([]Statement, len(stmts))
	for i, st := range stmts {
		out[i] = Statement{Family: st.family, SQL: st.sql, Args: st.args}
	}
	return out, nil
}

// compile builds one parameterized statement per source family involved,
// wrapping MRR-log statements with their self-contained CTE chain.
func compile(plan *Plan, merchantID uuid.UUID, burns []burn, del delinquentSet) ([]stmt, error) {
	stmts, err := compileRaw(plan, merchantID, burns, del)
	if err != nil {
		return nil, err
	}
	for i := range stmts {
		if stmts[i].usesLog {
			stmts[i] = onLog(stmts[i], merchantID, plan.AsOf)
		}
	}
	return stmts, nil
}

// compileRaw builds one parameterized statement per source family involved,
// leaving MRR-log statements unwrapped (usesLog=true) so the caller can wrap
// them with either mrrhistory.With (single-statement CTEs) or
// mrrhistory.WithTemp (shared transaction-local temp tables).
// Every SQL fragment comes from the registry; client values ride in args.
// Usage families are the event store's (usage.go) and compile to none;
// burns are the usage the depletion measure reads, del the customers
// delinquent at the plan's instant that at-risk MRR and members read.
func compileRaw(plan *Plan, merchantID uuid.UUID, burns []burn, del delinquentSet) ([]stmt, error) {
	// Group leaf components by family, preserving first-seen order. Snapshot
	// leaves with different edge semantics (period-start components like churn's
	// denominator) get their own statement.
	type famKey struct {
		fam                Family
		periodStart, prior bool
	}
	famOrder := []famKey{}
	famLeaves := map[famKey][]*Measure{}
	seen := map[string]bool{}
	for _, m := range plan.Measures {
		for _, leaf := range m.components() {
			if seen[leaf.Name] {
				continue
			}
			seen[leaf.Name] = true
			k := famKey{fam: leaf.Family, periodStart: leaf.SnapshotAtPeriodStart, prior: leaf.Prior}
			if _, ok := famLeaves[k]; !ok {
				famOrder = append(famOrder, k)
			}
			famLeaves[k] = append(famLeaves[k], leaf)
		}
	}

	var stmts []stmt
	for _, k := range famOrder {
		fam := k.fam
		leaves := famLeaves[k]
		if storeFamily(fam) || fam == FamForecast || fam == FamRevenue || fam == FamRunoff || fam == FamBalances {
			continue
		}
		spec := families[fam]
		var st stmt
		var err error
		switch spec.Kind {
		case "flow":
			if k.prior {
				st, err = compilePriorFlow(plan, merchantID, fam, spec, leaves)
			} else if fam == FamMRRFlows && byProducts(plan) {
				st, err = compileLineFlow(plan, merchantID, fam, spec, leaves)
			} else {
				st, err = compileFlow(plan, merchantID, fam, spec, leaves)
			}
		case "snapshot":
			st, err = compileSnapshot(plan, merchantID, fam, spec, leaves)
		case "risk":
			st, err = compileRisk(plan, merchantID, leaves, del)
		case "risk_moves":
			// A case's episode of reason any counts its subscription once; by
			// reason, each status reason's episodes (they exclude each other).
			spec.BaseWhere = "x.reason = 'any'"
			if slices.Contains(plan.Dims, "risk_reason") || plan.Filters["risk_reason"] != nil {
				spec.BaseWhere = "x.reason <> 'any'"
			}
			st, err = compileFlow(plan, merchantID, fam, spec, leaves)
		case "mrr":
			mrr, merr := compileMRR(plan, merchantID, leaves)
			if merr != nil {
				return nil, merr
			}
			for i := range mrr {
				mrr[i].atEnd = plan.HasTime && !k.periodStart
				mrr[i].usesLog = true
			}
			stmts = append(stmts, mrr...)
			continue
		case "mrr_base":
			st, err = compileMRRBase(plan, merchantID, leaves)
		case "expansion":
			st, err = compileExpansion(plan, merchantID, leaves)
		case "plan_moves":
			st, err = compilePlanMoves(plan, merchantID, leaves)
		case "entries":
			st, err = compileEntries(plan, merchantID, leaves)
		case "first_upgrade":
			st, err = compileFirstUpgrade(plan, merchantID, leaves)
		case "scheduled":
			st, err = compileScheduled(plan, merchantID, leaves)
		case "cohort":
			st, err = compileCohort(plan, merchantID, leaves)
		case "trailing":
			st, err = compileTrailing(plan, merchantID, leaves, k.prior)
		case "committed":
			st, err = compileCommitted(plan, merchantID, leaves)
		case "unconfirmed":
			st, err = compileUnconfirmed(plan, merchantID, leaves)
		case "first_payments":
			st, err = compileFirstPayments(plan, merchantID, leaves)
		case "buyers":
			st, err = compileBuyers(plan, merchantID, leaves)
		case "card_testing":
			st, err = compileCardTesting(plan, merchantID, leaves)
		case "members":
			st, err = compileMembers(plan, merchantID, leaves, del)
		case "member_moves":
			st, err = compileMemberMoves(plan, merchantID, leaves, del)
		case "depletion":
			st, err = compileDepletion(plan, merchantID, leaves, burns)
		default:
			err = fmt.Errorf("metrics: family %s has no skeleton", fam)
		}
		if err != nil {
			return nil, err
		}
		st.atEnd = plan.HasTime && !k.periodStart && edgeKinds[spec.Kind]
		if logFamilies[fam] {
			st.usesLog = true
		}
		stmts = append(stmts, st)
	}
	return append(stmts, newRevenueRead(plan, merchantID).statements()...), nil
}

// logFamilies read what the MRR log derives (mrrhistory.Derived).
var logFamilies = map[Family]bool{
	FamMRR: true, FamMRRFlows: true, FamMRRBase: true, FamExpansion: true, FamPlanMoves: true, FamEntries: true, FamFirstUpgrade: true,
	FamMRRTrailing: true, FamScheduled: true, FamCommitted: true, FamUnconfirmed: true, FamCohort: true, FamCancellations: true,
	FamRisk: true, FamRiskFlows: true, FamRiskMoves: true, FamRenewalsDue: true, FamForecast: true,
}

// onLog is st after the CTEs reading the merchant's MRR log by asOf: one
// index-only scan of it, whatever the statement derives from it.
func onLog(st stmt, merchantID uuid.UUID, asOf time.Time) stmt {
	n := len(st.args)
	st.args = append(st.args, merchantID, asOf)
	st.sql = mrrhistory.With(st.sql, fmt.Sprintf("$%d::uuid", n+1), fmt.Sprintf("$%d::timestamptz", n+2))
	return st
}

// needsMRRLog reports whether plan executes any statement over the MRR log.
func needsMRRLog(plan *Plan) bool {
	for _, m := range plan.Measures {
		for _, leaf := range m.components() {
			if logFamilies[leaf.Family] {
				return true
			}
		}
		if plan.Compare != "" && !plan.HasTime && m.Change != "" {
			if c := measureByName[m.Change]; c != nil {
				for _, leaf := range c.components() {
					if logFamilies[leaf.Family] {
						return true
					}
				}
			}
		}
	}
	return false
}

// usesEventStore reports whether plan reads from the external event store
// (ClickHouse) in addition to or instead of PostgreSQL.
func usesEventStore(plan *Plan) bool {
	for _, m := range plan.Measures {
		for _, leaf := range m.components() {
			if storeFamily(leaf.Family) || leaf.Family == FamDepletion {
				return true
			}
		}
	}
	return false
}

// needsDelinquent reports whether plan reads the delinquency set.
func needsDelinquent(plan *Plan) bool {
	for _, m := range plan.Measures {
		for _, leaf := range m.components() {
			switch families[leaf.Family].Kind {
			case "risk", "members", "member_moves":
				return true
			}
		}
	}
	return false
}

// mrrLogExecutions estimates how many MRR-log SQL statement executions
// s.execute(ctx, plan) will perform (counting multi-family composites,
// forecast rates + forecast, comparison windows, and levelChanges).
func mrrLogExecutions(plan *Plan) int {
	type famKey struct {
		fam                Family
		periodStart, prior bool
	}
	seen := map[famKey]bool{}
	perCut := 0
	for _, m := range plan.Measures {
		for _, leaf := range m.components() {
			if !logFamilies[leaf.Family] {
				continue
			}
			k := famKey{fam: leaf.Family, periodStart: leaf.SnapshotAtPeriodStart, prior: leaf.Prior}
			if seen[k] {
				continue
			}
			seen[k] = true
			if leaf.Family == FamForecast {
				perCut += 2 // forecastRates (FamMRRTrailing prior) + FamForecast
			} else {
				perCut++
			}
		}
	}
	total := perCut
	if plan.Compare != "" {
		total *= 2
		if !plan.HasTime {
			for _, m := range plan.Measures {
				if m.Change == "" {
					continue
				}
				c := measureByName[m.Change]
				if c == nil {
					continue
				}
				for _, leaf := range c.components() {
					if logFamilies[leaf.Family] {
						total++
						break
					}
				}
			}
		}
	}
	return total
}

// edgeKinds are the family kinds read at snapshotEdges, their rows dated by
// the edge.
var edgeKinds = map[string]bool{"snapshot": true, "depletion": true, "mrr": true, "committed": true, "unconfirmed": true, "risk": true, "members": true}

// merchantCols: explicit merchant predicate per family (the merchant scope,
// and it anchors the (merchant_id, time) indexes).
var merchantCols = map[Family]string{
	FamPayments:       "p.merchant_id",
	FamGrants:         "g.merchant_id",
	FamSubsSnapshot:   "s.merchant_id",
	FamEntitlSnapshot: "e.merchant_id",
	FamCreditsSold:    "cl.merchant_id",
	FamWebhookHealth:  "wh.merchant_id",
	FamSignals:        "sg.merchant_id",
	FamAttempts:       "a.merchant_id",
	FamPurchases:      "ck.merchant_id",
	FamFirstPayments:  "a.merchant_id",
	FamBuyers:         "a.merchant_id",
	FamCardTesting:    "a.merchant_id",
	FamRebillCycles:   "cy.merchant_id",
	FamIncidents:      "f.merchant_id",
	FamCheckouts:      "o.merchant_id",
	FamSales:          "o.merchant_id",
	FamDisputes:       "d.merchant_id",
	FamFraudWarnings:  "fw.merchant_id",
	FamNetwork:        "na.merchant_id",
	FamNetworkPrior:   "nap.merchant_id",
	FamRisk:           "e.merchant_id",
	FamRiskFlows:      "c.merchant_id",
	FamRiskMoves:      "x.merchant_id",
	FamMRR:            "m.merchant_id",
	FamMRRTrailing:    "m.merchant_id",
	FamMRRFlows:       "m.merchant_id",
	FamMRRBase:        "m.merchant_id",
	FamExpansion:      "m.merchant_id",
	FamPlanMoves:      "l.merchant_id",
	FamEntries:        "m.merchant_id",
	FamFirstUpgrade:   "l.merchant_id",
	FamScheduled:      "m.merchant_id",
	FamCommitted:      "l.merchant_id",
	FamUnconfirmed:    "t.merchant_id",
	FamMembers:        "pa.merchant_id",
	FamMemberMoves:    "mm.merchant_id",
	FamCohort:         "m.merchant_id",
	FamCancellations:  "sc.merchant_id",
	FamRenewalsDue:    "s.merchant_id",
	FamForecast:       "s.merchant_id",
}

func compileFlow(plan *Plan, merchantID uuid.UUID, fam Family, spec familySpec, leaves []*Measure) (stmt, error) {
	var args []any
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }

	sel := []string{}
	group := []string{}
	if plan.HasTime {
		sel = append(sel, bucketExpr(spec, arg(plan.Grain), arg(plan.zone().String()))+" AS bucket")
		group = append(group, "1")
	}
	joins := map[string]bool{}
	for _, d := range plan.Dims {
		expr, ok := spec.DimExprs[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: family %s lacks dimension %s (registry bug)", fam, d)
		}
		if j, ok := spec.DimJoins[d]; ok {
			joins[j] = true
		}
		sel = append(sel, expr+" AS dim_"+d)
		group = append(group, fmt.Sprintf("%d", len(sel)))
	}
	for _, m := range leaves {
		sel = append(sel, m.Expr+" AS m_"+m.Name)
	}

	where := []string{merchantCols[fam] + " = " + arg(merchantID)}
	if spec.BaseWhere != "" {
		where = append(where, spec.BaseWhere)
	}
	from, to := plan.From, plan.To
	if spec.Calendar {
		from, to = calendarBound(from, plan.zone(), false), calendarBound(to, plan.zone(), true)
	}

	where = append(where,
		fmt.Sprintf("%s >= %s", spec.TimeExpr, arg(from)),
		fmt.Sprintf("%s < %s", spec.TimeExpr, arg(to)))
	if spec.AsOf {
		where = append(where, fmt.Sprintf("%s <= %s", spec.TimeExpr, arg(plan.AsOf)))
	}
	if spec.Ahead {
		where = append(where, fmt.Sprintf("%s > %s", spec.TimeExpr, arg(plan.AsOf)))
	}
	for _, d := range sortedFilterDims(plan.Filters) {
		expr, ok := spec.DimExprs[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: family %s lacks filter dimension %s (registry bug)", fam, d)
		}
		if j, ok := spec.DimJoins[d]; ok {
			joins[j] = true
		}
		where = append(where, fmt.Sprintf("%s = ANY(%s)", expr, arg(plan.Filters[d])))
	}

	sql := "SELECT " + strings.Join(sel, ",\n       ") +
		"\nFROM " + spec.From + joinClauses(spec, joins) +
		"\nWHERE " + strings.Join(where, "\n  AND ")
	if len(group) > 0 {
		sql += "\nGROUP BY " + strings.Join(group, ", ")
	}
	// @to is the range end, for states settled as of the query; @as_of the
	// query's instant; @from the range start.
	if strings.Contains(sql, "@to") {
		sql = strings.ReplaceAll(sql, "@to", arg(plan.To)+"::timestamptz")
	}
	if strings.Contains(sql, "@as_of") {
		sql = strings.ReplaceAll(sql, "@as_of", arg(plan.AsOf)+"::timestamptz")
	}
	if strings.Contains(sql, "@from") {
		sql = strings.ReplaceAll(sql, "@from", arg(plan.From)+"::timestamptz")
	}
	// @period_start is the start of the row's bucket, or of the range.
	if strings.Contains(sql, "@period_start") {
		var start string
		if plan.HasTime {
			start = bucketExpr(spec, arg(plan.Grain), arg(plan.zone().String()))
		} else {
			start = arg(plan.From) + "::timestamptz"
		}
		sql = strings.ReplaceAll(sql, "@period_start", start)
	}
	return stmt{family: fam, sql: sql, args: args, leaves: leaves, hasTime: plan.HasTime}, nil
}

// compilePriorFlow is a flow over the three months before the range, the
// same figures in every bucket.
func compilePriorFlow(plan *Plan, merchantID uuid.UUID, fam Family, spec familySpec, leaves []*Measure) (stmt, error) {
	prior := *plan
	prior.From, prior.To = priorWindow(plan)
	prior.HasTime, prior.Buckets, prior.Compare = false, nil, ""
	st, err := compileFlow(&prior, merchantID, fam, spec, leaves)
	if err != nil || !plan.HasTime {
		return st, err
	}
	st.args = append(st.args, plan.Buckets)
	st.sql = fmt.Sprintf("SELECT e.edge AS bucket, f.*\nFROM unnest($%d::timestamptz[]) AS e(edge)\nCROSS JOIN (%s) f", len(st.args), st.sql)
	st.hasTime = true
	return st, nil
}

func compileSnapshot(plan *Plan, merchantID uuid.UUID, fam Family, spec familySpec, leaves []*Measure) (stmt, error) {
	var args []any
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }

	edges := snapshotEdges(plan, leaves)

	// Each edge is read no later than the query's instant (an age, what is
	// overdue); the row keeps the edge it names.
	sel := []string{"edge.at AS bucket"}
	group := []string{"1", "edge.bucket"}
	joins := map[string]bool{}
	on := []string{merchantCols[fam] + " = " + arg(merchantID)}
	if spec.BaseWhere != "" {
		on = append(on, spec.BaseWhere)
	}
	for _, d := range plan.Dims {
		expr, ok := spec.DimExprs[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: family %s lacks dimension %s (registry bug)", fam, d)
		}
		if j, ok := spec.DimJoins[d]; ok {
			joins[j] = true
		}
		sel = append(sel, expr+" AS dim_"+d)
		group = append(group, fmt.Sprintf("%d", len(sel)))
	}
	for _, m := range leaves {
		sel = append(sel, m.Expr+" AS m_"+m.Name)
	}
	for _, d := range sortedFilterDims(plan.Filters) {
		expr, ok := spec.DimExprs[d]
		if !ok {
			return stmt{}, fmt.Errorf("metrics: family %s lacks filter dimension %s (registry bug)", fam, d)
		}
		if j, ok := spec.DimJoins[d]; ok {
			joins[j] = true
		}
		on = append(on, fmt.Sprintf("%s = ANY(%s)", expr, arg(plan.Filters[d])))
	}

	// A parenthesized join tree is only valid SQL when it actually contains a
	// JOIN; a bare table ref joins unwrapped.
	joined := spec.From + joinClauses(spec, joins)
	if strings.Contains(joined, "JOIN") {
		joined = "(" + joined + ")"
	}
	sql := "SELECT " + strings.Join(sel, ",\n       ") +
		"\nFROM (SELECT u.at, least(u.at, " + arg(plan.AsOf) + "::timestamptz) AS bucket FROM unnest(" + arg(edges) + "::timestamptz[]) AS u(at)) AS edge" +
		"\nLEFT JOIN " + joined + " ON " + strings.Join(on, "\n  AND ") +
		"\nGROUP BY " + strings.Join(group, ", ")
	return stmt{family: fam, sql: sql, args: args, leaves: leaves, hasTime: true, snapshot: true}, nil
}

// bucketExpr is the start of a row's bucket at grain, on the calendar of
// zone, as an instant: what calendarutil.Buckets gives. A calendar family's day is
// its date wherever the zone is.
func bucketExpr(spec familySpec, grain, zone string) string {
	if spec.Calendar {
		return fmt.Sprintf("(date_trunc(%s, (%s) AT TIME ZONE 'UTC') AT TIME ZONE %s)", grain, spec.TimeExpr, zone)
	}
	return fmt.Sprintf("date_trunc(%s, %s, %s)", grain, spec.TimeExpr, zone)
}

// calendarBound is the UTC midnight of t's date in zone, the date after when
// up and t is not that day's start: a calendar family's rows are keyed so.
func calendarBound(t time.Time, zone *time.Location, up bool) time.Time {
	y, m, d := t.In(zone).Date()
	if up && !t.Equal(calendarutil.DayStart(y, m, d, zone)) {
		d++
	}
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// byPSP reports a query that groups or filters by PSP.
func byPSP(plan *Plan) bool { return byDim(plan, "psp") }

func byDim(plan *Plan, dim string) bool {
	return slices.Contains(plan.Dims, dim) || plan.Filters[dim] != nil
}

func byCurrency(plan *Plan) bool {
	return slices.Contains(plan.Dims, "currency") || plan.Filters["currency"] != nil
}

// trailingWindow is the three months ending at the end of the bucket
// labelled b (the range's end for the range's own label), on the zone's
// calendar.
func trailingWindow(plan *Plan, b time.Time) (time.Time, time.Time) {
	end := plan.To
	if plan.HasTime {
		if i := slices.IndexFunc(plan.Buckets, func(x time.Time) bool { return x.Equal(b) }); i >= 0 && i+1 < len(plan.Buckets) {
			end = plan.Buckets[i+1]
		}
	}
	return threeMonthsBefore(end, plan.zone()), end
}

// priorWindow is the three months before the range: what a forecast over it
// assumes.
func priorWindow(plan *Plan) (time.Time, time.Time) {
	return threeMonthsBefore(plan.From, plan.zone()), plan.From
}

// threeMonthsBefore is end's date three months earlier on zone's calendar,
// at the same offset into its day.
func threeMonthsBefore(end time.Time, zone *time.Location) time.Time {
	y, m, d := end.In(zone).Date()
	day := calendarutil.DayStart(y, m, d, zone)
	sy, sm, sd := time.Date(y, m-3, d, 0, 0, 0, 0, time.UTC).Date()
	return calendarutil.DayStart(sy, sm, sd, zone).Add(end.Sub(day))
}

// compileDepletion: customers whose prepaid balance at the edge covers <= N days
// of their trailing-7d burn, in any currency. Bounded: edges x customers. The
// burns are read from the event store before.
func compileDepletion(plan *Plan, merchantID uuid.UUID, leaves []*Measure, burns []burn) (stmt, error) {
	edges := snapshotEdges(plan, leaves)
	burnEdges, burnCustomers, burnCurrencies, burnAmounts := make([]time.Time, 0, len(burns)), make([]uuid.UUID, 0, len(burns)), make([]string, 0, len(burns)), make([]int64, 0, len(burns))
	for _, b := range burns {
		burnEdges, burnCustomers, burnCurrencies, burnAmounts = append(burnEdges, b.edge), append(burnCustomers, b.customer), append(burnCurrencies, b.currency), append(burnAmounts, b.amount)
	}
	sql := fmt.Sprintf(`SELECT edge.bucket AS bucket, COUNT(DISTINCT x.customer_id) AS m_customers_at_depletion_risk
FROM unnest($2::timestamptz[]) AS edge(bucket)
LEFT JOIN LATERAL (
  SELECT bal.customer_id
  FROM (
    SELECT b.customer_id, b.currency,
           b.balance - COALESCE((SELECT SUM(x.amount) FROM billing.wallet_transactions x
               WHERE x.merchant_id = b.merchant_id AND x.customer_id = b.customer_id AND x.currency = b.currency
                 AND x.created_at >= edge.bucket), 0) AS balance
    FROM billing.wallets b
    WHERE b.merchant_id = $1 AND b.opened_at IS NOT NULL
  ) bal
  JOIN unnest($3::timestamptz[], $4::uuid[], $5::text[], $6::bigint[]) AS burn(edge, customer_id, currency, burn)
    ON burn.edge = edge.bucket AND burn.customer_id = bal.customer_id AND burn.currency = bal.currency
  WHERE burn.burn > 0 AND bal.balance <= (burn.burn / 7.0) * %d
) x ON TRUE
GROUP BY edge.bucket`, depletionRiskDays)
	return stmt{
		family: FamDepletion, sql: sql, args: []any{merchantID, edges, burnEdges, burnCustomers, burnCurrencies, burnAmounts},
		leaves: leaves, hasTime: true, snapshot: true,
	}, nil
}

// snapshotEdges are the instants a snapshot is read at, each no later than
// the query's instant. A level's series point is its bucket's end (the
// range's end for the last), so the last point is the figure; a
// period-start component (churn's base) reads each bucket's start. Without
// a time grouping, the range's end (its start for a period-start component).
func snapshotEdges(plan *Plan, leaves []*Measure) []time.Time {
	atStart := slices.ContainsFunc(leaves, func(m *Measure) bool { return m.SnapshotAtPeriodStart })
	switch {
	case plan.HasTime && atStart:
		return plan.Buckets
	case plan.HasTime:
		return bucketEnds(plan)
	case atStart:
		return []time.Time{plan.From}
	}
	return []time.Time{plan.To}
}

// bucketEnds is where each bucket ends: the next one's start, the range's
// end for the last.
func bucketEnds(plan *Plan) []time.Time {
	if len(plan.Buckets) == 0 {
		return nil
	}
	return append(slices.Clone(plan.Buckets[1:]), plan.To)
}

func joinClauses(spec familySpec, joins map[string]bool) string {
	if len(joins) == 0 {
		return ""
	}
	// Deterministic order: registry-declared join snippets sorted.
	var out []string
	for j := range joins {
		out = append(out, j)
	}
	sortStrings(out)
	return "\n" + strings.Join(out, "\n")
}

func sortedFilterDims(filters map[string][]string) []string {
	out := make([]string, 0, len(filters))
	for d := range filters {
		out = append(out, d)
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
