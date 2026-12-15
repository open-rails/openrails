package metrics

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// ErrRevenueMonth refuses a report month that is not YYYY-MM.
var ErrRevenueMonth = errors.New("month must be YYYY-MM")

// ErrRevenueMonthAhead refuses a month that starts after now: its figures
// would be today's balances read as if they were that month's.
var ErrRevenueMonthAhead = errors.New("month has not started")

// reportFigures orders a report's figures; balance accounts map to their
// opening and closing figures.
var reportFigures = []billing.RevenueFigure{
	billing.RevenueFigureSubscriptionRevenue, billing.RevenueFigureOneTimeRevenue, billing.RevenueFigureUsageRevenue,
	billing.RevenueFigureBreakageRevenue, billing.RevenueFigureRefunds, billing.RevenueFigureChargebacks,
	billing.RevenueFigureRevenueAdjustments, billing.RevenueFigureDeferredRevenueOpening, billing.RevenueFigureDeferredRevenueClosing,
	billing.RevenueFigureCreditOpening, billing.RevenueFigureCreditClosing, billing.RevenueFigureCreditsSold,
	billing.RevenueFigureUsageOwedOpening, billing.RevenueFigureUsageOwedClosing,
}

var balanceFigures = map[string][2]billing.RevenueFigure{
	"deferred_revenue":        {billing.RevenueFigureDeferredRevenueOpening, billing.RevenueFigureDeferredRevenueClosing},
	"deferred_revenue_credit": {billing.RevenueFigureCreditOpening, billing.RevenueFigureCreditClosing},
	"usage_receivable":        {billing.RevenueFigureUsageOwedOpening, billing.RevenueFigureUsageOwedClosing},
}

var reportCreditsSoldSQL = `SELECT cl.paid_currency, COALESCE('prod_' || cl.product_id::text, ''), sum(cl.paid_amount)::bigint
FROM billing.credit_grants cl
WHERE cl.merchant_id = $1 AND cl.created_at >= $2 AND cl.created_at < $3 AND cl.paid_amount > 0
  AND cl.source <> 'commit_rollover'
  AND NOT ` + moneyutil.ExcludedTestGrant("cl.merchant_id", "cl.payment_id") + `
GROUP BY 1, 2`

// RevenueReport is the merchant's figures for an accounting month (YYYY-MM)
// with the clock at now: recognised revenue by account, deferred revenue,
// unspent credit and usage owed as it opens and closes, and credits sold, per
// currency and product.
func (s *Service) RevenueReport(ctx context.Context, month string, now time.Time) (*billing.RevenueReport, error) {
	start, err := time.Parse("2006-01", strings.TrimSpace(month))
	if err != nil {
		return nil, ErrRevenueMonth
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	zone, err := s.Zone(ctx)
	if err != nil {
		return nil, err
	}
	from := calendarutil.DayStart(start.Year(), start.Month(), 1, zone)
	if from.After(now) {
		return nil, ErrRevenueMonthAhead
	}
	to := calendarutil.DayStart(start.Year(), start.Month()+1, 1, zone)
	plan := &Plan{Dims: []string{"currency", "account", "product_id"}, From: from, To: to, Zone: zone, AsOf: now.UTC(), Filters: map[string][]string{}}
	r := &revenueRead{plan: plan, merchant: mid.UUID(), loc: zone, now: now.UTC(),
		recognized: &Measure{Name: "recognized_revenue", Family: FamRevenue}, balance: &Measure{Name: "balance", Family: FamBalances},
		edges: []time.Time{from, to}, labels: []time.Time{from, to}}
	groups := map[string]*group{}
	type key struct {
		currency, product string
		figure            billing.RevenueFigure
	}
	sums := map[key]int64{}
	err = s.readTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		lines, err := loadRevenueLines(ctx, tx, r)
		if err != nil {
			return err
		}
		r.foldLines(groups, lines)
		if err := r.foldMoves(ctx, tx, groups); err != nil {
			return err
		}
		if err := r.foldGrants(ctx, tx, groups); err != nil {
			return err
		}
		if err := r.foldHeld(ctx, tx, groups); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, reportCreditsSoldSQL, mid.UUID(), from, to)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var currency, product string
			var amount int64
			if err := rows.Scan(&currency, &product, &amount); err != nil {
				return err
			}
			sums[key{currency, product, billing.RevenueFigureCreditsSold}] += amount
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		currency, account, product := g.dims[0], g.dims[1], g.dims[2]
		if v, ok := g.vals["recognized_revenue"]; ok {
			sums[key{currency, product, billing.RevenueFigure(account)}] += v.n
		}
		if v, ok := g.vals["balance"]; ok {
			figures, ok := balanceFigures[account]
			if !ok {
				continue
			}
			figure := figures[1]
			if g.bucket.Equal(from) {
				figure = figures[0]
			}
			sums[key{currency, product, figure}] += v.n
		}
	}
	var reg currency.Registry
	for k := range sums {
		if currency.IsUnitCode(k.currency) {
			reg, err = merchantconfig.NewStore(s.db).Registry(ctx)
			if err != nil {
				return nil, err
			}
			break
		}
	}
	out := &billing.RevenueReport{Month: start.Format("2006-01"), Timezone: zone.String(), From: from.UTC(), To: to.UTC(), Lines: []billing.RevenueReportLine{}}
	for k, amount := range sums {
		if amount == 0 {
			continue
		}
		figure, err := moneyutil.FormatWire(reg, amount, k.currency)
		if err != nil {
			return nil, err
		}
		line := billing.RevenueReportLine{Currency: catalog.Currency(k.currency), Figure: k.figure, Amount: figure}
		if k.product != "" {
			if id, err := billing.ParseProductID(k.product); err == nil {
				line.ProductID = &id
			}
		}
		out.Lines = append(out.Lines, line)
	}
	slices.SortFunc(out.Lines, func(a, b billing.RevenueReportLine) int {
		if c := strings.Compare(string(a.Currency), string(b.Currency)); c != 0 {
			return c
		}
		if c := strings.Compare(productKey(a.ProductID), productKey(b.ProductID)); c != 0 {
			return c
		}
		return slices.Index(reportFigures, a.Figure) - slices.Index(reportFigures, b.Figure)
	})
	return out, nil
}

func productKey(id *billing.ProductID) string {
	if id == nil {
		return ""
	}
	return id.String()
}
