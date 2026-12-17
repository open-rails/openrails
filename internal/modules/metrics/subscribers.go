package metrics

import "github.com/google/uuid"

// subscriberMovements reads the union of qualifying currencies. Within a
// customer (or each product or PSP unit), count the currencies with positive
// MRR, netting changes at the same instant before testing for zero.
func subscriberMovements(plan *Plan, b *binder, sc productScope, merchant, hi, asOf string) string {
	source := "mrr_mv"
	groups := sc.unit("m")
	if byPSP(plan) {
		groups += ", m.psp"
		source = `(SELECT l.*, 'psp_' || l.psp_id::text AS psp, l.subscriber_delta AS logo_delta,
           ` + pspMovementKind + ` AS kind,
           l.cause IN ('canceled', 'merchant_canceled') AS voluntary
    FROM (` + pspUnitLines(sc, merchant, hi, asOf) + `) l)`
	} else if byProducts(plan) {
		source = "(" + lineMovements(sc, merchant, hi, asOf) + ")"
	}
	currencies := ""
	if f := plan.Filters["currency"]; f != nil {
		currencies = " AND m.currency = ANY(" + b.arg(f) + ")"
	}
	return `SELECT m.*, ''::text AS currency,
       CASE WHEN m.logo_delta = -1 THEN m.loss_kind
            WHEN m.occurred_at > m.cohort_at OR m.returned THEN 'reactivation'
            ELSE 'new' END AS kind
FROM (
  SELECT m.merchant_id, m.customer_id` + groups + `, m.occurred_at, m.id, m.cause, m.voluntary, m.loss_kind, m.returned, m.cohort_at,
         ((m.active - m.change) > 0)::int AS active_before,
         (m.active > 0)::int - ((m.active - m.change) > 0)::int AS logo_delta
  FROM (
    SELECT m.merchant_id, m.customer_id` + groups + `, m.occurred_at,
           (array_agg(m.id ORDER BY m.currency, m.id))[1] AS id,
           sum(m.logo_delta) AS change,
           sum(sum(m.logo_delta)) OVER (PARTITION BY m.merchant_id, m.customer_id` + groups + ` ORDER BY m.occurred_at) AS active,
           min(m.occurred_at) OVER (PARTITION BY m.merchant_id, m.customer_id` + groups + `) AS cohort_at,
           bool_or(m.kind = 'reactivation' AND m.logo_delta > 0) AS returned,
           (array_agg(m.kind ORDER BY ` + subscriberLossOrder + `))[1] AS loss_kind,
           (array_agg(m.cause ORDER BY ` + subscriberLossOrder + `))[1] AS cause,
           (array_agg(m.voluntary ORDER BY ` + subscriberLossOrder + `))[1] AS voluntary
    FROM ` + source + ` m
    WHERE m.merchant_id = ` + merchant + ` AND m.occurred_at < ` + hi + ` AND m.occurred_at <= ` + asOf + `
      AND m.logo_delta <> 0` + currencies + `
    GROUP BY m.merchant_id, m.customer_id` + groups + `, m.occurred_at
    HAVING sum(m.logo_delta) <> 0
  ) m
) m
WHERE m.logo_delta <> 0`
}

// A simultaneous loss can include both a churn and a correction. Attribute
// the loss to churn when present, then break ties by the recorded movement.
const subscriberLossOrder = "m.logo_delta ASC, (m.kind = 'churn') DESC NULLS LAST, m.currency, m.id"

func compileSubscriberFlow(plan *Plan, merchantID uuid.UUID, spec familySpec, leaves []*Measure) (stmt, error) {
	b := &binder{}
	spec.From = "(" + subscriberMovements(plan, b, bindProducts(plan, b), b.arg(merchantID), b.arg(plan.To), b.arg(plan.AsOf)) + ") m"
	scoped := withoutProducts(plan)
	delete(scoped.Filters, "currency")
	return compileFlow(scoped, merchantID, FamMRRFlows, spec, leaves, b.args...)
}
