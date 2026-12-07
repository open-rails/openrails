package metrics

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// Revenue, deferred revenue and credit balances are computed on read from
// the billing record (internal/modules/ledger): paid invoice lines with
// their service periods and the payments and reversals that fund them, wallet
// grants with their wallet transactions, and usage invoices with what pays
// them. The loaders read by index for the range: lines still earning after it
// starts, and invoices with a payment or reversal in it; grants open at its
// first edge; transactions, usage lines and settlements dated in it.

// incomeAccounts are recognized_revenue's: revenue adds, contra revenue
// subtracts.
var incomeAccounts = func() []string {
	out := make([]string, len(ledger.Accounts))
	for i, a := range ledger.Accounts {
		out[i] = string(a)
	}
	return out
}()

// balanceAccounts are balance's: paid service not yet delivered, prepaid
// credit in money, usage owed, and credit held per unit at face.
var balanceAccounts = []string{"deferred_revenue", "deferred_revenue_credit", "usage_receivable", "customer_units"}

// paymentAccounts are the revenue accounts a payment's bill funds, as cash
// and payments split by account.
var paymentAccounts = []string{string(ledger.SubscriptionRevenue), string(ledger.OneTimeRevenue), string(ledger.UsageRevenue)}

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
// invoice's or a bill of credit lines only is usage revenue (a grant's money is
// recognised as it is spent or lapses), a subscription's subscription
// revenue, any other one-time revenue.
const paymentAccount = `CASE WHEN EXISTS (SELECT 1 FROM billing.invoices ui WHERE ui.merchant_id = p.merchant_id AND ui.id = p.invoice_id AND ui.origin = 'usage')
		OR (SELECT bool_and(cl.credit_grant IS NOT NULL) FROM billing.invoice_lines cl WHERE cl.merchant_id = p.merchant_id AND cl.invoice_id = p.invoice_id)
		THEN 'usage_revenue'
	WHEN p.subscription_id IS NOT NULL THEN 'subscription_revenue'
	ELSE 'one_time_revenue' END`

// revenueScope is the invoices a range's revenue reads: those with a line
// still earning from $2 (the earliest instant read), and those with a payment
// or reversal dated in [$3, $4).
const revenueScope = `WITH scope AS (
    SELECT l.invoice_id FROM billing.invoice_lines l
    WHERE l.merchant_id = $1 AND l.service_starts_at IS NOT NULL AND l.service_ends_at >= $2
    UNION
    SELECT p.invoice_id FROM billing.payments p
    WHERE p.merchant_id = $1 AND p.occurred_at >= $3 AND p.occurred_at < $4
), bills AS (
    SELECT i.* FROM scope s JOIN billing.invoices i ON i.merchant_id = $1 AND i.id = s.invoice_id
    WHERE i.status = 'paid' AND i.completed_at IS NOT NULL AND i.origin <> 'usage' AND i.total > 0
)
`

// The loaders, each a self-contained statement.
const (
	// revenueLinesSQL: each bill's lines in position order, with what they
	// sell.
	revenueLinesSQL = revenueScope + `SELECT b.id, b.currency, b.completed_at, l.id, (l.amount - l.discount_amount - l.tax_inclusive_amount), COALESCE('prod_' || l.product_id::text, ''),
       l.service_starts_at, l.service_ends_at, l.service_ended_at, COALESCE(l.billing_interval_months, 0),
       (l.billing_interval_hours IS NOT NULL OR l.billing_interval_months IS NOT NULL OR b.period_starts_at IS NOT NULL),
       (COALESCE(jsonb_typeof(l.credit_grant), 'null') <> 'null' OR COALESCE(jsonb_typeof(pr.credit_grant), 'null') <> 'null'),
       ((l.amount - l.discount_amount - l.tax_inclusive_amount) > 0 AND l.source IS NOT DISTINCT FROM 'provider_adjustment')
FROM bills b
JOIN billing.invoice_lines l ON l.merchant_id = b.merchant_id AND l.invoice_id = b.id
LEFT JOIN billing.products pr ON pr.merchant_id = l.merchant_id AND pr.id = l.product_id
ORDER BY b.id, l.position`

	// revenuePaymentsSQL: the payments that brought each bill money (its own
	// first, then by when taken) and their settled reversals.
	revenuePaymentsSQL = revenueScope + `SELECT p.invoice_id, p.id, p.amount, p.occurred_at, p.created_at, COALESCE(p.reversal_kind, ''), p.refunded_payment_id,
       COALESCE(p.metadata ->> 'reverses_payment_id', ''), COALESCE(b.payment_id = p.id, false),
       (p.amount > 0 AND p.reversal_kind IS NULL),
       (p.refunded_payment_id IS NOT NULL AND p.reversal_kind IS NOT NULL AND p.status = 'succeeded' AND p.amount <> 0)
FROM bills b
JOIN billing.payments p ON p.merchant_id = b.merchant_id AND p.invoice_id = b.id
WHERE p.deleted_at IS NULL
ORDER BY p.occurred_at, p.id`

	// revenueCreditSQL: the wallet grant each payment bought, and the money of
	// the units each reversal's adjustment withdrew from it.
	revenueCreditSQL = revenueScope + `SELECT g.payment_id, g.paid_amount, g.amount, x.payment_id, x.amount,
       (SELECT COALESCE(sum(y.amount), 0) FROM billing.wallet_transactions y
        WHERE y.merchant_id = x.merchant_id AND y.grant_id = x.grant_id AND (y.created_at, y.id) < (x.created_at, x.id))::bigint
FROM bills b
JOIN billing.payments p ON p.merchant_id = b.merchant_id AND p.invoice_id = b.id
JOIN billing.wallet_grants g ON g.merchant_id = p.merchant_id AND g.payment_id = p.id AND g.funding_source IN ('purchase', 'recurring')
LEFT JOIN LATERAL (
    SELECT x.merchant_id, x.grant_id, x.payment_id, x.amount, x.created_at, x.id FROM billing.wallet_transactions x
    JOIN billing.payments r ON r.merchant_id = x.merchant_id AND r.id = x.payment_id
    WHERE x.merchant_id = g.merchant_id AND x.grant_id = g.id AND x.type = 'refund' AND r.refunded_payment_id = g.payment_id
) x ON true`

	// revenueUnitSQL: the grants' money each line priced in a merchant's unit
	// was paid with, by spend.
	revenueUnitSQL = revenueScope + `SELECT x.invoice_id, x.source_id, x.amount, x.occurred_at, ` + grantPaid + `, COALESCE(g.paid_currency, g.currency), g.amount, g.source,
       (SELECT COALESCE(sum(y.amount), 0) FROM billing.wallet_transactions y
        WHERE y.merchant_id = x.merchant_id AND y.grant_id = x.grant_id AND (y.created_at, y.id) < (x.created_at, x.id))::bigint
FROM bills b
JOIN billing.wallet_transactions x ON x.merchant_id = b.merchant_id AND x.invoice_id = b.id AND x.type = 'spend' AND x.amount < 0 AND x.source = 'order_line'
JOIN billing.wallet_grants g ON g.merchant_id = x.merchant_id AND g.id = x.grant_id
` + grantOrigin + `
ORDER BY x.created_at, x.id`

	// revenueNonCashSQL: what each provider bill settled without money: its
	// total less its receipts. A provider bill keys its invoice or binds it to
	// its PSP; any other bill is funded by its money alone.
	revenueNonCashSQL = revenueScope + `SELECT b.id, b.total - COALESCE(c.captured, 0)
FROM bills b
LEFT JOIN LATERAL (SELECT sum(p.amount)::bigint AS captured FROM billing.payments p
    WHERE p.merchant_id = b.merchant_id AND p.invoice_id = b.id AND p.reversal_kind IS NULL AND p.amount > 0
      AND p.deleted_at IS NULL) c ON true
WHERE (b.source_kind IS NOT NULL OR (b.psp_id IS NOT NULL AND b.collection_owner <> 'engine')) AND b.total > COALESCE(c.captured, 0)`

	// grantPaid is what a grant g's units were paid, its origin o joined
	// (grantOrigin): usage given back is worth what the grant its credit
	// first came from was, at face when no draw explains it.
	grantPaid = `CASE WHEN g.source <> 'usage_reversal' THEN g.paid_amount WHEN o.id IS NULL THEN g.amount
       ELSE (o.paid_amount::numeric * g.amount / o.amount)::bigint END`
	grantOrigin = `LEFT JOIN billing.wallet_grants o ON o.merchant_id = g.merchant_id AND o.source <> 'usage_reversal'
    AND o.id = CASE WHEN g.source = 'usage_reversal' THEN COALESCE(NULLIF(split_part(g.source_id, ':', 3), ''), NULLIF(split_part(g.source_id, ':', 2), ''))::uuid END`

	// revenueMovesSQL: the wallet movements that happened in [$2, $3), with
	// the grant each names, whether it pays a bill (an invoice not of usage),
	// and the usage invoice it pays and whether a posting drew it there.
	revenueMovesSQL = `SELECT x.type, x.currency, x.amount, x.occurred_at, COALESCE(xi.origin <> 'usage', false),
       COALESCE(xi.origin = 'usage', false), x.operation = 'usage_posting',
       ` + grantPaid + `, COALESCE(g.paid_currency, g.currency), g.amount, g.source, COALESCE('prod_' || g.product_id::text, ''),
       COALESCE((SELECT sum(y.amount) FROM billing.wallet_transactions y
        WHERE y.merchant_id = x.merchant_id AND y.grant_id = x.grant_id AND (y.created_at, y.id) < (x.created_at, x.id)), 0)::bigint
FROM billing.wallet_transactions x
LEFT JOIN billing.invoices xi ON xi.merchant_id = x.merchant_id AND xi.id = x.invoice_id
JOIN billing.wallet_grants g ON g.merchant_id = x.merchant_id AND g.id = x.grant_id
` + grantOrigin + `
WHERE x.merchant_id = $1 AND x.occurred_at >= $2 AND x.occurred_at < $3`

	// usageLineAt is when what a write added to a usage invoice line (p, a
	// usage_line_postings row) accrued: by its line's period end, never after
	// the write, nor before its invoice's period; a line without a period
	// when billed. Each write's part dates on its own.
	usageLineAt = `GREATEST(LEAST(COALESCE(l.period_ends_at - interval '1 microsecond', p.posted_at), p.posted_at), i.period_starts_at)`

	// revenueUsageLinesSQL: the usage invoices' lines that accrued in
	// [$2, $3), at face: usage billed. A chargeback line is debt owed again,
	// no new revenue; an earlier release's line of units bought on account
	// (units:<unit>) is the grant those units are, revenue as they are spent;
	// a price drop's lines only move a fall the falling lines already took
	// off revenue.
	revenueUsageLinesSQL = `SELECT i.currency, p.amount, ` + usageLineAt + `
FROM billing.usage_line_postings p
JOIN billing.invoice_lines l ON l.merchant_id = p.merchant_id AND l.id = p.line_id
JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id AND i.origin = 'usage'
WHERE p.merchant_id = $1 AND p.posted_at >= $2 AND l.source IS DISTINCT FROM 'chargeback' AND COALESCE(l.source, '') NOT LIKE 'units:%'
  AND l.source IS DISTINCT FROM 'price_drop' AND p.amount <> 0
  AND ` + usageLineAt + ` >= $2 AND ` + usageLineAt + ` < $3`

	// revenueUsageVoidsSQL: what the usage invoices voided in [$2, $3) still
	// had due: written off, but a reopened debt a won dispute voided as it
	// resolved (the dispute's receivable_change carries it).
	revenueUsageVoidsSQL = `SELECT i.currency, i.total - i.amount_paid - i.credited_amount, i.voided_at
FROM billing.invoices i
WHERE i.merchant_id = $1 AND i.origin = 'usage' AND i.status = 'void' AND i.total > i.amount_paid + i.credited_amount
  AND i.voided_at >= $2 AND i.voided_at < $3
  AND NOT EXISTS (SELECT 1 FROM billing.payments d WHERE d.merchant_id = i.merchant_id AND d.reversal_kind = 'dispute_reversal'
    AND d.receivable_change < 0 AND d.receivable_change_at = i.voided_at AND d.metadata ->> 'reverses_payment_id' = i.reopens_payment_id::text)`

	// reversalAt dates a usage payment's reversal r: when it occurred, but a
	// won dispute when it was resolved (its receivable_change written), if
	// later: one awaiting its reopened debt's collection posts nothing yet.
	reversalAt = `CASE WHEN r.reversal_kind = 'dispute_reversal' THEN GREATEST(r.occurred_at, r.receivable_change_at) ELSE r.occurred_at END`

	// revenueUsageReversalsSQL: the reversals of the usage invoice payments
	// a reversal dated in [$2, $3) reversed, in the order they were stored
	// (at one instant a won dispute follows the chargebacks it may recover),
	// with what each reopened or settled of what is owed.
	revenueUsageReversalsSQL = `WITH hit AS (
    SELECT DISTINCT r.refunded_payment_id AS id FROM billing.payments r
    JOIN billing.invoices i ON i.merchant_id = r.merchant_id AND i.id = r.invoice_id AND i.origin = 'usage'
    WHERE r.merchant_id = $1 AND r.refunded_payment_id IS NOT NULL AND ` + reversalAt + ` >= $2 AND ` + reversalAt + ` < $3
)
SELECT r.refunded_payment_id, r.id, r.currency, r.reversal_kind, r.amount, ` + reversalAt + `, abs(COALESCE(r.receivable_change, 0))::bigint, COALESCE(r.recovery_held, 0)::bigint,
       COALESCE(r.refund_reason, ''), COALESCE(r.metadata ->> 'reverses_payment_id', ''),
       (SELECT COALESCE(sum((o.metadata ->> 'overpayment_excess')::bigint), 0) FROM billing.payments o
        WHERE o.merchant_id = $1 AND o.refund_reason = 'overpayment'
          AND o.metadata ->> 'overpayment_of' = r.id::text AND o.status IS DISTINCT FROM 'failed' AND o.deleted_at IS NULL)::bigint
FROM hit JOIN billing.payments r ON r.merchant_id = $1 AND r.refunded_payment_id = hit.id
WHERE r.reversal_kind IS NOT NULL AND r.status = 'succeeded' AND r.deleted_at IS NULL AND r.amount <> 0
  AND (r.reversal_kind <> 'dispute_reversal' OR r.receivable_change IS NOT NULL)
ORDER BY r.refunded_payment_id, r.created_at, r.reversal_kind = 'dispute_reversal', r.id`

	// revenueGrantsSQL: the grants with money (bought, or usage given back in
	// a currency) open at $2, with their movements before $3.
	revenueGrantsSQL = `SELECT g.id, ` + grantPaid + `, COALESCE(g.paid_currency, g.currency), g.amount, g.source, COALESCE('prod_' || g.product_id::text, ''), x.amount, x.occurred_at
FROM billing.wallet_grants g
JOIN billing.wallet_transactions x ON x.merchant_id = g.merchant_id AND x.grant_id = g.id AND x.occurred_at < $3
` + grantOrigin + `
WHERE g.merchant_id = $1 AND COALESCE(g.emptied_at, 'infinity'::timestamptz) > $2
  AND (g.paid_amount > 0 OR g.source = 'usage_reversal')
ORDER BY g.id, x.created_at, x.id`

	// revenueHeldSQL: credit held in each currency as each edge passes:
	// today's opened wallets less what moved from the edge on.
	revenueHeldSQL = `SELECT e.edge, b.currency, (b.amount - COALESCE(f.amount, 0))::bigint
FROM unnest($2::timestamptz[]) AS e(edge)
CROSS JOIN (SELECT currency, sum(balance)::bigint AS amount FROM billing.wallets
    WHERE merchant_id = $1 AND opened_at IS NOT NULL GROUP BY currency) b
LEFT JOIN LATERAL (SELECT sum(x.amount)::bigint AS amount
    FROM billing.wallet_transactions x
    WHERE x.merchant_id = $1 AND x.occurred_at >= e.edge AND x.currency = b.currency) f ON true`

	// revenueReceivableSQL: what customers owed in each registry currency as
	// each edge passed: what they owe now less what moved it from the edge
	// on: the usage invoices' lines billed (a chargeback's as its reversal
	// reopened it), what the wallet paid of them, what payments and won
	// disputes settled and what voids wrote off. $3 is the first edge.
	revenueReceivableSQL = `WITH moves AS (
    SELECT i.currency, p.amount, ` + usageLineAt + ` AS at
    FROM billing.usage_line_postings p
    JOIN billing.invoice_lines l ON l.merchant_id = p.merchant_id AND l.id = p.line_id
    JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id AND i.origin = 'usage'
    WHERE p.merchant_id = $1 AND p.posted_at >= $3 AND l.source IS DISTINCT FROM 'chargeback'
    UNION ALL
    SELECT x.currency, x.amount, x.occurred_at FROM billing.wallet_transactions x
    JOIN billing.invoices i ON i.merchant_id = x.merchant_id AND i.id = x.invoice_id AND i.origin = 'usage'
    WHERE x.merchant_id = $1 AND x.occurred_at >= $3 AND x.type = 'spend'
    UNION ALL
    SELECT r.currency, r.receivable_change, ` + reversalAt + ` FROM billing.payments r
    WHERE r.merchant_id = $1 AND ` + reversalAt + ` >= $3 AND r.receivable_change IS NOT NULL AND r.receivable_change <> 0
    UNION ALL
    SELECT i.currency, -(i.total - i.amount_paid - i.credited_amount), i.voided_at FROM billing.invoices i
    WHERE i.merchant_id = $1 AND i.voided_at >= $3 AND i.origin = 'usage' AND i.status = 'void' AND i.total > i.amount_paid + i.credited_amount
    AND NOT EXISTS (SELECT 1 FROM billing.payments d WHERE d.merchant_id = i.merchant_id AND d.reversal_kind = 'dispute_reversal'
        AND d.receivable_change < 0 AND d.receivable_change_at = i.voided_at AND d.metadata ->> 'reverses_payment_id' = i.reopens_payment_id::text)
    UNION ALL
    SELECT cn.currency, -cn.applied_to_invoice_amount, cn.issued_at FROM billing.credit_notes cn
    JOIN billing.invoices i ON i.merchant_id = cn.merchant_id AND i.id = cn.invoice_id AND i.origin = 'usage'
    WHERE cn.merchant_id = $1 AND cn.issued_at >= $3 AND cn.applied_to_invoice_amount > 0
)
SELECT e.edge, b.currency, (b.due - COALESCE(sum(m.amount), 0))::bigint
FROM unnest($2::timestamptz[]) AS e(edge)
CROSS JOIN (SELECT currency, sum(amount_due)::bigint AS due FROM billing.receivables WHERE merchant_id = $1 GROUP BY currency) b
LEFT JOIN moves m ON m.currency = b.currency AND m.at >= e.edge
GROUP BY e.edge, b.currency, b.due`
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
		add(FamRevenue, revenueUsageLinesSQL, r.merchant, r.plan.From, r.plan.To)
		add(FamRevenue, revenueUsageVoidsSQL, r.merchant, r.plan.From, r.plan.To)
		add(FamRevenue, revenueUsageReversalsSQL, r.merchant, r.plan.From, r.plan.To)
	}
	if r.wants("deferred_revenue_credit") && len(r.edges) > 0 {
		add(FamBalances, revenueGrantsSQL, r.merchant, r.edges[0], r.edges[len(r.edges)-1])
	}
	if r.wants("customer_units") && len(r.edges) > 0 {
		add(FamBalances, revenueHeldSQL, r.merchant, r.edges)
	}
	if r.wants("usage_receivable") && len(r.edges) > 0 {
		add(FamBalances, revenueReceivableSQL, r.merchant, r.edges, r.edges[0])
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
func (r *revenueRead) recognize(groups map[string]*group, currency, product string, p ledger.Posting) {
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
		if err := r.foldGrants(ctx, tx, groups); err != nil {
			return err
		}
	}
	if r.wants("customer_units") && len(r.edges) > 0 {
		if err := r.foldHeld(ctx, tx, groups); err != nil {
			return err
		}
	}
	if r.wants("usage_receivable") && len(r.edges) > 0 {
		if err := r.foldReceivable(ctx, tx, groups); err != nil {
			return err
		}
	}
	return nil
}

// revenueLine is one line's revenue with what it is read by.
type revenueLine struct {
	currency, product string
	line              ledger.RevenueLine
	// postings are the line's own; bill are its bill's outside any line
	// (non-cash settlement, a wallet grant's consumed share), read once.
	bill []ledger.Posting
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
			scheduled := func(ps []ledger.Posting, sign int64) {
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

// grantMoney is what a grant's units are worth as remaining goes from before to
// after, at its rate (grantPaid: usage given back at its origin's); nothing
// for a gift.
func grantMoney(paid, amount int64, before, after int64) int64 {
	return ledger.Worth(paid, amount, before) - ledger.Worth(paid, amount, after)
}

// foldMoves folds the revenue dated in the range. A usage invoice's lines
// are usage revenue at face as their usage accrued (a period whose price fell
// is an adjustment), and what a void wrote off of one an adjustment too. A
// grant's spend is recognised at the grant's money: one that pays no bill is
// usage revenue; one a posting drew for a usage invoice adjusts that
// invoice's face to the grant's money as usage revenue; one that paid what a
// usage invoice had due is a discount when the grant is worth less than its
// face, usage revenue when worth more. A lapse is breakage; a reversal
// withdraws only its purchase's grant, whose money its cash returns. Usage
// given back is in its invoice's falling lines. A usage payment's refund is
// contra (but an overpayment's, which returns cash no invoice billed), its
// chargeback's loss beyond the debt it reopened too, given back when its
// dispute is won.
func (r *revenueRead) foldMoves(ctx context.Context, tx pgx.Tx, groups map[string]*group) error {
	rows, err := tx.Query(ctx, revenueMovesSQL, r.merchant, r.plan.From, r.plan.To)
	if err != nil {
		return err
	}
	type move struct {
		typ, currency       string
		amount              int64
		at                  time.Time
		paysBill, paysUsage bool
		posted              bool
		paid                int64
		grantCurrency       string
		face                int64
		source, product     string
		before              int64
	}
	var moves []move
	for rows.Next() {
		var m move
		if err := rows.Scan(&m.typ, &m.currency, &m.amount, &m.at, &m.paysBill, &m.paysUsage, &m.posted, &m.paid, &m.grantCurrency, &m.face, &m.source, &m.product, &m.before); err != nil {
			rows.Close()
			return err
		}
		moves = append(moves, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	post := func(currency, product string, at time.Time, account ledger.Account, amount int64) {
		r.recognize(groups, currency, product, ledger.Posting{At: at, Account: account, Amount: amount})
	}
	for _, m := range moves {
		currency := m.grantCurrency
		if unit.IsUnitCode(currency) {
			continue
		}
		money := grantMoney(m.paid, m.face, m.before, m.before+m.amount)
		switch {
		case m.typ == "spend" && m.amount > 0:
			// Usage given back: its falling lines took its face off revenue,
			// and it holds what it is worth (money is less than nothing).
			post(currency, m.product, m.at, ledger.RevenueAdjustments, m.amount+money)
		case m.typ == "spend" && m.paysUsage && m.posted && m.currency != currency:
			// A merchant's unit's invoice is no revenue at face: the grant's
			// money is the usage revenue.
			post(currency, m.product, m.at, ledger.UsageRevenue, money)
		case m.typ == "spend" && m.paysUsage && m.posted:
			post(currency, m.product, m.at, ledger.UsageRevenue, money+m.amount)
		case m.typ == "spend" && m.paysUsage && m.currency != currency:
			post(currency, m.product, m.at, ledger.UsageRevenue, money)
		case m.typ == "spend" && m.paysUsage:
			if face := -m.amount; money < face {
				post(currency, m.product, m.at, ledger.RevenueAdjustments, money-face)
			} else {
				post(currency, m.product, m.at, ledger.UsageRevenue, money-face)
			}
		case m.typ == "spend" && !m.paysBill:
			post(currency, m.product, m.at, ledger.UsageRevenue, money)
		case m.typ == "expire":
			post(currency, m.product, m.at, ledger.BreakageRevenue, money)
		}
	}

	rows, err = tx.Query(ctx, revenueUsageLinesSQL, r.merchant, r.plan.From, r.plan.To)
	if err != nil {
		return err
	}
	for rows.Next() {
		var currency string
		var amount int64
		var at time.Time
		if err := rows.Scan(&currency, &amount, &at); err != nil {
			rows.Close()
			return err
		}
		switch {
		case unit.IsUnitCode(currency):
		case amount > 0:
			post(currency, "", at, ledger.UsageRevenue, amount)
		default:
			post(currency, "", at, ledger.RevenueAdjustments, amount)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = tx.Query(ctx, revenueUsageVoidsSQL, r.merchant, r.plan.From, r.plan.To)
	if err != nil {
		return err
	}
	for rows.Next() {
		var currency string
		var due int64
		var at time.Time
		if err := rows.Scan(&currency, &due, &at); err != nil {
			rows.Close()
			return err
		}
		if !unit.IsUnitCode(currency) {
			post(currency, "", at, ledger.RevenueAdjustments, -due)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	revRows, err := tx.Query(ctx, revenueUsageReversalsSQL, r.merchant, r.plan.From, r.plan.To)
	if err != nil {
		return err
	}
	defer revRows.Close()
	for revRows.Next() {
		var original, id uuid.UUID
		var currency, kind, reason, reverses string
		var amount, owed, held, returned int64
		var at time.Time
		if err := revRows.Scan(&original, &id, &currency, &kind, &amount, &at, &owed, &held, &reason, &reverses, &returned); err != nil {
			return err
		}
		switch {
		case kind == "refund" && amount < 0 && reason != string(billing.RefundOverpayment):
			// An overpayment's refund returns cash no invoice billed.
			post(currency, "", at, ledger.Refunds, amount)
		case kind == "chargeback" && amount < 0:
			post(currency, "", at, ledger.Chargebacks, owed+amount)
		case kind == "dispute_reversal" && amount > 0:
			// The won money is the merchant's again: it gives back the
			// chargeback's loss; of the reopened debt, what the win voided
			// (owed) and what the customer paid twice, refunded, are no
			// revenue, nor what is held for staff (a serial chargeback), and
			// the rest (a debt staff voided first) is its recovery.
			post(currency, "", at, ledger.Chargebacks, max(amount-returned-owed-held, 0))
		}
	}
	return revRows.Err()
}

// foldGrants folds the money of the open grants at each edge: deferred revenue
// for credit, each grant at its rate.
func (r *revenueRead) foldGrants(ctx context.Context, tx pgx.Tx, groups map[string]*group) error {
	rows, err := tx.Query(ctx, revenueGrantsSQL, r.merchant, r.edges[0], r.edges[len(r.edges)-1])
	if err != nil {
		return err
	}
	defer rows.Close()
	type grant struct {
		paid            int64
		currency        string
		face            int64
		source, product string
		moves           []ledger.Posting
	}
	var grants []*grant
	var cur uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var l grant
		var amount int64
		var at time.Time
		if err := rows.Scan(&id, &l.paid, &l.currency, &l.face, &l.source, &l.product, &amount, &at); err != nil {
			return err
		}
		if len(grants) == 0 || id != cur {
			cur = id
			grants = append(grants, &grant{paid: l.paid, currency: l.currency, face: l.face, source: l.source, product: l.product})
		}
		last := grants[len(grants)-1]
		last.moves = append(last.moves, ledger.Posting{At: at, Amount: amount})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range grants {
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
			worth := grantMoney(l.paid, l.face, remaining, 0)
			r.add(groups, r.balance, r.edgeLabel(i), map[string]string{"currency": l.currency, "account": "deferred_revenue_credit", "product_id": l.product}, worth)
		}
	}
	return nil
}

// foldHeld folds the credit held per unit at each edge.
func (r *revenueRead) foldHeld(ctx context.Context, tx pgx.Tx, groups map[string]*group) error {
	rows, err := tx.Query(ctx, revenueHeldSQL, r.merchant, r.edges)
	if err != nil {
		return err
	}
	defer rows.Close()
	index := r.edgeIndex()
	for rows.Next() {
		var edge time.Time
		var currency string
		var amount int64
		if err := rows.Scan(&edge, &currency, &amount); err != nil {
			return err
		}
		r.add(groups, r.balance, r.edgeLabel(index[edge.UnixMicro()]), map[string]string{"currency": currency, "account": "customer_units"}, amount)
	}
	return rows.Err()
}

// foldReceivable folds what customers owed in each registry currency at
// each edge.
func (r *revenueRead) foldReceivable(ctx context.Context, tx pgx.Tx, groups map[string]*group) error {
	rows, err := tx.Query(ctx, revenueReceivableSQL, r.merchant, r.edges, r.edges[0])
	if err != nil {
		return err
	}
	defer rows.Close()
	index := r.edgeIndex()
	for rows.Next() {
		var edge time.Time
		var currency string
		var owed int64
		if err := rows.Scan(&edge, &currency, &owed); err != nil {
			return err
		}
		if !unit.IsUnitCode(currency) {
			r.add(groups, r.balance, r.edgeLabel(index[edge.UnixMicro()]), map[string]string{"currency": currency, "account": "usage_receivable"}, owed)
		}
	}
	return rows.Err()
}

// edgeIndex finds each edge by its instant.
func (r *revenueRead) edgeIndex() map[int64]int {
	index := make(map[int64]int, len(r.edges))
	for i, e := range r.edges {
		index[e.UnixMicro()] = i
	}
	return index
}

// loadRevenueLines reads the bills in scope and applies each: a bill's lines
// with the money its payments and reversals moved, and a bill priced in a
// merchant's unit, the grants' money its spends paid, per currency.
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
			released[*reversal] += ledger.Worth(paid, units, *before) - ledger.Worth(paid, units, *before+*amount)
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
		var amount, units, before, paid int64
		var source string
		if err := rows.Scan(&invoice, &s.line, &amount, &s.at, &paid, &s.currency, &units, &source, &before); err != nil {
			rows.Close()
			return nil, err
		}
		if s.money = grantMoney(paid, units, before, before+amount); s.money > 0 && !unit.IsUnitCode(s.currency) {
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
		line := func(l lineRow, paid time.Time, moves []ledger.Move) ledger.RevenueLine {
			account := ledger.OneTimeRevenue
			if l.recurring {
				account = ledger.SubscriptionRevenue
			}
			svc := ledger.ServicePeriod{Starts: paid, Ends: paid}
			if l.starts != nil && l.ends != nil && l.ends.After(*l.starts) {
				svc = ledger.ServicePeriod{Starts: *l.starts, Ends: *l.ends, Months: int(l.months)}
			}
			return ledger.RevenueLine{Account: account, Service: svc, Ended: l.ended, Paid: paid, Moves: moves}
		}
		if unit.IsUnitCode(b.currency) {
			// Each line's money is its spends', per currency the grants were
			// paid in, from its completion.
			paid := b.completed
			for _, l := range b.lines {
				if l.starts == nil {
					continue
				}
				byCurrency := map[string][]ledger.Move{}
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
					byCurrency[s.currency] = append(byCurrency[s.currency], ledger.Move{At: at, Amount: s.money})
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
		bill := ledger.Bill{Completed: b.completed, NonCash: nonCash[id]}
		for _, l := range b.lines {
			// A line that sells no service takes nothing; a provider's discount
			// line still reduces the others.
			bill.Lines = append(bill.Lines, ledger.BillLine{Amount: l.amount, Credit: l.credit, Skip: l.skip || l.amount == 0 || l.starts == nil && l.amount > 0})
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
				bill.Payments = append(bill.Payments, ledger.Payment{ID: p.id.String(), At: p.at, Amount: p.amount, Credit: credit[p.id]})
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
			bill.Payments[i].Reversals = append(bill.Payments[i].Reversals, ledger.Reversal{ID: p.id.String(), Kind: ledger.ReversalKind(p.kind),
				At: p.at, Recorded: p.recorded, Amount: amount, Reverses: p.reverses, Released: released[p.id]})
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
				rl.bill = []ledger.Posting{{At: applied.Paid, Account: ledger.RevenueAdjustments, Amount: -applied.NonCash[i]}}
			}
			if rl.line.Moves != nil || rl.bill != nil {
				out = append(out, rl)
			}
		}
	}
	return out, nil
}
