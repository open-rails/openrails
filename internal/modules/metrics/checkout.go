package metrics

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The card-testing signals and their thresholds. An account (the customer
// attempting) is a suspected card tester on a UTC day when its declined
// customer-present card attempts (a first purchase or a card added) that day
// cross one: cardTestCards distinct cards in one cardTestWindow, or
// cardTestBurst declines in one (the card-testing ledger's own captcha and
// block); cardTestDaily declines in the day (the ledger's day block); declines
// from cardTestNetworks client networks; or declines from a client network
// cardTestPool accounts declined from that day. Windows are fixed (date_bin),
// so each signal is one grouped read. Testers' attempts that day are card
// testing, never a customer's.
const (
	cardTestWindow   = "15 minutes"
	cardTestCards    = 3
	cardTestBurst    = 6
	cardTestDaily    = 10
	cardTestNetworks = 3
	cardTestPool     = 3
)

// checkoutPatience is how long after a first purchase failed a customer has
// to pay before they count as lost at checkout.
const checkoutPatience = 7 * 24 * time.Hour

// checkoutOutcomes are the checkout_outcome values, in their order.
var checkoutOutcomes = []string{"paid_first_try", "paid_after_failure", "lost", "pending"}

// cardAttempts is the CTEs through tested: ca, the customer-present card
// attempts (first purchases and cards added) in [lo, hi) and not after asOf,
// each with its UTC day, its card (the holder's fingerprint where one is
// recorded, else the BIN or brand and last four) and, when needProduct is set,
// its product (its subscription's, its price's, else the first line of its
// invoice or checkout session); and tested, each account and UTC day a signal
// marks.
func cardAttempts(m, lo, hi, asOf string, needProduct bool) string {
	productCol, productJoins := "", ""
	if needProduct {
		productCol = ",\n         COALESCE(s.product_id, pr.product_id, il.product_id, cl.product_id) AS product_id"
		productJoins = `
  LEFT JOIN billing.subscriptions s ON s.merchant_id = a.merchant_id AND s.id = a.subscription_id
  LEFT JOIN billing.prices pr ON pr.merchant_id = a.merchant_id
    AND pr.id = CASE WHEN a.purchase_target ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                     THEN a.purchase_target::uuid END
  LEFT JOIN LATERAL (SELECT l.product_id FROM billing.invoice_lines l
    WHERE l.merchant_id = a.merchant_id AND l.invoice_id = a.invoice_id AND l.product_id IS NOT NULL
    ORDER BY l.position LIMIT 1) il ON s.product_id IS NULL AND pr.product_id IS NULL AND a.invoice_id IS NOT NULL
  LEFT JOIN LATERAL (SELECT l.product_id FROM billing.checkout_session_lines l
    WHERE l.merchant_id = a.merchant_id AND l.checkout_session_id = a.checkout_session_id
    ORDER BY l.position LIMIT 1) cl ON s.product_id IS NULL AND pr.product_id IS NULL AND il.product_id IS NULL AND a.checkout_session_id IS NOT NULL`
	}
	return fmt.Sprintf(`WITH ca AS MATERIALIZED (
  SELECT a.id, a.merchant_id, a.customer_id, a.kind, a.attempted_at AS at, a.outcome = 'approved' AS ok,
         COALESCE(a.decline_cause, '') AS cause, a.rail, a.psp_id, a.client_network AS net,
         date_trunc('day', a.attempted_at, 'UTC') AS day,
         COALESCE(pm.fingerprint, a.card_bin || ':' || a.card_last4, a.card_brand || ':' || a.card_last4, a.payment_method_id::text) AS card%[11]s
  FROM billing.payment_attempts a
  LEFT JOIN billing.payment_methods pm ON pm.merchant_id = a.merchant_id AND pm.id = a.payment_method_id%[12]s
  WHERE a.merchant_id = %[1]s AND a.kind IN ('initial', 'verify')
    AND a.attempted_at >= %[2]s AND a.attempted_at < %[3]s AND a.attempted_at <= %[4]s
), tested AS MATERIALIZED (
  SELECT f.customer_id, f.day FROM ca f WHERE NOT f.ok
  GROUP BY f.customer_id, f.day, date_bin('%[5]s', f.at, TIMESTAMPTZ '2001-01-01 00:00:00+00')
  HAVING count(DISTINCT f.card) >= %[6]d OR count(*) >= %[7]d
  UNION
  SELECT f.customer_id, f.day FROM ca f WHERE NOT f.ok
  GROUP BY f.customer_id, f.day
  HAVING count(*) >= %[8]d OR count(DISTINCT f.net) >= %[9]d
  UNION
  SELECT f.customer_id, f.day FROM ca f
  JOIN (SELECT p.net, p.day FROM ca p WHERE NOT p.ok AND p.net IS NOT NULL
        GROUP BY p.net, p.day HAVING count(DISTINCT p.customer_id) >= %[10]d) pool ON pool.net = f.net AND pool.day = f.day
  WHERE NOT f.ok
)`, m, lo, hi, asOf, cardTestWindow, cardTestCards, cardTestBurst, cardTestDaily, cardTestNetworks, cardTestPool, productCol, productJoins)
}

// testedOn is whether an attempt row alias's account was marked that day.
func testedOn(alias string) string {
	return "EXISTS (SELECT 1 FROM tested t WHERE t.customer_id = " + alias + ".customer_id AND t.day = " + alias + ".day)"
}

// checkoutQuery selects the leaves over x, the family's rows, by the plan's
// bucket and dimensions, under its filters other than products.
func checkoutQuery(plan *Plan, b *binder, fam Family, spec familySpec, leaves []*Measure, from, to, asOf string) (string, error) {
	sel, group := []string{}, []string{}
	if plan.HasTime {
		sel, group = append(sel, bucketExpr(spec, b.arg(plan.Grain), b.arg(plan.zone().String()))+" AS bucket"), append(group, "1")
	}
	for _, d := range plan.Dims {
		expr, ok := spec.DimExprs[d]
		if !ok {
			return "", fmt.Errorf("metrics: %s lacks dimension %s (registry bug)", fam, d)
		}
		sel = append(sel, expr+" AS dim_"+d)
		group = append(group, fmt.Sprint(len(sel)))
	}
	for _, l := range leaves {
		sel = append(sel, l.Expr+" AS m_"+l.Name)
	}
	where := []string{"x.at >= " + from, "x.at < " + to, "x.at <= " + asOf}
	for _, d := range sortedFilterDims(plan.Filters) {
		if d == "product_id" || d == "product_group" {
			continue
		}
		expr, ok := spec.DimExprs[d]
		if !ok {
			return "", fmt.Errorf("metrics: %s lacks filter dimension %s (registry bug)", fam, d)
		}
		where = append(where, expr+" = ANY("+b.arg(plan.Filters[d])+")")
	}
	sql := "\nSELECT " + strings.Join(sel, ", ") + "\nFROM x\nWHERE " + strings.Join(where, " AND ")
	if len(group) > 0 {
		sql += "\nGROUP BY " + strings.Join(group, ", ")
	}
	return sql, nil
}

// compileFirstPayments is the first purchases attempted in the range, each by
// its decline cause, card testing left out. Filtered to products, theirs.
func compileFirstPayments(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	b := &binder{}
	m := b.arg(merchantID)
	from, to, asOf := b.arg(plan.From), b.arg(plan.To), b.arg(plan.AsOf)
	lo, hi := b.arg(plan.From.Add(-24*time.Hour)), b.arg(plan.To.Add(24*time.Hour))
	sc := bindProducts(plan, b)
	sql := cardAttempts(m, lo, hi, asOf, byProducts(plan)) + `, x AS (
  SELECT ca.at, ca.ok, ca.cause, ca.rail, ca.psp_id` + sc.keyCol("ca") + ` FROM ca
  WHERE ca.kind = 'initial' AND NOT ` + testedOn("ca") + sc.in("ca") + `
)`
	q, err := checkoutQuery(plan, b, FamFirstPayments, families[FamFirstPayments], leaves, from, to, asOf)
	if err != nil {
		return stmt{}, err
	}
	return stmt{family: FamFirstPayments, sql: sql + q, args: b.args, leaves: leaves, hasTime: plan.HasTime}, nil
}

// compileBuyers is the customers who tried to buy, each dated at their first
// attempt: a first-purchase attempt with none of theirs in the
// checkoutPatience before it starts their checkout, which ends paid at the
// first try, paid after a failure (an approval within checkoutPatience of
// it), lost (none, and checkoutPatience has passed) or pending. Card testing
// is left out. By product, each product's checkouts apart; filtered to
// products, their attempts alone.
func compileBuyers(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	b := &binder{}
	m := b.arg(merchantID)
	from, to, asOf := b.arg(plan.From), b.arg(plan.To), b.arg(plan.AsOf)
	lo, hi := b.arg(plan.From.Add(-checkoutPatience-24*time.Hour)), b.arg(plan.To.Add(checkoutPatience+24*time.Hour))
	patience := fmt.Sprintf("interval '%d hours'", int(checkoutPatience.Hours()))
	sc := bindProducts(plan, b)
	unit := "ia.customer_id" + sc.unit("ia")
	sql := cardAttempts(m, lo, hi, asOf, byProducts(plan)) + `, ia AS MATERIALIZED (
  SELECT ca.id, ca.customer_id, ca.at, ca.ok, ca.psp_id` + sc.keyCol("ca") + ` FROM ca
  WHERE ca.kind = 'initial' AND NOT ` + testedOn("ca") + sc.in("ca") + `
), j AS (
  SELECT ia.*,
         lag(ia.at) OVER (PARTITION BY ` + unit + ` ORDER BY ia.at, ia.id) AS prev,
         min(ia.at) FILTER (WHERE ia.ok) OVER (PARTITION BY ` + unit + ` ORDER BY ia.at, ia.id ROWS BETWEEN 1 FOLLOWING AND UNBOUNDED FOLLOWING) AS next_paid
  FROM ia
), x AS (
  SELECT j.at, j.customer_id, j.psp_id` + sc.unit("j") + `,
         CASE WHEN j.ok THEN 'paid_first_try'
              WHEN j.next_paid <= j.at + ` + patience + ` THEN 'paid_after_failure'
              WHEN j.at + ` + patience + ` <= ` + asOf + ` THEN 'lost'
              ELSE 'pending' END AS outcome
  FROM j WHERE j.prev IS NULL OR j.prev <= j.at - ` + patience + `
)`
	q, err := checkoutQuery(plan, b, FamBuyers, families[FamBuyers], leaves, from, to, asOf)
	if err != nil {
		return stmt{}, err
	}
	return stmt{family: FamBuyers, sql: sql + q, args: b.args, leaves: leaves, hasTime: plan.HasTime}, nil
}

// compileCardTesting is the customer-present card attempts in the range, each
// marked whether its account was a suspected card tester that day.
func compileCardTesting(plan *Plan, merchantID uuid.UUID, leaves []*Measure) (stmt, error) {
	if slices.ContainsFunc(plan.Dims, func(d string) bool { return d == "product_id" || d == "product_group" }) {
		return stmt{}, fmt.Errorf("metrics: %s takes no product (registry bug)", FamCardTesting)
	}
	b := &binder{}
	m := b.arg(merchantID)
	from, to, asOf := b.arg(plan.From), b.arg(plan.To), b.arg(plan.AsOf)
	lo, hi := b.arg(plan.From.Add(-24*time.Hour)), b.arg(plan.To.Add(24*time.Hour))
	sql := cardAttempts(m, lo, hi, asOf, false) + `, x AS (
  SELECT ca.at, ca.customer_id, ca.psp_id, ca.ok, ` + testedOn("ca") + ` AS tester FROM ca
)`
	q, err := checkoutQuery(plan, b, FamCardTesting, families[FamCardTesting], leaves, from, to, asOf)
	if err != nil {
		return stmt{}, err
	}
	return stmt{family: FamCardTesting, sql: sql + q, args: b.args, leaves: leaves, hasTime: plan.HasTime}, nil
}
