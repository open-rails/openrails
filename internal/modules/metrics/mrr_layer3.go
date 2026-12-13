package metrics

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

func isWholeUTCHour(t time.Time) bool {
	u := t.UTC()
	return u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0
}

func isUTCMonthStart(t time.Time) bool {
	u := t.UTC()
	return u.Day() == 1 && u.Hour() == 0 && u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0
}

// safeFilteredProducts parses plan.Filters["product_id"] strictly for Layer-3
// lookup. Empty slices, unparseable values, or uuid.Nil (which collides with
// the all-products sentinel in Layer-3 tables) return ok=false so the caller
// falls back cleanly to Layer-2.
func safeFilteredProducts(plan *Plan) (ids []uuid.UUID, hasFilter bool, ok bool) {
	f := plan.Filters["product_id"]
	if f == nil {
		return nil, false, true
	}
	if len(f) == 0 {
		return nil, true, false
	}
	ids = make([]uuid.UUID, 0, len(f))
	for _, v := range f {
		id, err := billing.ParseProductID(v)
		if err != nil || id.UUID() == uuid.Nil {
			return nil, true, false
		}
		ids = append(ids, id.UUID())
	}
	return ids, true, true
}

// safeFilteredPSPs parses plan.Filters["psp"] strictly for Layer-3 lookup.
// Empty slices, unparseable values, or uuid.Nil (which collides with the
// all-PSPs sentinel in Layer-3 tables) return ok=false so the caller falls
// back cleanly to Layer-2.
func safeFilteredPSPs(plan *Plan) (ids []uuid.UUID, hasFilter bool, ok bool) {
	f := plan.Filters["psp"]
	if f == nil {
		return nil, false, true
	}
	if len(f) == 0 {
		return nil, true, false
	}
	ids = make([]uuid.UUID, 0, len(f))
	for _, v := range f {
		id, err := billing.ParsePSPID(v)
		if err != nil || id.UUID() == uuid.Nil {
			return nil, true, false
		}
		ids = append(ids, id.UUID())
	}
	return ids, true, true
}

const hourlyHasMovement = `(h.mrr_delta <> 0 OR h.logo_delta <> 0 OR h.customer_logo_delta <> 0 OR h.new_mrr <> 0 OR h.expansion_mrr <> 0 OR h.contraction_mrr <> 0 OR h.churn_mrr <> 0 OR h.reactivation_mrr <> 0 OR h.correction_mrr <> 0)`

// compileMRRRollup compiles FamMRR snapshot queries against Layer-3
// billing.mrr_checkpoint_daily + billing.mrr_rollup_hourly (plus a bounded
// <1h residual scan of billing.mrr_movements when an edge or plan.AsOf is
// sub-hour). Returns ok=false for scopes that require Layer-2 (product_group,
// multi-product deduplicated subscriber filter, churn_type filter without
// churn_type dim, unmatched/sentinel filters, or sub-hour product/PSP edges).
func compileMRRRollup(plan *Plan, merchantID uuid.UUID, leaves []*Measure) ([]stmt, bool, error) {
	if byDim(plan, "product_group") {
		return nil, false, nil
	}
	if plan.Filters["churn_type"] != nil && !slices.Contains(plan.Dims, "churn_type") {
		return nil, false, nil
	}
	filteredProds, hasProdFilter, prodOK := safeFilteredProducts(plan)
	if !prodOK {
		return nil, false, nil
	}
	groupedByProd := slices.Contains(plan.Dims, "product_id")
	if hasProdFilter && len(filteredProds) > 1 && !groupedByProd {
		return nil, false, nil
	}
	pspIDs, hasPSPFilter, pspOK := safeFilteredPSPs(plan)
	if !pspOK {
		return nil, false, nil
	}
	// Per-PSP subscriber counts use customer-level PSP movements on Layer-2 so
	// multi-subscription customers on one PSP count once, matching compileMRRBase.
	if byPSP(plan) {
		for _, l := range leaves {
			if l.Name == "subscribers" || l.Name == "subscribers_at_period_start" {
				return nil, false, nil
			}
		}
	}

	edges := snapshotEdges(plan, leaves)
	if len(edges) == 0 {
		return nil, false, nil
	}

	// For each edge, floor min(edge, asOf) to a UTC hour. Deduplicate the
	// resulting hour boundaries into strictly ascending uniqH for width_bucket.
	edgeH := make([]time.Time, len(edges))
	uniqH := make([]time.Time, 0, len(edges))
	edgeHK := make([]int32, len(edges))
	anyNeedsRes := false
	for i, e := range edges {
		eff := e
		if plan.AsOf.Before(eff) {
			eff = plan.AsOf
		}
		h := eff.UTC().Truncate(time.Hour)
		edgeH[i] = h
		if e.After(h) && !plan.AsOf.Before(h) {
			anyNeedsRes = true
		}
		if len(uniqH) == 0 {
			uniqH = append(uniqH, h)
		} else {
			last := uniqH[len(uniqH)-1]
			if h.Before(last) {
				return nil, false, nil
			}
			if h.After(last) {
				uniqH = append(uniqH, h)
			}
		}
		hk, err := safecast.Convert[int32](len(uniqH))
		if err != nil {
			return nil, false, nil
		}
		edgeHK[i] = hk
	}

	// Product and PSP slices with a sub-hour residual edge fall back to Layer-2.
	if anyNeedsRes && (byProducts(plan) || byPSP(plan)) {
		return nil, false, nil
	}

	b := &binder{}
	m := b.arg(merchantID)
	nilUUID := b.arg(uuid.Nil)

	scopeClause := func(alias string) []string {
		w := []string{alias + ".merchant_id = " + m}
		if !byProducts(plan) {
			w = append(w, alias+".product_id = "+nilUUID+"::uuid")
		} else if hasProdFilter {
			w = append(w, alias+".product_id = ANY("+b.arg(filteredProds)+"::uuid[])")
		} else {
			w = append(w, alias+".product_id <> "+nilUUID+"::uuid")
		}
		if !byPSP(plan) {
			w = append(w, alias+".psp_id = "+nilUUID+"::uuid")
		} else if hasPSPFilter {
			w = append(w, alias+".psp_id = ANY("+b.arg(pspIDs)+"::uuid[])")
		} else {
			w = append(w, alias+".psp_id <> "+nilUUID+"::uuid")
		}
		if f := plan.Filters["currency"]; f != nil {
			w = append(w, alias+".currency = ANY("+b.arg(f)+")")
		}
		return w
	}

	firstDay := time.Date(uniqH[0].Year(), uniqH[0].Month(), uniqH[0].Day(), 0, 0, 0, 0, time.UTC)
	firstDayDate := b.arg(firstDay.Format("2006-01-02"))
	firstDayTS := b.arg(firstDay)
	lastH := b.arg(uniqH[len(uniqH)-1])
	uniqHArg := b.arg(uniqH)
	uniqHKVals := make([]int32, len(uniqH))
	for i := range uniqH {
		uniqHKVals[i] = int32(i + 1)
	}
	uniqHKArg := b.arg(uniqHKVals)
	edgesArg := b.arg(edges)
	edgeHKArg := b.arg(edgeHK)

	var (
		bDimSel, hDimSel, rDimSel []string
		dimCols                   []string
		outDimSel                 []string
		bMatch, hMatch, rMatch    []string
	)
	for _, d := range plan.Dims {
		if d == "churn_type" {
			outDimSel = append(outDimSel, "ct.churn_type AS dim_churn_type")
			continue
		}
		idx := len(dimCols)
		col := fmt.Sprintf("d%d", idx)
		dimCols = append(dimCols, col)
		var bExpr, hExpr, rExpr string
		switch d {
		case "currency":
			bExpr, hExpr, rExpr = "b.currency", "h.currency", "r.currency"
		case "product_id":
			bExpr, hExpr = "'prod_' || b.product_id::text", "'prod_' || h.product_id::text"
		case "psp":
			bExpr, hExpr = "'psp_' || b.psp_id::text", "'psp_' || h.psp_id::text"
		default:
			return nil, false, nil
		}
		bDimSel = append(bDimSel, bExpr+" AS "+col)
		hDimSel = append(hDimSel, hExpr+" AS "+col)
		if rExpr != "" {
			rDimSel = append(rDimSel, rExpr+" AS "+col)
		}
		outDimSel = append(outDimSel, "d."+col+" AS dim_"+d)
		bMatch = append(bMatch, "bd."+col+" = d."+col)
		hMatch = append(hMatch, "hc."+col+" = d."+col)
		rMatch = append(rMatch, "rs."+col+" = d."+col)
	}

	bDimPrefix, bGroup := "", ""
	hDimPrefix, hGroup := "", "1"
	dCTE := "SELECT 1 AS one"
	if len(dimCols) > 0 {
		bDimPrefix = strings.Join(bDimSel, ", ") + ", "
		bGroup = "\n  GROUP BY " + strings.Join(seqNums(1, len(dimCols)), ", ")
		hDimPrefix = strings.Join(hDimSel, ", ") + ", "
		hGroup = strings.Join(seqNums(1, len(dimCols)+1), ", ")
	}

	baseWhere := append(scopeClause("c"), "c.day_utc <= "+firstDayDate+"::date")
	hrWhere := append(scopeClause("h"), "h.bucket_at >= "+firstDayTS+"::timestamptz", "h.bucket_at < "+lastH+"::timestamptz", hourlyHasMovement)

	var resCTE, resJoin string
	if anyNeedsRes {
		edgeHArg := b.arg(edgeH)
		asOfArg := b.arg(plan.AsOf)
		rCur := ""
		if f := plan.Filters["currency"]; f != nil {
			rCur = " AND r.currency = ANY(" + b.arg(f) + ")"
		}
		rDimPrefix := ""
		rGroup := "e.k"
		if len(dimCols) > 0 {
			rDimPrefix = strings.Join(rDimSel, ", ") + ", "
			rGroup = "e.k, " + strings.Join(seqNums(2, len(dimCols)+1), ", ")
		}
		resCTE = `,
res AS (
  SELECT e.k, ` + rDimPrefix + `
         COALESCE(sum(r.delta), 0)::bigint AS mrr,
         COALESCE(sum(r.logo_delta), 0)::bigint AS logos,
         COALESCE(sum(r.customer_logo_delta), 0)::bigint AS customer_logos
  FROM unnest(` + edgesArg + `::timestamptz[], ` + edgeHArg + `::timestamptz[]) WITH ORDINALITY AS e(edge, h, k)
  JOIN billing.mrr_movements r
    ON r.merchant_id = ` + m + rCur + `
   AND r.occurred_at >= e.h AND r.occurred_at < e.edge AND r.occurred_at <= ` + asOfArg + `::timestamptz
  WHERE e.edge > e.h AND e.h <= ` + asOfArg + `::timestamptz
  GROUP BY ` + rGroup + `
)`
		rOn := append([]string{"rs.k = e.k"}, rMatch...)
		resJoin = "\nLEFT JOIN res rs ON " + strings.Join(rOn, " AND ")
	}

	if len(dimCols) > 0 {
		cols := strings.Join(dimCols, ", ")
		dUnion := "SELECT " + cols + " FROM base_d UNION SELECT " + cols + " FROM hr"
		if anyNeedsRes {
			dUnion += " UNION SELECT " + cols + " FROM res"
		}
		dCTE = dUnion
	}

	// Build hr_cum (cumulative hourly deltas per (hk, dims)).
	hcSelect := "u.hk"
	hcGroup := "u.hk"
	hcOn := []string{"hr.k < u.hk"}
	if len(dimCols) > 0 {
		for _, col := range dimCols {
			hcSelect += ", d." + col
			hcGroup += ", d." + col
			hcOn = append(hcOn, "hr."+col+" = d."+col)
		}
	}

	// Map each requested leaf to its column expression.
	useCustomerLogos := !byCurrency(plan) && !byPSP(plan)
	leafSel := make([]string, len(leaves))
	for i, l := range leaves {
		var col string
		switch l.Name {
		case "mrr", "mrr_at_period_start":
			col = "mrr"
		case "subscribers", "subscribers_at_period_start":
			if useCustomerLogos && l.ByCustomer != "" {
				col = "customer_logos"
			} else {
				col = "logos"
			}
		default:
			return nil, false, nil
		}
		expr := fmt.Sprintf("(COALESCE(bd.%s, 0) + COALESCE(hc.%s, 0)", col, col)
		if anyNeedsRes {
			expr += fmt.Sprintf(" + COALESCE(rs.%s, 0)", col)
		}
		expr += ")::bigint AS m_" + l.Name
		leafSel[i] = expr
	}

	ctJoin, ctWhere := churnTypes(plan, b)
	bOn := "true"
	if len(bMatch) > 0 {
		bOn = strings.Join(bMatch, " AND ")
	}
	hOn := append([]string{"hc.hk = e.hk"}, hMatch...)

	finalSel := append([]string{"e.edge AS bucket"}, append(outDimSel, leafSel...)...)
	sql := `WITH base AS (
  SELECT DISTINCT ON (c.currency, c.product_id, c.psp_id)
         c.currency, c.product_id, c.psp_id, c.mrr, c.logos, c.customer_logos
  FROM billing.mrr_checkpoint_daily c
  WHERE ` + strings.Join(baseWhere, " AND ") + `
  ORDER BY c.currency, c.product_id, c.psp_id, c.day_utc DESC
),
base_d AS (
  SELECT ` + bDimPrefix + `
         COALESCE(sum(b.mrr), 0)::bigint AS mrr,
         COALESCE(sum(b.logos), 0)::bigint AS logos,
         COALESCE(sum(b.customer_logos), 0)::bigint AS customer_logos
  FROM base b` + bGroup + `
),
hr AS (
  SELECT ` + hDimPrefix + `
         width_bucket(h.bucket_at, ` + uniqHArg + `::timestamptz[]) AS k,
         COALESCE(sum(h.mrr_delta), 0)::bigint AS mrr,
         COALESCE(sum(h.logo_delta), 0)::bigint AS logos,
         COALESCE(sum(h.customer_logo_delta), 0)::bigint AS customer_logos
  FROM billing.mrr_rollup_hourly h
  WHERE ` + strings.Join(hrWhere, " AND ") + `
  GROUP BY ` + hGroup + `
)` + resCTE + `,
d AS (
  ` + dCTE + `
),
hr_cum AS (
  SELECT ` + hcSelect + `,
         COALESCE(sum(hr.mrr), 0)::bigint AS mrr,
         COALESCE(sum(hr.logos), 0)::bigint AS logos,
         COALESCE(sum(hr.customer_logos), 0)::bigint AS customer_logos
  FROM unnest(` + uniqHKArg + `::int4[]) AS u(hk)
  CROSS JOIN d
  LEFT JOIN hr ON ` + strings.Join(hcOn, " AND ") + `
  GROUP BY ` + hcGroup + `
)
SELECT ` + strings.Join(finalSel, ",\n       ") + `
FROM unnest(` + edgesArg + `::timestamptz[], ` + edgeHKArg + `::int4[]) WITH ORDINALITY AS e(edge, hk, k)
CROSS JOIN d` + ctJoin + `
LEFT JOIN base_d bd ON ` + bOn + `
LEFT JOIN hr_cum hc ON ` + strings.Join(hOn, " AND ") + resJoin
	if len(ctWhere) > 0 {
		sql += "\nWHERE " + strings.Join(ctWhere, " AND ")
	}
	return []stmt{{family: FamMRR, sql: sql, args: b.args, leaves: leaves, hasTime: true, snapshot: true}}, true, nil
}

// compileMRRFlowsRollup compiles FamMRRFlows against Layer-3
// billing.mrr_rollup_hourly (+ bounded <1h residual from billing.mrr_movements)
// when bucket boundaries are whole UTC hours and dimensions/filters match.
func compileMRRFlowsRollup(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, bool, error) {
	if byDim(plan, "product_group") || byDim(plan, "churn_type") {
		return stmt{}, false, nil
	}
	filteredProds, hasProdFilter, prodOK := safeFilteredProducts(plan)
	if !prodOK {
		return stmt{}, false, nil
	}
	groupedByProd := slices.Contains(plan.Dims, "product_id")
	if hasProdFilter && len(filteredProds) > 1 && !groupedByProd {
		return stmt{}, false, nil
	}
	if !isWholeUTCHour(plan.From) || !isWholeUTCHour(plan.To) {
		return stmt{}, false, nil
	}
	if plan.HasTime {
		for _, bk := range plan.Buckets {
			if !isWholeUTCHour(bk) {
				return stmt{}, false, nil
			}
		}
	}

	effEnd := plan.To
	if plan.AsOf.Before(effEnd) {
		effEnd = plan.AsOf
	}
	hEnd := effEnd.UTC().Truncate(time.Hour)
	if hEnd.Before(plan.From) {
		hEnd = plan.From
	}
	needsRes := plan.To.After(hEnd) && !plan.AsOf.Before(hEnd)
	if needsRes && byProducts(plan) {
		return stmt{}, false, nil
	}

	b := &binder{}
	m := b.arg(merchantID)
	nilUUID := b.arg(uuid.Nil)
	fromArg := b.arg(plan.From)
	hEndArg := b.arg(hEnd)

	hrWhere := []string{
		"h.merchant_id = " + m,
		"h.psp_id = " + nilUUID + "::uuid",
		"h.bucket_at >= " + fromArg + "::timestamptz",
		"h.bucket_at < " + hEndArg + "::timestamptz",
		hourlyHasMovement,
	}
	if !byProducts(plan) {
		hrWhere = append(hrWhere, "h.product_id = "+nilUUID+"::uuid")
	} else if hasProdFilter {
		hrWhere = append(hrWhere, "h.product_id = ANY("+b.arg(filteredProds)+"::uuid[])")
	} else {
		hrWhere = append(hrWhere, "h.product_id <> "+nilUUID+"::uuid")
	}
	var curFilterArg string
	if f := plan.Filters["currency"]; f != nil {
		curFilterArg = b.arg(f)
		hrWhere = append(hrWhere, "h.currency = ANY("+curFilterArg+")")
	}

	byMovement := byDim(plan, "movement")
	var srcSQL string
	if byMovement {
		var movFilter string
		if f := plan.Filters["movement"]; f != nil {
			movFilter = " AND v.kind = ANY(" + b.arg(f) + ")"
		}
		hrPart := `SELECT h.bucket_at AS at, h.currency, h.product_id, v.kind, v.delta, v.logo_delta
  FROM billing.mrr_rollup_hourly h
  CROSS JOIN LATERAL (VALUES
    ('new', h.new_mrr, h.new_logos),
    ('expansion', h.expansion_mrr, 0::bigint),
    ('contraction', h.contraction_mrr, 0::bigint),
    ('churn', h.churn_mrr, h.churn_logos),
    ('reactivation', h.reactivation_mrr, h.reactivation_logos),
    ('correction', h.correction_mrr, h.correction_logos)
  ) v(kind, delta, logo_delta)
  WHERE ` + strings.Join(hrWhere, " AND ") + ` AND (v.delta <> 0 OR v.logo_delta <> 0)` + movFilter
		if needsRes {
			resFrom := b.arg(hEnd)
			toArg := b.arg(plan.To)
			asOfArg := b.arg(plan.AsOf)
			rWhere := []string{
				"r.merchant_id = " + m,
				"r.occurred_at >= " + resFrom + "::timestamptz",
				"r.occurred_at < " + toArg + "::timestamptz",
				"r.occurred_at <= " + asOfArg + "::timestamptz",
			}
			if curFilterArg != "" {
				rWhere = append(rWhere, "r.currency = ANY("+curFilterArg+")")
			}
			if f := plan.Filters["movement"]; f != nil {
				rWhere = append(rWhere, "r.kind = ANY("+b.arg(f)+")")
			}
			hrPart += `
  UNION ALL
  SELECT r.occurred_at AS at, r.currency, ` + nilUUID + `::uuid AS product_id, r.kind, r.delta, r.logo_delta::bigint
  FROM billing.mrr_movements r
  WHERE ` + strings.Join(rWhere, " AND ")
		}
		srcSQL = "(" + hrPart + ") x"
	} else {
		hrPart := `SELECT h.bucket_at AS at, h.currency, h.product_id,
         h.mrr_delta,
         (h.new_mrr + h.expansion_mrr + h.contraction_mrr + h.churn_mrr + h.reactivation_mrr)::bigint AS net_new_mrr,
         h.logo_delta,
         (h.new_logos + h.reactivation_logos)::bigint AS gained_logos,
         (-h.churn_logos)::bigint AS lost_logos
  FROM billing.mrr_rollup_hourly h
  WHERE ` + strings.Join(hrWhere, " AND ")
		if needsRes {
			resFrom := b.arg(hEnd)
			toArg := b.arg(plan.To)
			asOfArg := b.arg(plan.AsOf)
			rWhere := []string{
				"r.merchant_id = " + m,
				"r.occurred_at >= " + resFrom + "::timestamptz",
				"r.occurred_at < " + toArg + "::timestamptz",
				"r.occurred_at <= " + asOfArg + "::timestamptz",
			}
			if curFilterArg != "" {
				rWhere = append(rWhere, "r.currency = ANY("+curFilterArg+")")
			}
			hrPart += `
  UNION ALL
  SELECT r.occurred_at AS at, r.currency, ` + nilUUID + `::uuid AS product_id,
         r.delta AS mrr_delta,
         CASE WHEN r.kind IN ('new', 'expansion', 'reactivation', 'contraction', 'churn') THEN r.delta ELSE 0 END::bigint AS net_new_mrr,
         r.logo_delta::bigint AS logo_delta,
         CASE WHEN r.kind IN ('new', 'reactivation') THEN r.logo_delta ELSE 0 END::bigint AS gained_logos,
         CASE WHEN r.kind = 'churn' THEN -r.logo_delta ELSE 0 END::bigint AS lost_logos
  FROM billing.mrr_movements r
  WHERE ` + strings.Join(rWhere, " AND ")
		}
		srcSQL = "(" + hrPart + ") x"
	}

	var sel, group []string
	if plan.HasTime {
		spec := familySpec{TimeExpr: "x.at"}
		sel = append(sel, bucketExpr(spec, b.arg(plan.Grain), b.arg(plan.zone().String()))+" AS bucket")
		group = append(group, "1")
	}
	for _, d := range plan.Dims {
		var expr string
		switch d {
		case "currency":
			expr = "x.currency"
		case "product_id":
			expr = "'prod_' || x.product_id::text"
		case "movement":
			expr = "x.kind"
		default:
			return stmt{}, false, nil
		}
		sel = append(sel, expr+" AS dim_"+d)
		group = append(group, fmt.Sprint(len(sel)))
	}
	for _, l := range leaves {
		var expr string
		if byMovement {
			switch l.Name {
			case "net_new_mrr":
				expr = "COALESCE(SUM(x.delta) FILTER (WHERE x.kind IN ('new', 'expansion', 'reactivation', 'contraction', 'churn')), 0)::bigint"
			case "mrr_movements":
				expr = "COALESCE(SUM(x.delta), 0)::bigint"
			case "subscriber_movements", "subscriber_net_change":
				expr = "COALESCE(SUM(x.logo_delta), 0)::bigint"
			case "subscribers_gained":
				expr = "COALESCE(SUM(x.logo_delta) FILTER (WHERE x.kind IN ('new', 'reactivation')), 0)::bigint"
			case "subscribers_lost":
				expr = "COALESCE(-SUM(x.logo_delta) FILTER (WHERE x.kind = 'churn'), 0)::bigint"
			default:
				return stmt{}, false, nil
			}
		} else {
			switch l.Name {
			case "net_new_mrr":
				expr = "COALESCE(SUM(x.net_new_mrr), 0)::bigint"
			case "mrr_movements":
				expr = "COALESCE(SUM(x.mrr_delta), 0)::bigint"
			case "subscriber_movements", "subscriber_net_change":
				expr = "COALESCE(SUM(x.logo_delta), 0)::bigint"
			case "subscribers_gained":
				expr = "COALESCE(SUM(x.gained_logos), 0)::bigint"
			case "subscribers_lost":
				expr = "COALESCE(SUM(x.lost_logos), 0)::bigint"
			default:
				return stmt{}, false, nil
			}
		}
		sel = append(sel, expr+" AS m_"+l.Name)
	}

	sql := "SELECT " + strings.Join(sel, ",\n       ") + "\nFROM " + srcSQL
	if len(group) > 0 {
		sql += "\nGROUP BY " + strings.Join(group, ", ")
	}
	return stmt{family: FamMRRFlows, sql: sql, args: b.args, leaves: leaves, hasTime: plan.HasTime}, true, nil
}

// compileCohortRollup compiles FamCohort against Layer-3
// billing.mrr_cohort_monthly for UTC month-aligned queries (+ bounded current
// month from billing.mrr_movements when plan.To exceeds the current month's
// start). Non-UTC zones, product_group, and multi-product subsets fall back
// cleanly to Layer-2.
func compileCohortRollup(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, bool, error) {
	if plan.zone().String() != "UTC" || byDim(plan, "product_group") {
		return stmt{}, false, nil
	}
	cohortFrom := calendarutil.BucketStart(plan.From, "month", time.UTC).UTC()
	curMonthStart := time.Date(plan.AsOf.UTC().Year(), plan.AsOf.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	if !isUTCMonthStart(plan.To) && (plan.To.Before(plan.AsOf) || !plan.To.After(curMonthStart)) {
		return stmt{}, false, nil
	}
	filteredProds, hasProdFilter, prodOK := safeFilteredProducts(plan)
	if !prodOK {
		return stmt{}, false, nil
	}
	groupedByProd := slices.Contains(plan.Dims, "product_id")
	if hasProdFilter && len(filteredProds) > 1 && !groupedByProd {
		return stmt{}, false, nil
	}

	hasPartialMonth := plan.To.After(curMonthStart)
	if hasPartialMonth && byProducts(plan) {
		return stmt{}, false, nil
	}
	wantsMRR := slices.Contains(plan.Dims, "basis") || slices.Contains(plan.Filters["basis"], "mrr")
	if wantsMRR && byProducts(plan) {
		// billing.mrr_cohort_monthly tracks net mrr_delta, not per-product gross
		// starting MRR; fall back to Layer-2 lineMovements for exact parity.
		return stmt{}, false, nil
	}

	b := &binder{}
	zone := b.arg("UTC")
	merchant := b.arg(merchantID)
	nilUUID := b.arg(uuid.Nil)
	toMonthBound := plan.To.UTC()
	if !isUTCMonthStart(toMonthBound) {
		toMonthBound = time.Date(toMonthBound.Year(), toMonthBound.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	}
	fromDate := b.arg(cohortFrom.Format("2006-01-02"))
	toDate := b.arg(toMonthBound.Format("2006-01-02"))
	toTS := b.arg(plan.To)

	prodFilter := "c.product_id = " + nilUUID + "::uuid"
	prodSel, prodUnit, prodSame, prodGroup := "", "", "", ""
	if byProducts(plan) {
		if hasProdFilter {
			prodFilter = "c.product_id = ANY(" + b.arg(filteredProds) + "::uuid[])"
		} else {
			prodFilter = "c.product_id <> " + nilUUID + "::uuid"
		}
		if groupedByProd {
			prodSel = ", 'prod_' || c.product_id::text AS product"
			prodUnit = ", product"
			prodSame = " AND f.product = g.product"
			prodGroup = ", 'prod_' || c.product_id::text"
		}
	}
	aProdSame := strings.ReplaceAll(prodSame, "f.", "a.")

	basis := `'subscribers'`
	bases := `(VALUES ('subscribers'))`
	if slices.Contains(plan.Dims, "basis") || plan.Filters["basis"] != nil {
		bases = `(VALUES ('subscribers'), ('mrr'))`
		basis = "b.basis"
	}
	var filters []string
	for _, d := range sortedFilterDims(plan.Filters) {
		if d == "product_id" || d == "product_group" {
			continue
		}
		col, ok := map[string]string{"currency": "g.currency", "cohort": "g.cohort_label", "months_since_start": "g.n::text", "basis": "b.basis"}[d]
		if !ok {
			return stmt{}, false, nil
		}
		filters = append(filters, fmt.Sprintf("%s = ANY(%s)", col, b.arg(plan.Filters[d])))
	}
	var sel []string
	for _, d := range plan.Dims {
		col, ok := map[string]string{"currency": "g.currency", "cohort": "g.cohort_label", "months_since_start": "g.n::text", "basis": basis, "product_id": "g.product"}[d]
		if !ok {
			return stmt{}, false, nil
		}
		sel = append(sel, col+" AS dim_"+d)
	}
	for _, m := range leaves {
		switch m.Name {
		case "cohort_value":
			sel = append(sel, "CASE WHEN "+basis+" = 'mrr' THEN g.cum_amount ELSE g.cum_logos END AS m_cohort_value")
		case "cohort_size":
			sel = append(sel, "CASE WHEN "+basis+" = 'mrr' THEN g.mrr_size ELSE g.sub_size END AS m_cohort_size")
		case "cohort_members":
			sel = append(sel, "g.sub_size AS m_cohort_members")
		default:
			return stmt{}, false, nil
		}
	}

	var fromTS, asOfTS string
	if hasPartialMonth || wantsMRR {
		fromTS = b.arg(cohortFrom)
		asOfTS = b.arg(plan.AsOf)
	}
	fUpper := "c.activity_month < " + toDate + "::date"
	fUnion := ""
	if hasPartialMonth {
		curMonthDate := b.arg(curMonthStart.Format("2006-01-02"))
		curMonthTS := b.arg(curMonthStart)
		fUpper = "c.activity_month < " + curMonthDate + "::date"
		fUnion = `
	UNION ALL
	SELECT m.currency,
	       date_trunc('month', m.cohort_at, 'UTC') AS cohort,
	       GREATEST(date_trunc('month', m.occurred_at, 'UTC'), date_trunc('month', m.cohort_at, 'UTC')) AS month,
	       SUM(m.logo_delta)::bigint AS logos,
	       SUM(m.delta)::bigint AS amount
	FROM billing.mrr_movements m
	WHERE m.merchant_id = ` + merchant + `
	  AND m.cohort_at >= ` + fromTS + `::timestamptz AND m.cohort_at < ` + toTS + `::timestamptz
	  AND m.occurred_at >= ` + curMonthTS + `::timestamptz AND m.occurred_at < ` + toTS + `::timestamptz AND m.occurred_at <= ` + asOfTS + `::timestamptz
	GROUP BY 1, 2, 3`
	}
	smCTE, smJoin, mrrSizeExpr := "", "", "0::bigint"
	if wantsMRR {
		smCTE = `, sm AS (
	SELECT m.currency,
	       date_trunc('month', m.cohort_at, 'UTC') AS cohort,
	       SUM(m.delta)::bigint AS start_mrr
	FROM billing.mrr_movements m
	WHERE m.merchant_id = ` + merchant + `
	  AND m.cohort_at >= ` + fromTS + `::timestamptz AND m.cohort_at < ` + toTS + `::timestamptz
	  AND m.occurred_at = m.cohort_at
	  AND m.occurred_at <= ` + asOfTS + `::timestamptz
	GROUP BY 1, 2
)`
		smJoin = "\n\tLEFT JOIN sm ON sm.currency = g.currency AND sm.cohort = g.cohort"
		mrrSizeExpr = "COALESCE(sm.start_mrr, 0)::bigint"
	}

	gProdUnit := ""
	if groupedByProd {
		gProdUnit = ", g.product"
	}
	kProdUnit := ""
	if groupedByProd {
		kProdUnit = ", k.product"
	}
	part := "g.currency" + gProdUnit + ", g.cohort"

	sql := `WITH f AS (
	SELECT c.currency` + prodSel + `,
	       (c.cohort_month::timestamp AT TIME ZONE 'UTC') AS cohort,
	       (c.activity_month::timestamp AT TIME ZONE 'UTC') AS month,
	       SUM(c.logo_delta)::bigint AS logos,
	       SUM(c.mrr_delta)::bigint AS amount
	FROM billing.mrr_cohort_monthly c
	WHERE c.merchant_id = ` + merchant + ` AND ` + prodFilter + `
	  AND c.cohort_month >= ` + fromDate + `::date AND c.cohort_month < ` + toDate + `::date
	  AND ` + fUpper + `
	GROUP BY c.currency` + prodGroup + `, c.cohort_month, c.activity_month` + fUnion + `
), a AS (
	SELECT c.currency` + prodSel + `,
	       (c.cohort_month::timestamp AT TIME ZONE 'UTC') AS cohort,
	       SUM(c.cohort_members)::bigint AS members
	FROM billing.mrr_cohort_monthly c
	WHERE c.merchant_id = ` + merchant + ` AND ` + prodFilter + `
	  AND c.cohort_month >= ` + fromDate + `::date AND c.cohort_month < ` + toDate + `::date
	  AND c.activity_month = c.cohort_month
	GROUP BY c.currency` + prodGroup + `, c.cohort_month
	HAVING SUM(c.cohort_members) > 0
)` + smCTE + `, g0 AS (
	SELECT k.currency` + kProdUnit + `, k.cohort, to_char(k.cohort AT TIME ZONE ` + zone + `, 'YYYY-MM') AS cohort_label, mm.n,
	       ((k.cohort AT TIME ZONE ` + zone + `) + make_interval(months => mm.n)) AT TIME ZONE ` + zone + ` AS month
	FROM (SELECT currency` + prodUnit + `, cohort FROM f UNION SELECT currency` + prodUnit + `, cohort FROM a) k
	CROSS JOIN LATERAL generate_series(0, LEAST(1200, GREATEST(0,
	       ((EXTRACT(YEAR FROM (` + toTS + `::timestamptz AT TIME ZONE ` + zone + `))::int - EXTRACT(YEAR FROM (k.cohort AT TIME ZONE ` + zone + `))::int) * 12
	        + (EXTRACT(MONTH FROM (` + toTS + `::timestamptz AT TIME ZONE ` + zone + `))::int - EXTRACT(MONTH FROM (k.cohort AT TIME ZONE ` + zone + `))::int) + 1)))) mm(n)
	WHERE ((k.cohort AT TIME ZONE ` + zone + `) + make_interval(months => mm.n)) AT TIME ZONE ` + zone + ` < ` + toTS + `
), g AS (
	SELECT g.currency` + gProdUnit + `, g.cohort, g.cohort_label, g.n, g.month,
	       SUM(COALESCE(f.logos, 0)) OVER (PARTITION BY ` + part + ` ORDER BY g.n ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)::bigint AS cum_logos,
	       SUM(COALESCE(f.amount, 0)) OVER (PARTITION BY ` + part + ` ORDER BY g.n ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)::bigint AS cum_amount,
	       ` + mrrSizeExpr + ` AS mrr_size,
	       COALESCE(a.members, 0)::bigint AS sub_size
	FROM g0 g
	LEFT JOIN f ON f.currency = g.currency AND f.cohort = g.cohort` + prodSame + ` AND f.month = g.month
	LEFT JOIN a ON a.currency = g.currency AND a.cohort = g.cohort` + aProdSame + smJoin + `
)
SELECT ` + strings.Join(sel, ",\n       ") + `
FROM g CROSS JOIN ` + bases + ` b(basis)`
	if len(filters) > 0 {
		sql += "\nWHERE " + strings.Join(filters, " AND ")
	}
	return stmt{family: FamCohort, sql: sql, args: b.args, leaves: leaves}, true, nil
}

// compileMRRBaseRollup compiles FamMRRBase (NRR, GRR, monthly subscriber churn)
// against Layer-3 billing.mrr_retention_monthly for completed UTC monthly series.
func compileMRRBaseRollup(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, bool, error) {
	if !plan.HasTime || plan.Grain != "month" || plan.zone().String() != "UTC" {
		return stmt{}, false, nil
	}
	if byPSP(plan) || byDim(plan, "product_group") {
		return stmt{}, false, nil
	}
	if plan.Filters["churn_type"] != nil && !slices.Contains(plan.Dims, "churn_type") {
		return stmt{}, false, nil
	}
	if !isUTCMonthStart(plan.From) || !isUTCMonthStart(plan.To) || len(plan.Buckets) == 0 || !plan.From.Equal(plan.Buckets[0]) {
		return stmt{}, false, nil
	}
	filteredProds, hasProdFilter, prodOK := safeFilteredProducts(plan)
	if !prodOK {
		return stmt{}, false, nil
	}
	groupedByProd := slices.Contains(plan.Dims, "product_id")
	if hasProdFilter && len(filteredProds) > 1 && !groupedByProd {
		return stmt{}, false, nil
	}
	curMonthStart := time.Date(plan.AsOf.UTC().Year(), plan.AsOf.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	if plan.To.After(curMonthStart) {
		return stmt{}, false, nil
	}

	b := &binder{}
	m := b.arg(merchantID)
	nilUUID := b.arg(uuid.Nil)
	fromDate := b.arg(plan.From.UTC().Format("2006-01-02"))
	toDate := b.arg(plan.To.UTC().Format("2006-01-02"))

	where := []string{
		"r.merchant_id = " + m,
		"r.month_utc >= " + fromDate + "::date",
		"r.month_utc < " + toDate + "::date",
	}
	if !byProducts(plan) {
		where = append(where, "r.product_id = "+nilUUID+"::uuid")
	} else if hasProdFilter {
		where = append(where, "r.product_id = ANY("+b.arg(filteredProds)+"::uuid[])")
	} else {
		where = append(where, "r.product_id <> "+nilUUID+"::uuid")
	}
	if f := plan.Filters["currency"]; f != nil {
		where = append(where, "r.currency = ANY("+b.arg(f)+")")
	}

	ctJoin, ctWhere := churnTypes(plan, b)
	where = append(where, ctWhere...)

	sel := []string{"(r.month_utc::timestamp AT TIME ZONE 'UTC') AS bucket"}
	group := []string{"1"}
	for _, d := range plan.Dims {
		var expr string
		switch d {
		case "currency":
			expr = "r.currency"
		case "product_id":
			expr = "'prod_' || r.product_id::text"
		case "churn_type":
			expr = "ct.churn_type"
		default:
			return stmt{}, false, nil
		}
		sel = append(sel, expr+" AS dim_"+d)
		group = append(group, fmt.Sprint(len(sel)))
	}
	for _, l := range leaves {
		var expr string
		switch l.Name {
		case "base_mrr_drop":
			expr = "COALESCE(SUM(r.base_mrr_drop), 0)::bigint"
		case "base_mrr_lost":
			expr = "COALESCE(SUM(r.base_mrr_lost), 0)::bigint"
		case "base_mrr_corrected":
			expr = "COALESCE(SUM(r.base_mrr_corrected), 0)::bigint"
		case "base_pruned":
			expr = "COALESCE(SUM(r.base_pruned), 0)::bigint"
		case "churned_subscribers":
			if ctJoin != "" {
				expr = `COALESCE(SUM(CASE ct.churn_type
					WHEN 'voluntary' THEN r.churned_voluntary
					WHEN 'involuntary' THEN r.churned_involuntary
					WHEN 'chargeback' THEN r.churned_chargeback
					ELSE r.churned_unknown END), 0)::bigint`
			} else {
				expr = "COALESCE(SUM(r.churned_voluntary + r.churned_involuntary + r.churned_chargeback + r.churned_unknown), 0)::bigint"
			}
		default:
			return stmt{}, false, nil
		}
		sel = append(sel, expr+" AS m_"+l.Name)
	}

	sql := "SELECT " + strings.Join(sel, ",\n       ") +
		"\nFROM billing.mrr_retention_monthly r" + ctJoin +
		"\nWHERE " + strings.Join(where, " AND ") +
		"\nGROUP BY " + strings.Join(group, ", ")
	return stmt{family: FamMRRBase, sql: sql, args: b.args, leaves: leaves, hasTime: true}, true, nil
}

func seqNums(from, to int) []string {
	out := make([]string, 0, to-from+1)
	for i := from; i <= to; i++ {
		out = append(out, fmt.Sprint(i))
	}
	return out
}
