package metrics

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

type horizonDaySlot struct {
	start  time.Time
	weight float64
}

type newSalesFit struct {
	intercept    float64
	slope        float64
	activeDays   int
	currentDaily int64
	trend30d     float64
	ok           bool
}

// fitNewSalesOLS fits an ordinary least squares daily rate and linear trend
// over daily initial-sale cash amounts (native currency units) for the active
// lookback window. When hasEarlier is false, leading zero days before the first
// observed sale are trimmed so recently launched merchants do not produce an
// artificial upward slope from pre-launch zeroes.
func fitNewSalesOLS(daily []int64, hasEarlier bool) newSalesFit {
	if len(daily) == 0 {
		return newSalesFit{}
	}
	start := 0
	if !hasEarlier {
		first := -1
		for i, v := range daily {
			if v > 0 {
				first = i
				break
			}
		}
		if first < 0 {
			return newSalesFit{}
		}
		start = first
	}
	ys := daily[start:]
	n := len(ys)
	if n == 0 {
		return newSalesFit{}
	}
	var total int64
	for _, v := range ys {
		total += v
	}
	if total <= 0 {
		return newSalesFit{}
	}
	mean := float64(total) / float64(n)
	if n == 1 {
		return newSalesFit{
			intercept:    mean,
			slope:        0,
			activeDays:   1,
			currentDaily: int64(math.Round(mean)),
			trend30d:     0,
			ok:           true,
		}
	}
	xBar := float64(n-1) / 2.0
	sxx := float64(n) * (float64(n)*float64(n) - 1.0) / 12.0
	var sxy float64
	for i, y := range ys {
		sxy += (float64(i) - xBar) * (float64(y) - mean)
	}
	slope := sxy / sxx
	intercept := mean - slope*xBar
	current := math.Max(0, intercept+slope*float64(n-1))
	trend30d := (30.0 * slope) / mean
	return newSalesFit{
		intercept:    intercept,
		slope:        slope,
		activeDays:   n,
		currentDaily: int64(math.Round(current)),
		trend30d:     trend30d,
		ok:           true,
	}
}

// projectDay evaluates the fitted daily projection at offset j (0-based from
// the first day of the forecast horizon), clamped at zero.
func (f newSalesFit) projectDay(j int) float64 {
	return math.Max(0, f.intercept+f.slope*float64(f.activeDays+j))
}

// calendarDayStarts returns each calendar day start in [from, to) in zone.
func calendarDayStarts(from, to time.Time, zone *time.Location) []time.Time {
	var days []time.Time
	y, m, d := from.In(zone).Date()
	for cur := calendarutil.DayStart(y, m, d, zone); cur.Before(to); {
		days = append(days, cur.UTC())
		ny, nm, nd := time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC).Date()
		cur = calendarutil.DayStart(ny, nm, nd, zone)
		y, m, d = ny, nm, nd
	}
	return days
}

// horizonDaySlots returns each calendar day overlapping [from, to) in zone
// along with the fraction of that day covered by [from, to).
func horizonDaySlots(from, to time.Time, zone *time.Location) []horizonDaySlot {
	if !from.Before(to) {
		return nil
	}
	var slots []horizonDaySlot
	y, m, d := from.In(zone).Date()
	for cur := calendarutil.DayStart(y, m, d, zone); cur.Before(to); {
		ny, nm, nd := time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC).Date()
		next := calendarutil.DayStart(ny, nm, nd, zone)
		segStart := later(cur, from)
		segEnd := earlier(next, to)
		if segEnd.After(segStart) {
			weight := 1.0
			if !segStart.Equal(cur) || !segEnd.Equal(next) {
				weight = float64(segEnd.Sub(segStart)) / float64(next.Sub(cur))
			}
			slots = append(slots, horizonDaySlot{start: cur.UTC(), weight: weight})
		}
		cur = next
		y, m, d = ny, nm, nd
	}
	return slots
}

// runNewSalesForecast folds FamNewSalesForecast leaves into groups by reading
// daily initial-sale cash over the three complete calendar months before the
// range, fitting a daily rate and linear trend per dimension tuple, and summing
// each projected day (clamped at zero) across [plan.From, plan.To).
func (s *Service) runNewSalesForecast(ctx context.Context, tx pgx.Tx, plan *Plan, merchantID uuid.UUID, groups map[string]*group) error {
	var leaves []*Measure
	for _, m := range plan.Measures {
		for _, l := range m.components() {
			if l.Family == FamNewSalesForecast && !slices.Contains(leaves, l) {
				leaves = append(leaves, l)
			}
		}
	}
	if len(leaves) == 0 {
		return nil
	}

	zone := plan.zone()
	fitEnd := calendarutil.DateStart(plan.From, zone)
	fitStart := threeMonthsBefore(fitEnd, zone)
	lookbackDays := calendarDayStarts(fitStart, fitEnd, zone)
	if len(lookbackDays) == 0 {
		markNewSalesUnknown(plan, leaves, groups, nil)
		return nil
	}
	dayIndex := make(map[int64]int, len(lookbackDays))
	for i, d := range lookbackDays {
		dayIndex[d.UTC().UnixNano()] = i
	}
	horizon := horizonDaySlots(plan.From, plan.To, zone)

	spec := families[FamNewSalesForecast]
	needsPrice := slices.Contains(plan.Dims, "product_id") || slices.Contains(plan.Dims, "product_group") ||
		plan.Filters["product_id"] != nil || plan.Filters["product_group"] != nil

	var args []any
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }

	sel := make([]string, 0, len(plan.Dims)+3)
	groupCols := make([]string, 0, len(plan.Dims)+1)
	for _, d := range plan.Dims {
		expr, ok := spec.DimExprs[d]
		if !ok {
			return fmt.Errorf("metrics: family %s lacks dimension %s (registry bug)", FamNewSalesForecast, d)
		}
		sel = append(sel, expr+" AS dim_"+d)
		groupCols = append(groupCols, fmt.Sprintf("%d", len(sel)))
	}
	zoneArg := arg(zone.String())
	sel = append(sel, fmt.Sprintf("date_trunc('day', p.occurred_at, %s) AS day_start", zoneArg))
	groupCols = append(groupCols, fmt.Sprintf("%d", len(sel)))
	sel = append(sel, "COALESCE(SUM(p.amount), 0)::bigint AS amount", "COUNT(*)::bigint AS sale_count")

	fromClause := "billing.payments p\n" + checkoutOf
	if needsPrice {
		fromClause += "\n" + paymentPriceJoin
	}

	where := []string{
		"p.merchant_id = " + arg(merchantID),
		"p.deleted_at IS NULL",
		"p.reversal_kind IS NULL",
		"p.amount > 0",
		"NOT " + moneyutil.ExcludedTestPSP("p.merchant_id", "p.psp_id"),
		"(p.psp_id IS NULL OR NOT " + pastKnownThrough("p.merchant_id", "p.psp_id", "p.occurred_at") + ")",
		billKindSQL("p", "paid_invoice") + " = 'initial'",
		"p.occurred_at >= " + arg(fitStart.UTC()),
		"p.occurred_at < " + arg(fitEnd.UTC()),
	}
	for _, d := range sortedFilterDims(plan.Filters) {
		expr, ok := spec.DimExprs[d]
		if !ok {
			return fmt.Errorf("metrics: family %s lacks filter dimension %s (registry bug)", FamNewSalesForecast, d)
		}
		where = append(where, fmt.Sprintf("%s = ANY(%s)", expr, arg(plan.Filters[d])))
	}

	querySQL := "SELECT " + strings.Join(sel, ",\n       ") +
		"\nFROM " + fromClause +
		"\nWHERE " + strings.Join(where, "\n  AND ") +
		"\nGROUP BY " + strings.Join(groupCols, ", ")

	rows, err := tx.Query(ctx, querySQL, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	type seriesEntry struct {
		dims       []string
		daily      []int64
		dailyCount []int64
	}
	byKey := map[string]*seriesEntry{}
	var order []string
	nDims := len(plan.Dims)
	for rows.Next() {
		dest := make([]any, nDims+3)
		dimVals := make([]*string, nDims)
		for i := range dimVals {
			dest[i] = &dimVals[i]
		}
		var dayStart time.Time
		var amount, saleCount int64
		dest[nDims] = &dayStart
		dest[nDims+1] = &amount
		dest[nDims+2] = &saleCount
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		dims := make([]string, nDims)
		for i, v := range dimVals {
			if v != nil {
				dims[i] = *v
			}
		}
		k := strings.Join(dims, "\x00")
		entry, ok := byKey[k]
		if !ok {
			entry = &seriesEntry{
				dims:       dims,
				daily:      make([]int64, len(lookbackDays)),
				dailyCount: make([]int64, len(lookbackDays)),
			}
			byKey[k] = entry
			order = append(order, k)
		}
		if idx, ok := dayIndex[dayStart.UTC().UnixNano()]; ok {
			entry.daily[idx] += amount
			entry.dailyCount[idx] += saleCount
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	populated := map[string]bool{}
	for _, k := range order {
		entry := byKey[k]
		hasEarlier, err := hasEarlierInitialSale(ctx, tx, merchantID, plan, spec, needsPrice, entry.dims, fitStart.UTC())
		if err != nil {
			return err
		}
		fit := fitNewSalesOLS(entry.daily, hasEarlier)
		fitCount := fitNewSalesOLS(entry.dailyCount, hasEarlier)
		if !fit.ok && !fitCount.ok {
			continue
		}
		populated[k] = true
		if plan.HasTime {
			bucketTotals := map[int64]float64{}
			bucketCounts := map[int64]float64{}
			for j, slot := range horizon {
				b := bucketForDay(plan.Buckets, slot.start)
				bk := b.UTC().UnixNano()
				if fit.ok {
					bucketTotals[bk] += fit.projectDay(j) * slot.weight
				}
				if fitCount.ok {
					bucketCounts[bk] += fitCount.projectDay(j) * slot.weight
				}
			}
			for _, b := range plan.Buckets {
				g := ensureGroup(groups, b, entry.dims)
				bk := b.UTC().UnixNano()
				total := int64(math.Round(bucketTotals[bk]))
				countTotal := int64(math.Round(bucketCounts[bk]))
				setNewSalesLeaves(g, leaves, total, countTotal, fit.currentDaily, fit.trend30d)
			}
		} else {
			var total, countTotal float64
			for j, slot := range horizon {
				if fit.ok {
					total += fit.projectDay(j) * slot.weight
				}
				if fitCount.ok {
					countTotal += fitCount.projectDay(j) * slot.weight
				}
			}
			g := ensureGroup(groups, time.Time{}, entry.dims)
			setNewSalesLeaves(g, leaves, int64(math.Round(total)), int64(math.Round(countTotal)), fit.currentDaily, fit.trend30d)
		}
	}

	markNewSalesUnknown(plan, leaves, groups, populated)
	return nil
}

func hasEarlierInitialSale(ctx context.Context, tx pgx.Tx, merchantID uuid.UUID, plan *Plan, spec familySpec, needsPrice bool, dims []string, fitStart time.Time) (bool, error) {
	var args []any
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }

	fromClause := "billing.payments p\n" + checkoutOf
	if needsPrice {
		fromClause += "\n" + paymentPriceJoin
	}
	where := []string{
		"p.merchant_id = " + arg(merchantID),
		"p.deleted_at IS NULL",
		"p.reversal_kind IS NULL",
		"p.amount > 0",
		"NOT " + moneyutil.ExcludedTestPSP("p.merchant_id", "p.psp_id"),
		"(p.psp_id IS NULL OR NOT " + pastKnownThrough("p.merchant_id", "p.psp_id", "p.occurred_at") + ")",
		billKindSQL("p", "paid_invoice") + " = 'initial'",
		"p.occurred_at < " + arg(fitStart),
	}
	for _, d := range sortedFilterDims(plan.Filters) {
		where = append(where, fmt.Sprintf("%s = ANY(%s)", spec.DimExprs[d], arg(plan.Filters[d])))
	}
	for i, d := range plan.Dims {
		where = append(where, fmt.Sprintf("%s = %s", spec.DimExprs[d], arg(dims[i])))
	}
	querySQL := "SELECT EXISTS (SELECT 1 FROM " + fromClause + "\nWHERE " + strings.Join(where, "\n  AND ") + " LIMIT 1)"
	var exists bool
	if err := tx.QueryRow(ctx, querySQL, args...).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func setNewSalesLeaves(g *group, leaves []*Measure, total, countTotal, dailyRate int64, trend float64) {
	for _, l := range leaves {
		switch l.Name {
		case "expected_new_sales":
			g.vals[l.Name] = leaf{n: total}
		case "expected_new_sales_count":
			g.vals[l.Name] = leaf{n: countTotal}
		case "expected_new_sales_daily_rate":
			g.vals[l.Name] = leaf{n: dailyRate}
		case "expected_new_sales_trend":
			g.vals[l.Name] = leaf{f: trend, float: true}
		}
	}
}

func markNewSalesUnknown(plan *Plan, leaves []*Measure, groups map[string]*group, populated map[string]bool) {
	for _, g := range groups {
		if populated[strings.Join(g.dims, "\x00")] {
			continue
		}
		for _, l := range leaves {
			g.vals[l.Name] = leaf{unknown: true}
		}
	}
	// When no dimensions are grouped (e.g. a single-currency dashboard tile) and
	// there is no new-sales history at all, emit an explicit unknown row so the
	// measure returns null rather than an empty result that callers might read
	// as zero.
	if len(plan.Dims) == 0 && len(populated) == 0 {
		if plan.HasTime {
			for _, b := range plan.Buckets {
				g := ensureGroup(groups, b, nil)
				for _, l := range leaves {
					g.vals[l.Name] = leaf{unknown: true}
				}
			}
		} else {
			g := ensureGroup(groups, time.Time{}, nil)
			for _, l := range leaves {
				g.vals[l.Name] = leaf{unknown: true}
			}
		}
	}
}

func bucketForDay(buckets []time.Time, day time.Time) time.Time {
	if len(buckets) == 0 {
		return time.Time{}
	}
	b := buckets[0]
	for _, cand := range buckets {
		if !cand.After(day) {
			b = cand
		} else {
			break
		}
	}
	return b
}
