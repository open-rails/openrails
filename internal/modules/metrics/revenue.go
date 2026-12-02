package metrics

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/modules/money/revenue"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// Revenue, deferred revenue and credit balances are computed on read from
// the billing record (internal/modules/money/revenue): paid invoice lines with
// their service periods and the payments and reversals that fund them, credit
// lots with their balance transactions, owed items and owed movements. The
// loaders read by index for the range: lines still earning after it starts,
// and invoices with a payment or reversal in it; lots open at its first edge;
// transactions and owed items dated in it.

// incomeAccounts are recognized_revenue's: revenue adds, contra revenue
// subtracts.
var incomeAccounts = func() []string {
	out := make([]string, len(revenue.Accounts))
	for i, a := range revenue.Accounts {
		out[i] = string(a)
	}
	return out
}()

// balanceAccounts are balance's: paid service not yet delivered, prepaid
// credit in money, usage owed, and credit held per unit at face.
var balanceAccounts = []string{"deferred_revenue", "deferred_revenue_credit", "usage_receivable", "customer_units"}

// paymentAccounts are the revenue accounts a payment's bill funds, as cash
// and payments split by account; a fee funds none.
var paymentAccounts = []string{"", string(revenue.SubscriptionRevenue), string(revenue.OneTimeRevenue), string(revenue.UsageRevenue)}

// accountValues is the account dimension's vocabulary.
var accountValues = func() []string {
	out := append([]string{""}, incomeAccounts...)
	for _, a := range balanceAccounts {
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}()

// paymentAccount is the revenue account a payment's bill funds: a usage
// invoice's or a bill of credit lines only is usage revenue (a lot's money is
// recognised as it is spent or lapses), a subscription's subscription
// revenue, any other one-time revenue. A processor fee funds none.
const paymentAccount = `CASE WHEN p.fee THEN ''
	WHEN EXISTS (SELECT 1 FROM billing.invoices ui WHERE ui.merchant_id = p.merchant_id AND ui.id = p.invoice_id AND ui.origin = 'usage')
		OR (SELECT bool_and(cl.credit_grant IS NOT NULL) FROM billing.invoice_lines cl WHERE cl.merchant_id = p.merchant_id AND cl.invoice_id = p.invoice_id)
		THEN 'usage_revenue'
	WHEN p.subscription_id IS NOT NULL THEN 'subscription_revenue'
	ELSE 'one_time_revenue' END`

// paymentsFrom is the payments family's rows: each payment and reversal, and
// each processor fee a PSP reported, signed as it left the cash (a fee given
// back adds).
const paymentsFrom = `(SELECT pm.merchant_id, pm.purchased_at, pm.amount, pm.currency, pm.status, pm.rail, pm.psp_id, pm.subscription_id,
		pm.invoice_id, pm.checkout_session_id, pm.refunded_payment_id, pm.reversal_kind, pm.refund_reason, pm.card_brand, pm.token_type, pm.attempt_kind,
		pm.discount_code, false AS fee
	FROM billing.payments pm
	UNION ALL
	SELECT pf.merchant_id, pf.occurred_at, -pf.amount, pf.currency, NULL, fp.rail, pf.psp_id, NULL, NULL, NULL, NULL, NULL,
		NULL, NULL, NULL, NULL, NULL, true
	FROM billing.processor_fees pf
	LEFT JOIN billing.psps fp ON fp.merchant_id = pf.merchant_id AND fp.id = pf.psp_id) p`

// revenueScope is the invoices a range's revenue reads: those with a line
// still earning from $2 (the earliest instant read), and those with a payment
// or reversal dated in [$3, $4).
const revenueScope = `WITH scope AS (
    SELECT l.invoice_id FROM billing.invoice_lines l
    WHERE l.merchant_id = $1 AND l.service_starts_at IS NOT NULL AND l.service_ends_at >= $2
    UNION
    SELECT p.invoice_id FROM billing.payments p
    WHERE p.merchant_id = $1 AND p.purchased_at >= $3 AND p.purchased_at < $4
), bills AS (
    SELECT i.* FROM scope s JOIN billing.invoices i ON i.merchant_id = $1 AND i.id = s.invoice_id
    WHERE i.status = 'paid' AND i.completed_at IS NOT NULL AND i.origin <> 'usage' AND i.total > 0
)
`

// The loaders, each a self-contained statement.
const (
	// revenueLinesSQL: each bill's lines in position order, with what they
	// sell.
	revenueLinesSQL = revenueScope + `SELECT b.id, b.currency, b.completed_at, l.id, l.amount, COALESCE('prod_' || l.product_id::text, ''),
       l.service_starts_at, l.service_ends_at, l.service_ended_at, COALESCE(l.billing_interval_months, 0),
       (l.billing_interval_hours IS NOT NULL OR l.billing_interval_months IS NOT NULL OR b.period_starts_at IS NOT NULL),
       (COALESCE(jsonb_typeof(l.credit_grant), 'null') <> 'null' OR COALESCE(jsonb_typeof(pr.credit_grant), 'null') <> 'null'),
       (l.amount > 0 AND l.source IS NOT DISTINCT FROM 'provider_adjustment')
FROM bills b
JOIN billing.invoice_lines l ON l.merchant_id = b.merchant_id AND l.invoice_id = b.id
LEFT JOIN billing.products pr ON pr.merchant_id = l.merchant_id AND pr.id = l.product_id
ORDER BY b.id, l.position`

	// revenuePaymentsSQL: the payments that brought each bill money (its own
	// first, then by when taken) and their settled reversals.
	revenuePaymentsSQL = revenueScope + `SELECT p.invoice_id, p.id, p.amount, p.purchased_at, p.created_at, COALESCE(p.reversal_kind, ''), p.refunded_payment_id,
       COALESCE(p.metadata ->> 'reverses_payment_id', ''), COALESCE(b.payment_id = p.id, false),
       (p.amount > 0 AND p.refunded_payment_id IS NULL AND p.reversal_kind IS NULL AND p.status IN ('succeeded', 'refunded')
        AND (p.money_movement = 'rail' OR p.channel = 'manual')),
       (p.refunded_payment_id IS NOT NULL AND p.reversal_kind IS NOT NULL AND p.status = 'succeeded' AND p.amount <> 0)
FROM bills b
JOIN billing.payments p ON p.merchant_id = b.merchant_id AND p.invoice_id = b.id
WHERE p.deleted_at IS NULL
ORDER BY p.purchased_at, p.id`

	// revenueCreditSQL: the credit lot each payment bought, and the money of
	// the units each reversal's adjustment withdrew from it.
	revenueCreditSQL = revenueScope + `SELECT lot.payment_id, lot.paid_amount, lot.units, x.payment_id, x.amount,
       (SELECT COALESCE(sum(y.amount), 0) FROM billing.balance_transactions y
        WHERE y.merchant_id = x.merchant_id AND y.lot_id = x.lot_id AND (y.created_at, y.id) < (x.created_at, x.id))::bigint
FROM bills b
JOIN billing.payments p ON p.merchant_id = b.merchant_id AND p.invoice_id = b.id
JOIN billing.credit_lots lot ON lot.merchant_id = p.merchant_id AND lot.payment_id = p.id AND lot.paid_amount IS NOT NULL
LEFT JOIN LATERAL (
    SELECT x.merchant_id, x.lot_id, x.payment_id, x.amount, x.created_at, x.id FROM billing.balance_transactions x
    JOIN billing.payments r ON r.merchant_id = x.merchant_id AND r.id = x.payment_id
    WHERE x.merchant_id = lot.merchant_id AND x.lot_id = lot.id AND x.type = 'refund' AND r.refunded_payment_id = lot.payment_id
) x ON true`

	// revenueUnitSQL: the lots' money each line priced in a merchant's unit
	// was paid with, by spend.
	revenueUnitSQL = revenueScope + `SELECT x.invoice_id, x.source_id, x.amount, x.occurred_at, lot.paid_amount, COALESCE(lot.paid_currency, lot.unit), lot.units, lot.source,
       (SELECT COALESCE(sum(y.amount), 0) FROM billing.balance_transactions y
        WHERE y.merchant_id = x.merchant_id AND y.lot_id = x.lot_id AND (y.created_at, y.id) < (x.created_at, x.id))::bigint
FROM bills b
JOIN billing.balance_transactions x ON x.merchant_id = b.merchant_id AND x.invoice_id = b.id AND x.type = 'spend' AND x.amount < 0 AND x.source = 'order_line'
JOIN billing.credit_lots lot ON lot.merchant_id = x.merchant_id AND lot.id = x.lot_id
ORDER BY x.created_at, x.id`

	// revenueNonCashSQL: what each bill's first settled provider bill says
	// was settled without gateway money.
	revenueNonCashSQL = revenueScope + `SELECT DISTINCT ON (pb.invoice_id) pb.invoice_id, pb.non_cash_amount
FROM bills b
JOIN billing.provider_bills pb ON pb.merchant_id = b.merchant_id AND pb.invoice_id = b.id
WHERE pb.settled_at IS NOT NULL
ORDER BY pb.invoice_id, pb.settled_at, pb.created_at`

	// revenueMovesSQL: the balance movements that happened in [$2, $3), with the lot
	// each names and, for a reversal's withdrawal, whether the lot is the
	// reversed purchase's own (its cash returns the money).
	revenueMovesSQL = `SELECT x.type, x.currency, x.amount, x.owed, x.occurred_at, x.invoice_id IS NOT NULL,
       lot.paid_amount, COALESCE(lot.paid_currency, lot.unit), lot.units, COALESCE(lot.source, ''), COALESCE('prod_' || lot.product_id::text, ''),
       COALESCE((SELECT sum(y.amount) FROM billing.balance_transactions y
        WHERE y.merchant_id = x.merchant_id AND y.lot_id = x.lot_id AND (y.created_at, y.id) < (x.created_at, x.id)), 0)::bigint,
       COALESCE(r.refunded_payment_id = lot.payment_id AND ri.origin <> 'usage', false)
FROM billing.balance_transactions x
LEFT JOIN billing.credit_lots lot ON lot.merchant_id = x.merchant_id AND lot.id = x.lot_id
LEFT JOIN billing.payments r ON r.merchant_id = x.merchant_id AND r.id = x.payment_id AND x.type = 'refund'
LEFT JOIN billing.invoices ri ON ri.merchant_id = r.merchant_id AND ri.id = r.invoice_id
WHERE x.merchant_id = $1 AND x.occurred_at >= $2 AND x.occurred_at < $3`

	// revenueOwedSQL: usage owed as it accrued, dated in [$2, $3).
	revenueOwedSQL = `SELECT o.currency, o.accrued_at, o.amount FROM billing.owed_items o
WHERE o.merchant_id = $1 AND o.accrued_at >= $2 AND o.accrued_at < $3 AND o.source_type = 'owed_accrual'`

	// revenueUsageReversalsSQL: the reversals of the usage invoice payments
	// a reversal dated in [$2, $3) reversed, in the order they were stored,
	// with the owed each reopened or settled.
	revenueUsageReversalsSQL = `WITH hit AS (
    SELECT DISTINCT r.refunded_payment_id AS id FROM billing.payments r
    JOIN billing.invoices i ON i.merchant_id = r.merchant_id AND i.id = r.invoice_id AND i.origin = 'usage'
    WHERE r.merchant_id = $1 AND r.refunded_payment_id IS NOT NULL AND r.purchased_at >= $2 AND r.purchased_at < $3
)
SELECT r.refunded_payment_id, r.currency, r.reversal_kind, r.amount, r.purchased_at,
       COALESCE((SELECT sum(abs(x.owed)) FROM billing.balance_transactions x
        WHERE x.merchant_id = r.merchant_id AND x.customer_id = r.customer_id AND x.currency = r.currency
          AND x.source = 'usage_payment:' || r.refunded_payment_id::text AND split_part(x.source_id, ':', 1) = r.id::text), 0)::bigint
FROM hit JOIN billing.payments r ON r.merchant_id = $1 AND r.refunded_payment_id = hit.id
WHERE r.reversal_kind IS NOT NULL AND r.status = 'succeeded' AND r.deleted_at IS NULL AND r.amount <> 0
ORDER BY r.refunded_payment_id, r.created_at, r.id`

	// revenueLotsSQL: the lots with money (bought, or usage given back in a
	// currency) open at $2, with their movements before $3.
	revenueLotsSQL = `SELECT lot.id, lot.paid_amount, COALESCE(lot.paid_currency, lot.unit), lot.units, lot.source, COALESCE('prod_' || lot.product_id::text, ''), x.amount, x.occurred_at
FROM billing.credit_lots lot
JOIN billing.balance_transactions x ON x.merchant_id = lot.merchant_id AND x.lot_id = lot.id AND x.occurred_at < $3
WHERE lot.merchant_id = $1 AND COALESCE(lot.emptied_at, 'infinity'::timestamptz) > $2
  AND (lot.paid_amount IS NOT NULL OR lot.source = 'usage_reversal')
ORDER BY lot.id, x.created_at, x.id`

	// revenueHeldSQL: credit held and usage owed in each currency as each edge
	// passes: today's opened balances less what moved from the edge on. Usage owed
	// is dated as it accrued (its owed items), as revenue reads it; the other
	// movements as they happened.
	revenueHeldSQL = `SELECT e.edge, b.currency, (b.amount - COALESCE(f.amount, 0))::bigint, (b.owed - COALESCE(f.owed, 0) - COALESCE(o.owed, 0))::bigint
FROM unnest($2::timestamptz[]) AS e(edge)
CROSS JOIN (SELECT currency, sum(balance)::bigint AS amount, sum(owed)::bigint AS owed FROM billing.money_accounts
    WHERE merchant_id = $1 AND balance_opened_at IS NOT NULL GROUP BY currency) b
LEFT JOIN LATERAL (SELECT sum(x.amount)::bigint AS amount, sum(x.owed) FILTER (WHERE x.type <> 'owed_accrual' OR x.owed < 0)::bigint AS owed
    FROM billing.balance_transactions x
    WHERE x.merchant_id = $1 AND x.occurred_at >= e.edge AND x.currency = b.currency) f ON true
LEFT JOIN LATERAL (SELECT sum(o.amount)::bigint AS owed FROM billing.owed_items o
    WHERE o.merchant_id = $1 AND o.accrued_at >= e.edge AND o.currency = b.currency AND o.source_type = 'owed_accrual') o ON true`
)

// revenueRead is what one plan reads of revenue.
type revenueRead struct {
	plan     *Plan
	merchant uuid.UUID
	loc      *time.Location
	now      time.Time
	// recognized, scheduled and balance are the plan's leaves of each.
	recognized, scheduled, balance *Measure
	edges                          []time.Time
	// labels, when set, name each edge's balance in place of the plan's
	// buckets.
	labels []time.Time
}

func newRevenueRead(plan *Plan, merchant uuid.UUID) *revenueRead {
	r := &revenueRead{plan: plan, merchant: merchant, loc: plan.zone(), now: plan.AsOf}
	if r.now.IsZero() {
		r.now = plan.To
	}
	for _, m := range plan.Measures {
		for _, l := range m.components() {
			switch l.Family {
			case FamRevenue:
				r.recognized = l
			case FamRunoff:
				r.scheduled = l
			case FamBalances:
				r.balance = l
				r.edges = snapshotEdges(plan, []*Measure{l})
			}
		}
	}
	return r
}

func (r *revenueRead) active() bool {
	return r.recognized != nil || r.scheduled != nil || r.balance != nil
}

// wants reports whether the plan reads a balance account.
func (r *revenueRead) wants(account string) bool {
	if r.balance == nil {
		return false
	}
	allowed, filtered := r.plan.Filters["account"]
	return !filtered || slices.Contains(allowed, account)
}

// bills reports whether the plan reads the bills' lines.
func (r *revenueRead) bills() bool {
	return r.recognized != nil || r.scheduled != nil || r.wants("deferred_revenue")
}

// lower is the earliest instant a line read must still be earning at: the
// range's start, or the clock when the range is ahead of it.
func (r *revenueRead) lower() time.Time {
	lower := r.plan.From
	if r.now.Before(lower) {
		lower = r.now
	}
	for _, e := range r.edges {
		if e.Before(lower) {
			lower = e
		}
	}
	return lower
}

func (r *revenueRead) scopeArgs() []any {
	return []any{r.merchant, r.lower(), r.plan.From, r.plan.To}
}

// statements are the loaders the plan runs, for Statements and Explain.
func (r *revenueRead) statements() []stmt {
	if !r.active() {
		return nil
	}
	var out []stmt
	add := func(fam Family, sql string, args ...any) {
		out = append(out, stmt{family: fam, sql: sql, args: args, loader: true})
	}
	fam := FamRevenue
	switch {
	case r.recognized != nil:
	case r.scheduled != nil:
		fam = FamRunoff
	default:
		fam = FamBalances
	}
	if r.bills() {
		for _, sql := range []string{revenueLinesSQL, revenuePaymentsSQL, revenueCreditSQL, revenueUnitSQL, revenueNonCashSQL} {
			add(fam, sql, r.scopeArgs()...)
		}
	}
	if r.recognized != nil {
		add(FamRevenue, revenueMovesSQL, r.merchant, r.plan.From, r.plan.To)
		add(FamRevenue, revenueOwedSQL, r.merchant, r.plan.From, r.plan.To)
		add(FamRevenue, revenueUsageReversalsSQL, r.merchant, r.plan.From, r.plan.To)
	}
	if r.wants("deferred_revenue_credit") && len(r.edges) > 0 {
		add(FamBalances, revenueLotsSQL, r.merchant, r.edges[0], r.edges[len(r.edges)-1])
	}
	if (r.wants("usage_receivable") || r.wants("customer_units")) && len(r.edges) > 0 {
		add(FamBalances, revenueHeldSQL, r.merchant, r.edges)
	}
	return out
}

// bucket is where an instant's figure lands, and whether the range holds it.
func (r *revenueRead) bucket(at time.Time) (time.Time, bool) {
	if at.Before(r.plan.From) || !at.Before(r.plan.To) {
		return time.Time{}, false
	}
	if !r.plan.HasTime {
		return time.Time{}, true
	}
	return calendarutil.BucketStart(at, r.plan.Grain, r.loc), true
}

// add folds an amount of leaf into its group, unless the plan's filters
// refuse its dimensions.
func (r *revenueRead) add(groups map[string]*group, leaf *Measure, bucket time.Time, values map[string]string, amount int64) {
	if leaf == nil || amount == 0 {
		return
	}
	dims, ok := usageDimsOf(r.plan, values)
	if !ok {
		return
	}
	g := ensureGroup(groups, bucket, dims)
	v := g.vals[leaf.Name]
	v.n += amount
	g.vals[leaf.Name] = v
}

// recognize folds a posting into recognized_revenue.
func (r *revenueRead) recognize(groups map[string]*group, currency, product string, p revenue.Posting) {
	if b, ok := r.bucket(p.At); ok {
		r.add(groups, r.recognized, b, map[string]string{"currency": currency, "account": string(p.Account), "product_id": product}, p.Amount)
	}
}

// edgeLabel is the bucket an edge's balance is reported under.
func (r *revenueRead) edgeLabel(i int) time.Time {
	if r.labels != nil {
		return r.labels[i]
	}
	if !r.plan.HasTime {
		return time.Time{}
	}
	return r.plan.Buckets[i]
}

// runRevenue loads what the plan reads of revenue in the read transaction
// and folds it into groups.
func (s *Service) runRevenue(ctx context.Context, tx pgx.Tx, plan *Plan, merchant uuid.UUID, groups map[string]*group) error {
	r := newRevenueRead(plan, merchant)
	if !r.active() {
		return nil
	}
	if r.bills() {
		lines, err := loadRevenueLines(ctx, tx, r)
		if err != nil {
			return err
		}
		r.foldLines(groups, lines)
	}
	if r.recognized != nil {
		if err := r.foldMoves(ctx, tx, groups); err != nil {
			return err
		}
	}
	if r.wants("deferred_revenue_credit") && len(r.edges) > 0 {
		if err := r.foldLots(ctx, tx, groups); err != nil {
			return err
		}
	}
	if (r.wants("usage_receivable") || r.wants("customer_units")) && len(r.edges) > 0 {
		if err := r.foldHeld(ctx, tx, groups); err != nil {
			return err
		}
	}
	return nil
}

// revenueLine is one line's revenue with what it is read by.
type revenueLine struct {
	currency, product string
	line              revenue.Line
	// postings are the line's own; bill are its bill's outside any line
	// (non-cash settlement, a credit lot's consumed share), read once.
	bill []revenue.Posting
}

// foldLines folds each line's recognitions, its deferral at each edge and
// what it will still recognise.
func (r *revenueRead) foldLines(groups map[string]*group, lines []revenueLine) {
	far := r.plan.To
	for _, e := range r.edges {
		if e.After(far) {
			far = e
		}
	}
	for _, l := range lines {
		for _, p := range l.bill {
			r.recognize(groups, l.currency, l.product, p)
		}
		if l.line.Moves == nil {
			continue
		}
		posted := l.line.Postings(r.loc, far, r.now)
		if r.recognized != nil {
			for _, p := range posted {
				r.recognize(groups, l.currency, l.product, p)
			}
		}
		if r.scheduled != nil {
			// What the clock has yet to reach: every posting less those it
			// has, if nothing reverses the line.
			scheduled := func(ps []revenue.Posting, sign int64) {
				for _, p := range ps {
					if b, ok := r.bucket(p.At); ok {
						r.add(groups, r.scheduled, b, map[string]string{"currency": l.currency, "account": string(p.Account), "product_id": l.product}, sign*p.Amount)
					}
				}
			}
			scheduled(l.line.Postings(r.loc, r.plan.To, endOfTime), 1)
			scheduled(posted, -1)
		}
		if r.wants("deferred_revenue") {
			for i, e := range r.edges {
				var rec int64
				for _, p := range posted {
					if p.At.Before(e) {
						rec += p.Amount
					}
				}
				if net := l.line.Net(e); net != 0 {
					r.add(groups, r.balance, r.edgeLabel(i), map[string]string{"currency": l.currency, "account": "deferred_revenue", "product_id": l.product}, net-rec)
				}
			}
		}
	}
}

// endOfTime is a clock past every service.
var endOfTime = time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC)

// lotMoney is what a lot's units are worth as remaining goes from before to
// after: at its rate if bought, at face for usage given back in a currency,
// nothing for a gift.
func lotMoney(paid *int64, units int64, source, currency string, before, after int64) int64 {
	switch {
	case paid != nil:
		return revenue.Worth(*paid, units, before) - revenue.Worth(*paid, units, after)
	case source == "usage_reversal" && !unit.IsUnitCode(currency):
		return before - after
	}
	return 0
}

// foldMoves folds the money of balance movements dated in the range: a
// lot's spend outside an invoice is usage revenue at the lot's rate, a lapse
// or a withdrawal from a lot other than the reversed purchase's own is
// breakage, usage given back and owed written off are adjustments, and owed
// repaid from a lot below its face is a discount; usage owed is revenue as it
// accrued; a usage payment's refund is contra, its chargeback's loss beyond
// the owed it reopened too, given back when its dispute is won.
func (r *revenueRead) foldMoves(ctx context.Context, tx pgx.Tx, groups map[string]*group) error {
	rows, err := tx.Query(ctx, revenueMovesSQL, r.merchant, r.plan.From, r.plan.To)
	if err != nil {
		return err
	}
	type move struct {
		typ, currency   string
		amount, owed    int64
		at              time.Time
		intoInvoice     bool
		paid            *int64
		lotCurrency     *string
		units           *int64
		source, product string
		before          int64
		ownRefund       bool
	}
	var moves []move
	for rows.Next() {
		var m move
		if err := rows.Scan(&m.typ, &m.currency, &m.amount, &m.owed, &m.at, &m.intoInvoice, &m.paid, &m.lotCurrency, &m.units, &m.source, &m.product, &m.before, &m.ownRefund); err != nil {
			rows.Close()
			return err
		}
		moves = append(moves, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	post := func(currency, product string, at time.Time, account revenue.Account, amount int64) {
		r.recognize(groups, currency, product, revenue.Posting{At: at, Account: account, Amount: amount})
	}
	for _, m := range moves {
		money := int64(0)
		currency := m.currency
		if m.units != nil {
			currency = *m.lotCurrency
			money = lotMoney(m.paid, *m.units, m.source, currency, m.before, m.before+m.amount)
		}
		if unit.IsUnitCode(currency) {
			continue
		}
		switch {
		case m.typ == "spend" && m.amount < 0 && !m.intoInvoice:
			post(currency, m.product, m.at, revenue.UsageRevenue, money)
		case m.typ == "spend" && m.amount > 0:
			// Usage given back: the revenue taken back, as a lot at face.
			post(currency, m.product, m.at, revenue.RevenueAdjustments, -m.amount)
		case m.typ == "expire", m.typ == "refund" && !m.ownRefund:
			post(currency, m.product, m.at, revenue.BreakageRevenue, money)
		case m.typ == "owed_repayment":
			// Owed accrued at face; a lot worth less paid it at a discount,
			// one worth more brings the rest as usage.
			if face := -m.amount; money < face {
				post(currency, m.product, m.at, revenue.RevenueAdjustments, money-face)
			} else {
				post(currency, m.product, m.at, revenue.UsageRevenue, money-face)
			}
		case m.typ == "owed_writeoff", m.typ == "owed_accrual" && m.owed < 0:
			post(currency, "", m.at, revenue.RevenueAdjustments, m.owed)
		}
	}

	owedRows, err := tx.Query(ctx, revenueOwedSQL, r.merchant, r.plan.From, r.plan.To)
	if err != nil {
		return err
	}
	for owedRows.Next() {
		var currency string
		var at time.Time
		var amount int64
		if err := owedRows.Scan(&currency, &at, &amount); err != nil {
			owedRows.Close()
			return err
		}
		post(currency, "", at, revenue.UsageRevenue, amount)
	}
	owedRows.Close()
	if err := owedRows.Err(); err != nil {
		return err
	}

	revRows, err := tx.Query(ctx, revenueUsageReversalsSQL, r.merchant, r.plan.From, r.plan.To)
	if err != nil {
		return err
	}
	defer revRows.Close()
	var payment uuid.UUID
	var lost int64
	for revRows.Next() {
		var original uuid.UUID
		var currency, kind string
		var amount, owed int64
		var at time.Time
		if err := revRows.Scan(&original, &currency, &kind, &amount, &at, &owed); err != nil {
			return err
		}
		if original != payment {
			payment, lost = original, 0
		}
		switch {
		case kind == "refund" && amount < 0:
			post(currency, "", at, revenue.Refunds, amount)
		case kind == "chargeback" && amount < 0:
			loss := -amount - owed
			lost += loss
			post(currency, "", at, revenue.Chargebacks, -loss)
		case kind == "dispute_reversal" && amount > 0:
			back := min(amount-owed, lost)
			lost -= back
			post(currency, "", at, revenue.Chargebacks, back)
		}
	}
	return revRows.Err()
}

// foldLots folds the money of the open lots at each edge: deferred revenue
// for credit, each lot at its rate.
func (r *revenueRead) foldLots(ctx context.Context, tx pgx.Tx, groups map[string]*group) error {
	rows, err := tx.Query(ctx, revenueLotsSQL, r.merchant, r.edges[0], r.edges[len(r.edges)-1])
	if err != nil {
		return err
	}
	defer rows.Close()
	type lot struct {
		paid            *int64
		currency        string
		units           int64
		source, product string
		moves           []revenue.Posting
	}
	var lots []*lot
	var cur uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var l lot
		var amount int64
		var at time.Time
		if err := rows.Scan(&id, &l.paid, &l.currency, &l.units, &l.source, &l.product, &amount, &at); err != nil {
			return err
		}
		if len(lots) == 0 || id != cur {
			cur = id
			lots = append(lots, &lot{paid: l.paid, currency: l.currency, units: l.units, source: l.source, product: l.product})
		}
		last := lots[len(lots)-1]
		last.moves = append(last.moves, revenue.Posting{At: at, Amount: amount})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range lots {
		if unit.IsUnitCode(l.currency) {
			continue
		}
		for i, e := range r.edges {
			var remaining int64
			for _, m := range l.moves {
				if m.At.Before(e) {
					remaining += m.Amount
				}
			}
			worth := lotMoney(l.paid, l.units, l.source, l.currency, remaining, 0)
			r.add(groups, r.balance, r.edgeLabel(i), map[string]string{"currency": l.currency, "account": "deferred_revenue_credit", "product_id": l.product}, worth)
		}
	}
	return nil
}

// foldHeld folds the credit held per unit and the usage owed at each edge.
func (r *revenueRead) foldHeld(ctx context.Context, tx pgx.Tx, groups map[string]*group) error {
	rows, err := tx.Query(ctx, revenueHeldSQL, r.merchant, r.edges)
	if err != nil {
		return err
	}
	defer rows.Close()
	index := make(map[int64]int, len(r.edges))
	for i, e := range r.edges {
		index[e.UnixMicro()] = i
	}
	for rows.Next() {
		var edge time.Time
		var currency string
		var amount, owed int64
		if err := rows.Scan(&edge, &currency, &amount, &owed); err != nil {
			return err
		}
		i := index[edge.UnixMicro()]
		r.add(groups, r.balance, r.edgeLabel(i), map[string]string{"currency": currency, "account": "customer_units"}, amount)
		if !unit.IsUnitCode(currency) {
			r.add(groups, r.balance, r.edgeLabel(i), map[string]string{"currency": currency, "account": "usage_receivable"}, owed)
		}
	}
	return rows.Err()
}

// loadRevenueLines reads the bills in scope and applies each: a bill's lines
// with the money its payments and reversals moved, and a bill priced in a
// merchant's unit, the lots' money its spends paid, per currency.
func loadRevenueLines(ctx context.Context, tx pgx.Tx, r *revenueRead) ([]revenueLine, error) {
	args := r.scopeArgs()
	type lineRow struct {
		id                uuid.UUID
		amount            int64
		product           string
		starts, ends      *time.Time
		ended             *time.Time
		months            int32
		recurring, credit bool
		skip              bool
	}
	type billRow struct {
		currency  string
		completed time.Time
		lines     []lineRow
	}
	bills := map[uuid.UUID]*billRow{}
	var order []uuid.UUID
	rows, err := tx.Query(ctx, revenueLinesSQL, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id uuid.UUID
		var b billRow
		var l lineRow
		if err := rows.Scan(&id, &b.currency, &b.completed, &l.id, &l.amount, &l.product, &l.starts, &l.ends, &l.ended, &l.months, &l.recurring, &l.credit, &l.skip); err != nil {
			rows.Close()
			return nil, err
		}
		if bills[id] == nil {
			bills[id] = &billRow{currency: b.currency, completed: b.completed}
			order = append(order, id)
		}
		bills[id].lines = append(bills[id].lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(order) == 0 {
		return nil, nil
	}

	type paymentRow struct {
		id                           uuid.UUID
		amount                       int64
		at, recorded                 time.Time
		kind                         string
		reverses                     string
		refunded                     *uuid.UUID
		own, receipt, settledReverse bool
	}
	payments := map[uuid.UUID][]paymentRow{}
	rows, err = tx.Query(ctx, revenuePaymentsSQL, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var invoice uuid.UUID
		var p paymentRow
		if err := rows.Scan(&invoice, &p.id, &p.amount, &p.at, &p.recorded, &p.kind, &p.refunded, &p.reverses, &p.own, &p.receipt, &p.settledReverse); err != nil {
			rows.Close()
			return nil, err
		}
		payments[invoice] = append(payments[invoice], p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// The credit each payment bought, and what each reversal's adjustment
	// released of it.
	credit, released := map[uuid.UUID]int64{}, map[uuid.UUID]int64{}
	rows, err = tx.Query(ctx, revenueCreditSQL, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var payment uuid.UUID
		var paid, units int64
		var reversal *uuid.UUID
		var amount, before *int64
		if err := rows.Scan(&payment, &paid, &units, &reversal, &amount, &before); err != nil {
			rows.Close()
			return nil, err
		}
		credit[payment] = paid
		if reversal != nil && amount != nil && before != nil {
			released[*reversal] += revenue.Worth(paid, units, *before) - revenue.Worth(paid, units, *before+*amount)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	type spend struct {
		line     string
		currency string
		at       time.Time
		money    int64
	}
	spends := map[uuid.UUID][]spend{}
	rows, err = tx.Query(ctx, revenueUnitSQL, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var invoice uuid.UUID
		var s spend
		var amount, units, before int64
		var paid *int64
		var source string
		if err := rows.Scan(&invoice, &s.line, &amount, &s.at, &paid, &s.currency, &units, &source, &before); err != nil {
			rows.Close()
			return nil, err
		}
		if s.money = lotMoney(paid, units, source, s.currency, before, before+amount); s.money > 0 && !unit.IsUnitCode(s.currency) {
			spends[invoice] = append(spends[invoice], s)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	nonCash := map[uuid.UUID]int64{}
	rows, err = tx.Query(ctx, revenueNonCashSQL, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var invoice uuid.UUID
		var amount int64
		if err := rows.Scan(&invoice, &amount); err != nil {
			rows.Close()
			return nil, err
		}
		nonCash[invoice] = amount
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []revenueLine
	for _, id := range order {
		b := bills[id]
		line := func(l lineRow, paid time.Time, moves []revenue.Move) revenue.Line {
			account := revenue.OneTimeRevenue
			if l.recurring {
				account = revenue.SubscriptionRevenue
			}
			svc := revenue.Service{Starts: paid, Ends: paid}
			if l.starts != nil && l.ends != nil && l.ends.After(*l.starts) {
				svc = revenue.Service{Starts: *l.starts, Ends: *l.ends, Months: int(l.months)}
			}
			return revenue.Line{Account: account, Service: svc, Ended: l.ended, Paid: paid, Moves: moves}
		}
		if unit.IsUnitCode(b.currency) {
			// Each line's money is its spends', per currency the lots were
			// paid in, from its completion.
			paid := b.completed.UTC().Truncate(time.Microsecond)
			for _, l := range b.lines {
				if l.starts == nil {
					continue
				}
				byCurrency := map[string][]revenue.Move{}
				var currencies []string
				for _, s := range spends[id] {
					if s.line != l.id.String() {
						continue
					}
					at := s.at
					if at.Before(paid) {
						at = paid
					}
					if byCurrency[s.currency] == nil {
						currencies = append(currencies, s.currency)
					}
					byCurrency[s.currency] = append(byCurrency[s.currency], revenue.Move{At: at, Amount: s.money})
				}
				for _, c := range currencies {
					out = append(out, revenueLine{currency: c, product: l.product, line: line(l, paid, byCurrency[c])})
				}
			}
			continue
		}
		if _, ok := unit.Lookup(b.currency); !ok {
			continue
		}
		bill := revenue.Bill{Completed: b.completed, NonCash: nonCash[id]}
		for _, l := range b.lines {
			// A line that sells no service takes nothing; a provider's discount
			// line still reduces the others.
			bill.Lines = append(bill.Lines, revenue.BillLine{Amount: l.amount, Credit: l.credit, Skip: l.skip || l.starts == nil && l.amount > 0})
		}
		receipts := map[uuid.UUID]int{}
		ps := payments[id]
		slices.SortStableFunc(ps, func(x, y paymentRow) int {
			if x.own != y.own {
				if x.own {
					return -1
				}
				return 1
			}
			if c := x.at.Compare(y.at); c != 0 {
				return c
			}
			return strings.Compare(x.id.String(), y.id.String())
		})
		for _, p := range ps {
			if p.receipt {
				receipts[p.id] = len(bill.Payments)
				bill.Payments = append(bill.Payments, revenue.Payment{ID: p.id.String(), At: p.at, Amount: p.amount, Credit: credit[p.id]})
			}
		}
		for _, p := range ps {
			if !p.settledReverse || p.refunded == nil {
				continue
			}
			i, ok := receipts[*p.refunded]
			if !ok {
				continue
			}
			amount := p.amount
			if amount < 0 {
				amount = -amount
			}
			bill.Payments[i].Reversals = append(bill.Payments[i].Reversals, revenue.Reversal{ID: p.id.String(), Kind: revenue.ReversalKind(p.kind),
				At: p.at.UTC().Truncate(time.Microsecond), Recorded: p.recorded, Amount: amount, Reverses: p.reverses, Released: released[p.id]})
		}
		applied := bill.Apply()
		if len(applied.Postings) > 0 {
			out = append(out, revenueLine{currency: b.currency, bill: applied.Postings})
		}
		for i, l := range b.lines {
			rl := revenueLine{currency: b.currency, product: l.product}
			if applied.Lines[i] != nil && l.starts != nil {
				rl.line = line(l, applied.Paid, applied.Lines[i])
			}
			if i < len(applied.NonCash) && applied.NonCash[i] > 0 {
				rl.bill = []revenue.Posting{{At: applied.Paid, Account: revenue.RevenueAdjustments, Amount: -applied.NonCash[i]}}
			}
			if rl.line.Moves != nil || rl.bill != nil {
				out = append(out, rl)
			}
		}
	}
	return out, nil
}
