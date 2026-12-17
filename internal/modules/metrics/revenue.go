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
	"github.com/open-rails/openrails/internal/shared/moneyutil"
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
// or reversal dated in [$3, $4). Paid hybrid usage invoices carrying non-usage
// consolidated subscription or commit true-up lines are included so those lines
// recognize under ASC 606 without double-counting usage_line_postings.
const revenueScope = `WITH scope AS (
    SELECT l.invoice_id FROM billing.invoice_lines l
    WHERE l.merchant_id = $1 AND l.service_starts_at IS NOT NULL AND l.service_ends_at >= $2
    UNION
    SELECT p.invoice_id FROM billing.payments p
    WHERE p.merchant_id = $1 AND p.occurred_at >= $3 AND p.occurred_at < $4
), bills AS (
    SELECT i.* FROM scope s JOIN billing.invoices i ON i.merchant_id = $1 AND i.id = s.invoice_id
    WHERE i.status = 'paid' AND i.completed_at IS NOT NULL AND i.total > 0
      AND (i.origin <> 'usage' OR EXISTS (
          SELECT 1 FROM billing.invoice_lines cl
          WHERE cl.merchant_id = i.merchant_id AND cl.invoice_id = i.id
            AND cl.service_starts_at IS NOT NULL
            AND cl.metered_quantity IS NULL
            AND cl.usage_session_id IS NULL
      ))
)
`

// testCredit is SQL true when grant g's credit was bought with test money
// (livemoney): by its own payment, or, given back, by the grant it first
// came from (grantOrigin's).
func testCredit(g string) string {
	return "(" + moneyutil.ExcludedTestGrant(g+".merchant_id", g+".payment_id") + `
		OR (` + g + `.payment_id IS NULL AND ` + g + `.invoice_line_id IS NOT NULL AND EXISTS (
			SELECT 1 FROM billing.invoice_lines tc_il
			JOIN billing.invoices tc_i ON tc_i.merchant_id = tc_il.merchant_id AND tc_i.id = tc_il.invoice_id
			WHERE tc_il.merchant_id = ` + g + `.merchant_id AND tc_il.id = ` + g + `.invoice_line_id
			  AND tc_i.payment_id IS NOT NULL
			  AND ` + moneyutil.ExcludedTestGrant("tc_i.merchant_id", "tc_i.payment_id") + `
		))
		OR EXISTS (SELECT 1 FROM billing.credit_grants tc_o WHERE tc_o.merchant_id = ` + g + `.merchant_id AND tc_o.source <> 'usage_reversal'
		AND tc_o.id = COALESCE(
			` + g + `.origin_grant_id,
			CASE WHEN ` + g + `.source = 'usage_reversal' THEN COALESCE(NULLIF(split_part(` + g + `.source_id, ':', 3), ''), NULLIF(split_part(` + g + `.source_id, ':', 2), ''))::uuid END
		)
		AND ` + moneyutil.ExcludedTestGrant("tc_o.merchant_id", "tc_o.payment_id") + "))"
}

// revenueLinesSQL: each bill's lines in position order, with what they
// sell, plus the bill's total, own payment, hybrid-usage flag, and
// provider-bill flag so loadRevenueLines evaluates revenueScope once and
// derives non-cash settlements in memory from the loaded payments.
var revenueLinesSQL = revenueScope + `SELECT b.id, b.currency, b.completed_at, b.total, b.credited_amount, b.payment_id,
       (b.source_kind IS NOT NULL OR (b.psp_id IS NOT NULL AND b.collection_owner <> 'engine')),
       (b.origin = 'usage'),
       l.id, (l.amount - l.discount_amount - l.tax_inclusive_amount), COALESCE('prod_' || l.product_id::text, ''),
       l.service_starts_at, l.service_ends_at, l.service_ended_at, COALESCE(l.billing_interval_months, 0),
       (l.billing_interval_hours IS NOT NULL OR l.billing_interval_months IS NOT NULL OR (b.origin <> 'usage' AND b.period_starts_at IS NOT NULL)),
       (COALESCE(jsonb_typeof(l.credit_grant), 'null') <> 'null' OR COALESCE(jsonb_typeof(pr.credit_grant), 'null') <> 'null'),
       ((l.amount - l.discount_amount - l.tax_inclusive_amount) > 0 AND l.source IS NOT DISTINCT FROM 'provider_adjustment')
FROM bills b
JOIN billing.invoice_lines l ON l.merchant_id = b.merchant_id AND l.invoice_id = b.id
LEFT JOIN billing.products pr ON pr.merchant_id = l.merchant_id AND pr.id = l.product_id
WHERE b.origin <> 'usage'
   OR (l.service_starts_at IS NOT NULL AND l.metered_quantity IS NULL AND l.usage_session_id IS NULL
       AND NOT ` + moneyutil.ExcludedTestPSP("b.merchant_id", "b.psp_id") + `)
ORDER BY b.id, l.position`

// The loaders, each a self-contained statement. Money a test PSP moved
// counts nowhere (livemoney): its payments and reversals, the credit it
// bought, and usage billed on a test PSP.
var (
	// revenuePaymentsSQL: the payments that brought each scoped bill money and
	// their settled reversals, keyed directly by the scoped bill IDs.
	revenuePaymentsSQL = `SELECT p.invoice_id, p.id, p.amount, p.occurred_at, p.created_at, COALESCE(p.reversal_kind, ''), p.refunded_payment_id,
       COALESCE(p.chargeback_payment_id::text, ''),
       (p.amount > 0 AND p.reversal_kind IS NULL),
       (p.refunded_payment_id IS NOT NULL AND p.reversal_kind IS NOT NULL AND p.status = 'succeeded' AND p.amount <> 0),
       ` + moneyutil.ExcludedTestPSP("p.merchant_id", "p.psp_id") + `
FROM billing.payments p
WHERE p.merchant_id = $1 AND p.invoice_id = ANY($2::uuid[]) AND p.deleted_at IS NULL
ORDER BY p.occurred_at, p.id`

	// revenueCreditSQL: the wallet grant each receipt payment bought, and the
	// money of the units each reversal's adjustment withdrew from it, computing
	// each refunded grant's running balance in a single windowed scan.
	revenueCreditSQL = `WITH scoped_grants AS (
    SELECT g.merchant_id, g.id AS grant_id, COALESCE(g.payment_id, inv.payment_id) AS payment_id, g.paid_amount, g.amount
    FROM billing.credit_grants g
    LEFT JOIN billing.invoice_lines il
        ON g.payment_id IS NULL AND g.invoice_line_id IS NOT NULL
        AND il.merchant_id = g.merchant_id AND il.id = g.invoice_line_id
    LEFT JOIN billing.invoices inv
        ON g.payment_id IS NULL AND il.id IS NOT NULL
        AND inv.merchant_id = il.merchant_id AND inv.id = il.invoice_id
    WHERE g.merchant_id = $1 AND g.funding_source IN ('purchase', 'recurring')
      AND (g.payment_id = ANY($2::uuid[]) OR (g.payment_id IS NULL AND inv.payment_id = ANY($2::uuid[])))
), refunded_grants AS (
    SELECT DISTINCT sg.merchant_id, sg.grant_id
    FROM scoped_grants sg
    JOIN billing.credit_transactions x ON x.merchant_id = sg.merchant_id AND x.grant_id = sg.grant_id AND x.type = 'refund'
    JOIN billing.payments r ON r.merchant_id = x.merchant_id AND r.id = x.payment_id AND r.refunded_payment_id = sg.payment_id
), grant_tx AS (
    SELECT y.merchant_id, y.grant_id, y.payment_id, y.type, y.amount,
           COALESCE(SUM(y.amount) OVER (
               PARTITION BY y.grant_id
               ORDER BY y.created_at, y.id
               ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
           ), 0)::bigint AS before_balance
    FROM refunded_grants rg
    JOIN billing.credit_transactions y ON y.merchant_id = rg.merchant_id AND y.grant_id = rg.grant_id
)
SELECT sg.payment_id, sg.paid_amount, sg.amount, x.payment_id, x.amount, x.before_balance
FROM scoped_grants sg
LEFT JOIN (
    SELECT gt.merchant_id, gt.grant_id, gt.payment_id, gt.amount, gt.before_balance, r.refunded_payment_id
    FROM grant_tx gt
    JOIN billing.payments r ON r.merchant_id = gt.merchant_id AND r.id = gt.payment_id
    WHERE gt.type = 'refund'
) x ON x.merchant_id = sg.merchant_id AND x.grant_id = sg.grant_id AND x.refunded_payment_id = sg.payment_id`

	// revenueUnitSQL: the grants' money each line priced in a merchant's unit
	// was paid with, by spend, computing each grant's running balance once.
	revenueUnitSQL = `WITH unit_spends AS (
    SELECT x.merchant_id, x.id, x.grant_id, x.invoice_id, x.source_id, x.amount, x.occurred_at, x.created_at
    FROM billing.credit_transactions x
    WHERE x.merchant_id = $1 AND x.invoice_id = ANY($2::uuid[]) AND x.type = 'spend' AND x.amount < 0 AND x.source = 'order_line'
), target_grants AS (
    SELECT DISTINCT merchant_id, grant_id FROM unit_spends
), grant_tx AS (
    SELECT y.merchant_id, y.id,
           COALESCE(SUM(y.amount) OVER (
               PARTITION BY y.grant_id
               ORDER BY y.created_at, y.id
               ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
           ), 0)::bigint AS before_balance
    FROM target_grants tg
    JOIN billing.credit_transactions y ON y.merchant_id = tg.merchant_id AND y.grant_id = tg.grant_id
)
SELECT x.invoice_id, x.source_id, x.amount, x.occurred_at, ` + grantPaid + `, COALESCE(g.paid_currency, g.currency), g.amount, g.source,
       gt.before_balance
FROM unit_spends x
JOIN grant_tx gt ON gt.merchant_id = x.merchant_id AND gt.id = x.id
JOIN billing.credit_grants g ON g.merchant_id = x.merchant_id AND g.id = x.grant_id
` + grantOrigin + `
WHERE NOT ` + testCredit("g") + `
ORDER BY x.created_at, x.id`

	// grantPaid is what a grant g's units were paid, its origin o joined
	// (grantOrigin): usage given back is worth what the grant its credit
	// first came from was, at face when no draw explains it.
	grantPaid = `CASE WHEN g.source <> 'usage_reversal' THEN g.paid_amount WHEN o.id IS NULL THEN g.amount
       ELSE (o.paid_amount::numeric * g.amount / o.amount)::bigint END`
	grantOrigin = `LEFT JOIN billing.credit_grants o ON o.merchant_id = g.merchant_id AND o.source <> 'usage_reversal'
    AND o.id = CASE WHEN g.source = 'usage_reversal' THEN COALESCE(NULLIF(split_part(g.source_id, ':', 3), ''), NULLIF(split_part(g.source_id, ':', 2), ''))::uuid END`

	// revenueMovesSQL: the wallet movements that happened in [$2, $3), with
	// the grant each names, whether it pays a bill (an invoice not of usage),
	// and the usage invoice it pays and whether a posting drew it there.
	revenueMovesSQL = `WITH window_tx AS (
    SELECT x.merchant_id, x.id, x.grant_id, x.invoice_id, x.type, x.currency, x.amount, x.occurred_at, x.operation, x.source_id
    FROM billing.credit_transactions x
    WHERE x.merchant_id = $1 AND x.occurred_at >= $2 AND x.occurred_at < $3
), target_grants AS (
    SELECT DISTINCT merchant_id, grant_id FROM window_tx
), grant_tx AS (
    SELECT y.merchant_id, y.id,
           COALESCE(SUM(y.amount) OVER (
               PARTITION BY y.grant_id
               ORDER BY y.created_at, y.id
               ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
           ), 0)::bigint AS before_balance
    FROM target_grants tg
    JOIN billing.credit_transactions y ON y.merchant_id = tg.merchant_id AND y.grant_id = tg.grant_id
)
SELECT x.type, x.currency, x.amount, x.occurred_at, COALESCE(xi.origin <> 'usage', false),
       COALESCE(xi.origin = 'usage', false), (x.operation = 'usage_posting' AND x.source_id NOT LIKE 'consolidate:%'),
       ` + grantPaid + `, COALESCE(g.paid_currency, g.currency), g.amount, g.source, COALESCE('prod_' || g.product_id::text, ''),
       gt.before_balance
FROM window_tx x
JOIN grant_tx gt ON gt.merchant_id = x.merchant_id AND gt.id = x.id
LEFT JOIN billing.invoices xi ON xi.merchant_id = x.merchant_id AND xi.id = x.invoice_id
JOIN billing.credit_grants g ON g.merchant_id = x.merchant_id AND g.id = x.grant_id
` + grantOrigin + `
WHERE NOT ` + testCredit("g")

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
  AND l.source IS DISTINCT FROM 'price_drop' AND p.amount <> 0 AND NOT ` + moneyutil.ExcludedTestPSP("i.merchant_id", "i.psp_id") + `
  AND ` + usageLineAt + ` >= $2 AND ` + usageLineAt + ` < $3`

	// revenueUsageVoidsSQL: what the usage invoices voided in [$2, $3) still
	// had due: written off, but a reopened debt a won dispute voided as it
	// resolved (the dispute's receivable_change carries it).
	revenueUsageVoidsSQL = `SELECT i.currency, i.total - i.amount_paid - i.credited_amount, i.voided_at
FROM billing.invoices i
WHERE i.merchant_id = $1 AND i.origin = 'usage' AND i.status = 'void' AND i.total > i.amount_paid + i.credited_amount
  AND i.voided_at >= $2 AND i.voided_at < $3 AND NOT ` + moneyutil.ExcludedTestPSP("i.merchant_id", "i.psp_id")

	// reversalAt dates a usage payment's reversal r: when it occurred, but a
	// won dispute when it was resolved (its receivable_change written), if
	// later: one awaiting its reopened debt's collection posts nothing yet.
	reversalAt = `CASE WHEN r.reversal_kind = 'dispute_reversal' THEN GREATEST(r.occurred_at, r.receivable_change_at) ELSE r.occurred_at END`

	// revenueUsageReversalsSQL: the reversals of the usage invoice payments
	// a reversal dated in [$2, $3) reversed, in the ledger's movement order,
	// with what each reopened or settled of what is owed. The hit CTE splits
	// reversalAt into sargable occurred_at / dispute_reversal branches.
	revenueUsageReversalsSQL = `WITH hit AS (
    SELECT r.refunded_payment_id AS id
    FROM billing.payments r
    JOIN billing.invoices i ON i.merchant_id = r.merchant_id AND i.id = r.invoice_id AND i.origin = 'usage'
    WHERE r.merchant_id = $1 AND r.refunded_payment_id IS NOT NULL
      AND r.occurred_at >= $2 AND r.occurred_at < $3
      AND (r.reversal_kind IS DISTINCT FROM 'dispute_reversal' OR r.receivable_change_at IS NULL OR r.receivable_change_at < $3)
    UNION
    SELECT r.refunded_payment_id AS id
    FROM billing.payments r
    JOIN billing.invoices i ON i.merchant_id = r.merchant_id AND i.id = r.invoice_id AND i.origin = 'usage'
    WHERE r.merchant_id = $1 AND r.refunded_payment_id IS NOT NULL
      AND r.reversal_kind = 'dispute_reversal'
      AND r.occurred_at < $2
      AND r.receivable_change_at >= $2 AND r.receivable_change_at < $3
)
SELECT r.refunded_payment_id, r.id, r.currency, r.reversal_kind, r.amount, ` + reversalAt + `, abs(COALESCE(r.receivable_change, 0))::bigint, COALESCE(r.recovery_held, 0)::bigint,
       COALESCE(r.refund_reason, ''), COALESCE(r.metadata ->> 'overpayment_of' = sale.id::text, false), sale.amount, COALESCE(-sale.receivable_change, 0)::bigint,
       CASE WHEN r.reversal_kind = 'dispute_reversal' AND r.amount > 0 THEN
           (SELECT COALESCE(sum((o.metadata ->> 'overpayment_excess')::bigint), 0) FROM billing.payments o
            WHERE o.merchant_id = $1 AND o.refund_reason = 'overpayment'
              AND o.metadata ->> 'overpayment_of' = r.id::text AND o.status IS DISTINCT FROM 'failed' AND o.deleted_at IS NULL)
       ELSE 0 END::bigint
FROM hit JOIN billing.payments r ON r.merchant_id = $1 AND r.refunded_payment_id = hit.id
JOIN billing.payments sale ON sale.merchant_id = r.merchant_id AND sale.id = hit.id
WHERE r.reversal_kind IS NOT NULL AND r.status = 'succeeded' AND r.deleted_at IS NULL AND r.amount <> 0
  AND (r.reversal_kind = 'refund' OR r.receivable_change IS NOT NULL) AND NOT ` + moneyutil.ExcludedTestPSP("r.merchant_id", "r.psp_id") + `
ORDER BY r.refunded_payment_id, GREATEST(r.created_at, r.occurred_at), r.reversal_kind = 'dispute_reversal', r.id`

	// revenueGrantsSQL: the grants with money (bought, or usage given back in
	// a currency) open at $2, with their movements before $3.
	revenueGrantsSQL = `SELECT g.id, ` + grantPaid + `, COALESCE(g.paid_currency, g.currency), g.amount, g.source, COALESCE('prod_' || g.product_id::text, ''), x.amount, x.occurred_at
FROM billing.credit_grants g
JOIN billing.credit_transactions x ON x.merchant_id = g.merchant_id AND x.grant_id = g.id AND x.occurred_at < $3
` + grantOrigin + `
WHERE g.merchant_id = $1 AND COALESCE(g.emptied_at, 'infinity'::timestamptz) > $2
  AND (g.paid_amount > 0 OR g.source = 'usage_reversal') AND NOT ` + testCredit("g") + `
ORDER BY g.id, x.created_at, x.id`

	// revenueHeldSQL: credit held in each currency as each edge passes:
	// today's opened wallets less what moved from the edge on, computed in one
	// scan of wallet_transactions via width_bucket + suffix SUM. $3 is the first edge.
	revenueHeldSQL = `WITH edges AS (
    SELECT e.edge, e.k::int AS k
    FROM unnest($2::timestamptz[]) WITH ORDINALITY AS e(edge, k)
), bal AS (
    SELECT wl.currency, (sum(wl.balance) - COALESCE((SELECT sum(g.remaining) FROM billing.credit_grants g
        WHERE g.merchant_id = $1 AND g.currency = wl.currency AND g.remaining > 0 AND ` + testCredit("g") + `), 0))::bigint AS amount
    FROM billing.credit_balances wl
    WHERE wl.merchant_id = $1 AND wl.opened_at IS NOT NULL
    GROUP BY wl.currency
), tx_buckets AS (
    SELECT x.currency,
           width_bucket(x.occurred_at, $2::timestamptz[]) AS k,
           sum(x.amount)::bigint AS amount
    FROM billing.credit_transactions x
    LEFT JOIN billing.credit_grants hg ON hg.merchant_id = x.merchant_id AND hg.id = x.grant_id
    WHERE x.merchant_id = $1 AND x.occurred_at >= $3 AND NOT COALESCE(` + testCredit("hg") + `, false)
    GROUP BY x.currency, 2
), grid AS (
    SELECT e.edge, e.k, b.currency, b.amount AS cur_amount, COALESCE(t.amount, 0)::bigint AS bucket_amount
    FROM edges e
    CROSS JOIN bal b
    LEFT JOIN tx_buckets t ON t.currency = b.currency AND t.k = e.k
)
SELECT g.edge, g.currency,
       (g.cur_amount - SUM(g.bucket_amount) OVER (
           PARTITION BY g.currency
           ORDER BY g.k DESC
           ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW
       ))::bigint
FROM grid g`

	// revenueReceivableSQL: what customers owed in each registry currency as
	// each edge passed: what they owe now less what moved it from the edge
	// on: the usage invoices' lines billed (a chargeback's as its reversal
	// reopened it), what the wallet paid of them, what payments and won
	// disputes settled and what voids wrote off. $3 is the first edge.
	revenueReceivableSQL = `WITH edges AS (
    SELECT e.edge, e.k::int AS k
    FROM unnest($2::timestamptz[]) WITH ORDINALITY AS e(edge, k)
), moves AS (
    SELECT i.currency, p.amount, ` + usageLineAt + ` AS at
    FROM billing.usage_line_postings p
    JOIN billing.invoice_lines l ON l.merchant_id = p.merchant_id AND l.id = p.line_id
    JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id AND i.origin = 'usage'
    WHERE p.merchant_id = $1 AND p.posted_at >= $3 AND (l.source IS DISTINCT FROM 'chargeback' OR (
        SELECT src.reversal_kind FROM billing.payments src
        WHERE src.merchant_id = p.merchant_id AND src.id = p.adjustment_payment_id
    ) = 'refund') AND NOT ` + moneyutil.ExcludedTestPSP("i.merchant_id", "i.psp_id") + `
    UNION ALL
    SELECT i.currency, (l.amount - l.discount_amount + l.tax_amount), l.created_at AS at
    FROM billing.invoice_lines l
    JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id AND i.origin = 'usage'
    WHERE l.merchant_id = $1 AND l.created_at >= $3
      AND l.metered_quantity IS NULL AND l.usage_session_id IS NULL
      AND COALESCE(l.source, '') NOT IN ('chargeback', 'price_drop', 'forgiven')
      AND NOT ` + moneyutil.ExcludedTestPSP("i.merchant_id", "i.psp_id") + `
    UNION ALL
    SELECT x.currency, x.amount, x.occurred_at FROM billing.credit_transactions x
    JOIN billing.invoices i ON i.merchant_id = x.merchant_id AND i.id = x.invoice_id AND i.origin = 'usage'
    WHERE x.merchant_id = $1 AND x.occurred_at >= $3 AND x.type = 'spend' AND NOT ` + moneyutil.ExcludedTestPSP("i.merchant_id", "i.psp_id") + `
    UNION ALL
    SELECT r.currency, r.receivable_change, ` + reversalAt + ` FROM billing.payments r
    WHERE r.merchant_id = $1 AND r.occurred_at >= $3 AND r.receivable_change IS NOT NULL AND r.receivable_change <> 0 AND NOT ` + moneyutil.ExcludedTestPSP("r.merchant_id", "r.psp_id") + `
    UNION ALL
    SELECT r.currency, r.receivable_change, r.receivable_change_at FROM billing.payments r
    WHERE r.merchant_id = $1 AND r.reversal_kind = 'dispute_reversal' AND r.occurred_at < $3 AND r.receivable_change_at >= $3
      AND r.receivable_change IS NOT NULL AND r.receivable_change <> 0 AND NOT ` + moneyutil.ExcludedTestPSP("r.merchant_id", "r.psp_id") + `
    UNION ALL
    SELECT i.currency, -(i.total - i.amount_paid - i.credited_amount), i.voided_at FROM billing.invoices i
    WHERE i.merchant_id = $1 AND i.voided_at >= $3 AND i.origin = 'usage' AND i.status = 'void' AND i.total > i.amount_paid + i.credited_amount
    AND NOT ` + moneyutil.ExcludedTestPSP("i.merchant_id", "i.psp_id") + `
    UNION ALL
    SELECT cn.currency, -cn.applied_to_invoice_amount, cn.issued_at FROM billing.credit_notes cn
    JOIN billing.invoices i ON i.merchant_id = cn.merchant_id AND i.id = cn.invoice_id AND i.origin = 'usage'
    WHERE cn.merchant_id = $1 AND cn.issued_at >= $3 AND cn.applied_to_invoice_amount > 0 AND NOT ` + moneyutil.ExcludedTestPSP("i.merchant_id", "i.psp_id") + `
), move_buckets AS (
    SELECT m.currency,
           width_bucket(m.at, $2::timestamptz[]) AS k,
           sum(m.amount)::bigint AS amount
    FROM moves m
    WHERE m.at >= $3
    GROUP BY m.currency, 2
), bal AS (
    SELECT rc.currency, (sum(rc.amount_due) - COALESCE((SELECT sum(i.total - i.amount_paid - i.credited_amount) FROM billing.invoices i
        WHERE i.merchant_id = $1 AND i.currency = rc.currency AND i.origin = 'usage' AND i.status IN ('open', 'uncollectible')
          AND i.total > i.amount_paid + i.credited_amount AND ` + moneyutil.ExcludedTestPSP("i.merchant_id", "i.psp_id") + `), 0))::bigint AS due
    FROM billing.receivables rc
    WHERE rc.merchant_id = $1
    GROUP BY rc.currency
), grid AS (
    SELECT e.edge, e.k, b.currency, b.due, COALESCE(mb.amount, 0)::bigint AS bucket_amount
    FROM edges e
    CROSS JOIN bal b
    LEFT JOIN move_buckets mb ON mb.currency = b.currency AND mb.k = e.k
)
SELECT g.edge, g.currency,
       (g.due - SUM(g.bucket_amount) OVER (
           PARTITION BY g.currency
           ORDER BY g.k DESC
           ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW
       ))::bigint
FROM grid g`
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
		add(fam, revenueLinesSQL, r.scopeArgs()...)
		emptyIDs := []uuid.UUID{}
		add(fam, revenuePaymentsSQL, r.merchant, emptyIDs)
		add(fam, revenueCreditSQL, r.merchant, emptyIDs)
		add(fam, revenueUnitSQL, r.merchant, emptyIDs)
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
		add(FamBalances, revenueHeldSQL, r.merchant, r.edges, r.edges[0])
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
	post := func(currency, product string, at time.Time, account ledger.Account, amount int64) {
		r.recognize(groups, currency, product, ledger.Posting{At: at, Account: account, Amount: amount})
	}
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
	for rows.Next() {
		var m move
		if err := rows.Scan(&m.typ, &m.currency, &m.amount, &m.at, &m.paysBill, &m.paysUsage, &m.posted, &m.paid, &m.grantCurrency, &m.face, &m.source, &m.product, &m.before); err != nil {
			rows.Close()
			return err
		}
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
		case m.typ == "rollover":
			// Unused balance rolled into a successor grant defers revenue rather
			// than recognizing breakage.
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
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
	var last uuid.UUID
	var exposure ledger.UsageReversalExposure
	for revRows.Next() {
		var original, id uuid.UUID
		var currency, kind, reason string
		var amount, owed, held, returned, charged, applied int64
		var originalOverpayment bool
		var at time.Time
		if err := revRows.Scan(&original, &id, &currency, &kind, &amount, &at, &owed, &held, &reason, &originalOverpayment, &charged, &applied, &returned); err != nil {
			return err
		}
		if original != last {
			last = original
			exposure = ledger.UsageReversalExposure{Principal: applied, Excess: max(charged-applied, 0)}
		}
		_, refund, loss := exposure.Apply(ledger.ReversalKind(kind), amount, originalOverpayment && reason == string(billing.RefundOverpayment))
		switch ledger.ReversalKind(kind) {
		case ledger.ReversalRefund:
			if reason != string(billing.RefundOverpayment) {
				post(currency, "", at, ledger.Refunds, -refund)
			}
		case ledger.ReversalChargeback:
			post(currency, "", at, ledger.Chargebacks, -max(loss-owed, 0))
		case ledger.ReversalDisputeWon:
			post(currency, "", at, ledger.Chargebacks, max(-loss-returned-owed-held, 0))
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
	rows, err := tx.Query(ctx, revenueHeldSQL, r.merchant, r.edges, r.edges[0])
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

type revenueLineRow struct {
	id                uuid.UUID
	amount            int64
	product           string
	starts, ends      *time.Time
	ended             *time.Time
	months            int32
	recurring, credit bool
	skip              bool
}

type revenueBillRow struct {
	currency       string
	completed      time.Time
	total          int64
	creditedAmount int64
	paymentID      *uuid.UUID
	providerBill   bool
	hybridUsage    bool
	lines          []revenueLineRow
}

type revenuePaymentRow struct {
	id                           uuid.UUID
	amount                       int64
	at, recorded                 time.Time
	kind                         string
	reverses                     string
	refunded                     *uuid.UUID
	own, receipt, settledReverse bool
}

type revenueUnitSpend struct {
	line     string
	currency string
	at       time.Time
	money    int64
}

type loadedRevenueBills struct {
	bills       map[uuid.UUID]*revenueBillRow
	order       []uuid.UUID
	unitBillIDs []uuid.UUID
}

type loadedRevenuePayments struct {
	byInvoice         map[uuid.UUID][]revenuePaymentRow
	captured          map[uuid.UUID]int64
	receiptPaymentIDs []uuid.UUID
}

func queryRevenueBills(ctx context.Context, tx pgx.Tx, r *revenueRead) (loadedRevenueBills, error) {
	out := loadedRevenueBills{bills: map[uuid.UUID]*revenueBillRow{}}
	rows, err := tx.Query(ctx, revenueLinesSQL, r.scopeArgs()...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var b revenueBillRow
		var l revenueLineRow
		if err := rows.Scan(&id, &b.currency, &b.completed, &b.total, &b.creditedAmount, &b.paymentID, &b.providerBill, &b.hybridUsage, &l.id, &l.amount, &l.product, &l.starts, &l.ends, &l.ended, &l.months, &l.recurring, &l.credit, &l.skip); err != nil {
			return out, err
		}
		if out.bills[id] == nil {
			out.bills[id] = &revenueBillRow{currency: b.currency, completed: b.completed, total: b.total, creditedAmount: b.creditedAmount, paymentID: b.paymentID, providerBill: b.providerBill, hybridUsage: b.hybridUsage}
			out.order = append(out.order, id)
			if unit.IsUnitCode(b.currency) {
				out.unitBillIDs = append(out.unitBillIDs, id)
			}
		}
		out.bills[id].lines = append(out.bills[id].lines, l)
	}
	return out, rows.Err()
}

func queryRevenuePayments(ctx context.Context, tx pgx.Tx, merchant uuid.UUID, bills map[uuid.UUID]*revenueBillRow, order []uuid.UUID) (loadedRevenuePayments, error) {
	out := loadedRevenuePayments{
		byInvoice: map[uuid.UUID][]revenuePaymentRow{},
		captured:  map[uuid.UUID]int64{},
	}
	rows, err := tx.Query(ctx, revenuePaymentsSQL, merchant, order)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var invoice uuid.UUID
		var p revenuePaymentRow
		var test bool
		if err := rows.Scan(&invoice, &p.id, &p.amount, &p.at, &p.recorded, &p.kind, &p.refunded, &p.reverses, &p.receipt, &p.settledReverse, &test); err != nil {
			return out, err
		}
		if test {
			// Paid, but no revenue: never a non-cash settlement either.
			if p.receipt {
				out.captured[invoice] += p.amount
			}
			continue
		}
		if b := bills[invoice]; b != nil && b.paymentID != nil && *b.paymentID == p.id {
			p.own = true
		}
		if p.receipt {
			out.captured[invoice] += p.amount
			out.receiptPaymentIDs = append(out.receiptPaymentIDs, p.id)
		}
		out.byInvoice[invoice] = append(out.byInvoice[invoice], p)
	}
	return out, rows.Err()
}

// queryRevenueCredit loads the credit each payment bought, and what each
// reversal's adjustment released of it.
func queryRevenueCredit(ctx context.Context, tx pgx.Tx, merchant uuid.UUID, receiptPaymentIDs []uuid.UUID) (credit, released map[uuid.UUID]int64, err error) {
	credit, released = map[uuid.UUID]int64{}, map[uuid.UUID]int64{}
	if len(receiptPaymentIDs) == 0 {
		return credit, released, nil
	}
	rows, err := tx.Query(ctx, revenueCreditSQL, merchant, receiptPaymentIDs)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var payment uuid.UUID
		var paid, units int64
		var reversal *uuid.UUID
		var amount, before *int64
		if err := rows.Scan(&payment, &paid, &units, &reversal, &amount, &before); err != nil {
			return nil, nil, err
		}
		credit[payment] = paid
		if reversal != nil && amount != nil && before != nil {
			released[*reversal] += ledger.Worth(paid, units, *before) - ledger.Worth(paid, units, *before+*amount)
		}
	}
	return credit, released, rows.Err()
}

func queryRevenueUnitSpends(ctx context.Context, tx pgx.Tx, merchant uuid.UUID, unitBillIDs []uuid.UUID) (map[uuid.UUID][]revenueUnitSpend, error) {
	spends := map[uuid.UUID][]revenueUnitSpend{}
	if len(unitBillIDs) == 0 {
		return spends, nil
	}
	rows, err := tx.Query(ctx, revenueUnitSQL, merchant, unitBillIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var invoice uuid.UUID
		var s revenueUnitSpend
		var amount, units, before, paid int64
		var source string
		if err := rows.Scan(&invoice, &s.line, &amount, &s.at, &paid, &s.currency, &units, &source, &before); err != nil {
			return nil, err
		}
		if s.money = grantMoney(paid, units, before, before+amount); s.money > 0 && !unit.IsUnitCode(s.currency) {
			spends[invoice] = append(spends[invoice], s)
		}
	}
	return spends, rows.Err()
}

func toLedgerRevenueLine(l revenueLineRow, paid time.Time, moves []ledger.Move) ledger.RevenueLine {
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

func projectUnitBillRevenue(b *revenueBillRow, billSpends []revenueUnitSpend) []revenueLine {
	// Each line's money is its spends', per currency the grants were paid in,
	// from its completion.
	var out []revenueLine
	paid := b.completed
	for _, l := range b.lines {
		if l.starts == nil {
			continue
		}
		byCurrency := map[string][]ledger.Move{}
		var currencies []string
		for _, s := range billSpends {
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
			out = append(out, revenueLine{currency: c, product: l.product, line: toLedgerRevenueLine(l, paid, byCurrency[c])})
		}
	}
	return out
}

func projectHybridUsageBillRevenue(b *revenueBillRow) []revenueLine {
	// Non-usage consolidated lines on a paid usage invoice recognize
	// independently of usage_line_postings (which revenueUsageLinesSQL handles)
	// so SubscriptionRevenue / OneTimeRevenue never double-count UsageRevenue.
	var out []revenueLine
	for _, l := range b.lines {
		if l.skip || l.credit || l.amount <= 0 || l.starts == nil {
			continue
		}
		moves := []ledger.Move{{At: b.completed, Amount: l.amount}}
		out = append(out, revenueLine{currency: b.currency, product: l.product, line: toLedgerRevenueLine(l, b.completed, moves)})
	}
	return out
}

func projectCashBillRevenue(b *revenueBillRow, nonCash int64, ps []revenuePaymentRow, credit, released map[uuid.UUID]int64) []revenueLine {
	bill := ledger.Bill{Completed: b.completed, NonCash: nonCash}
	for _, l := range b.lines {
		// A line that sells no service takes nothing; a provider's discount
		// line still reduces the others.
		bill.Lines = append(bill.Lines, ledger.BillLine{Amount: l.amount, Credit: l.credit, Skip: l.skip || l.amount == 0 || l.starts == nil && l.amount > 0})
	}
	slices.SortStableFunc(ps, func(x, y revenuePaymentRow) int {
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
	receipts := map[uuid.UUID]int{}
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
	var out []revenueLine
	if len(applied.Postings) > 0 {
		out = append(out, revenueLine{currency: b.currency, bill: applied.Postings})
	}
	for i, l := range b.lines {
		rl := revenueLine{currency: b.currency, product: l.product}
		if applied.Lines[i] != nil && l.starts != nil {
			rl.line = toLedgerRevenueLine(l, applied.Paid, applied.Lines[i])
		}
		if i < len(applied.NonCash) && applied.NonCash[i] > 0 {
			rl.bill = []ledger.Posting{{At: applied.Paid, Account: ledger.RevenueAdjustments, Amount: -applied.NonCash[i]}}
		}
		if rl.line.Moves != nil || rl.bill != nil {
			out = append(out, rl)
		}
	}
	return out
}

// loadRevenueLines reads the bills in scope and applies each: a bill's lines
// with the money its payments and reversals moved, and a bill priced in a
// merchant's unit, the grants' money its spends paid, per currency.
func loadRevenueLines(ctx context.Context, tx pgx.Tx, r *revenueRead) ([]revenueLine, error) {
	loaded, err := queryRevenueBills(ctx, tx, r)
	if err != nil || len(loaded.order) == 0 {
		return nil, err
	}
	pmts, err := queryRevenuePayments(ctx, tx, r.merchant, loaded.bills, loaded.order)
	if err != nil {
		return nil, err
	}
	credit, released, err := queryRevenueCredit(ctx, tx, r.merchant, pmts.receiptPaymentIDs)
	if err != nil {
		return nil, err
	}
	spends, err := queryRevenueUnitSpends(ctx, tx, r.merchant, loaded.unitBillIDs)
	if err != nil {
		return nil, err
	}

	var out []revenueLine
	for _, id := range loaded.order {
		b := loaded.bills[id]
		if unit.IsUnitCode(b.currency) {
			out = append(out, projectUnitBillRevenue(b, spends[id])...)
			continue
		}
		if _, ok := unit.Lookup(b.currency); !ok {
			continue
		}
		if b.hybridUsage {
			out = append(out, projectHybridUsageBillRevenue(b)...)
			continue
		}
		var nonCash int64
		if b.providerBill && b.total > pmts.captured[id] {
			nonCash = b.total - pmts.captured[id]
		} else if b.creditedAmount > 0 && b.total > pmts.captured[id] {
			nonCash = min(b.creditedAmount, b.total-pmts.captured[id])
		}
		out = append(out, projectCashBillRevenue(b, nonCash, pmts.byInvoice[id], credit, released)...)
	}
	return out, nil
}
