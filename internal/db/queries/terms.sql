-- A provider-run subscription's terms are its row's (terms_*) and those its
-- terms changes replaced, each in force until its change took effect (before
-- the first, the first): its terms at a due are the earliest terms change
-- taking effect after it, else the row's, while they bill its price.

-- name: AcceptSubscriptionTerms :exec
-- The subscription's terms become these; those they replace are a terms
-- change taking effect at their first due.
WITH replaced AS (
    INSERT INTO billing.subscription_changes (merchant_id, subscription_id, kind, occurred_at, from_source, from_price_id, from_amount, from_currency,
        from_cadence_hours, from_cadence_months, from_anchor_at, from_due_at, to_due_at)
    SELECT merchant_id, id, 'terms', sqlc.arg(now)::timestamptz, terms_source, terms_price_id, terms_amount, terms_currency,
        terms_cadence_hours, terms_cadence_months, terms_anchor_at, terms_due_at, sqlc.arg(due_at)::timestamptz
    FROM billing.subscriptions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(subscription_id)::uuid AND terms_source IS NOT NULL
)
UPDATE billing.subscriptions SET terms_source = sqlc.arg(source)::text, terms_price_id = sqlc.arg(price_id)::uuid,
    terms_amount = sqlc.arg(amount)::bigint, terms_currency = sqlc.arg(currency)::text, terms_cadence_hours = sqlc.arg(cadence_hours)::integer,
    terms_cadence_months = sqlc.arg(cadence_months)::integer, terms_anchor_at = sqlc.arg(anchor_at)::timestamptz, terms_due_at = sqlc.arg(due_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(subscription_id)::uuid;

-- name: ListSubscriptionTerms :many
-- The named subscriptions' terms in the order they govern.
SELECT c.subscription_id, c.from_source::text AS source, c.from_price_id::uuid AS price_id, c.from_amount::bigint AS amount,
       c.from_currency::text AS currency, c.from_cadence_hours::integer AS cadence_hours, c.from_cadence_months::integer AS cadence_months,
       c.from_anchor_at::timestamptz AS anchor_at, c.from_due_at::timestamptz AS from_due_at, c.to_due_at, c.id
FROM billing.subscription_changes c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[]) AND c.kind = 'terms'
UNION ALL
SELECT s.id, s.terms_source, s.terms_price_id, s.terms_amount, s.terms_currency, s.terms_cadence_hours, s.terms_cadence_months, s.terms_anchor_at, s.terms_due_at, NULL, s.id
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(subscription_ids)::uuid[]) AND s.terms_source IS NOT NULL
ORDER BY subscription_id, to_due_at NULLS LAST, id;

-- name: GetSubscriptionLastLine :one
-- The subscription's latest invoice line of the product: what its renewals
-- name and grant.
SELECT l.* FROM billing.invoice_lines l
JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.subscription_id = sqlc.arg(subscription_id)::uuid
  AND l.product_id = sqlc.arg(product_id)::uuid AND l.source IS NULL
ORDER BY o.created_at DESC, l.position DESC LIMIT 1;

-- name: ListOpenIncidentSubjects :many
-- The subjects of the merchant's open incidents of a type that begin with
-- prefix, the prefix taken off.
SELECT substr(subject, length(sqlc.arg(prefix)::text) + 1)::text AS subject FROM billing.incidents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND type = sqlc.arg(type)::text AND state = 'open'
  AND left(subject, length(sqlc.arg(prefix)::text)) = sqlc.arg(prefix)::text
ORDER BY subject;

-- name: ListPriceTermsSubscriptions :many
-- A price's live subscriptions with provider terms.
SELECT id, psp_id, quantity FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND price_id = sqlc.arg(price_id)::uuid AND deleted_at IS NULL
  AND status <> 'canceled' AND NOT cancel_at_period_end AND terms_source IS NOT NULL
ORDER BY id;

-- name: HasNoLiveProviderSchedule :one
-- Reports whether a subscription without accepted terms has already been
-- confirmed by its provider to hold no live recurring billing schedule: a
-- canceled subscription, a pending reconcile_apply cancel with RemoteGone=true,
-- or an open unproven subscription.terms finding stating the schedule is paused.
SELECT (
    EXISTS (
        SELECT 1
        FROM billing.subscriptions s
        WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
          AND s.id = sqlc.arg(subscription_id)::uuid
          AND s.status = 'canceled'
    )
    OR EXISTS (
        SELECT 1
        FROM billing.actions a
        WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
          AND a.subscription_id = sqlc.arg(subscription_id)::uuid
          AND a.intent_type = 'reconcile_apply'
          AND a.status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify')
          AND a.payload ->> 'kind' = 'apply_decision'
          AND a.payload -> 'decision' ->> 'Kind' = 'cancel'
          AND a.payload -> 'decision' ->> 'RemoteGone' = 'true'
    )
    OR EXISTS (
        SELECT 1
        FROM billing.incident_items ii
        WHERE ii.merchant_id = sqlc.arg(merchant_id)::uuid
          AND ii.type = 'subscription.terms'
          AND ii.key = 'subscription:' || sqlc.arg(subscription_id)::uuid::text
          AND ii.cleared_at IS NULL
          AND ii.body ->> 'reason' = sqlc.arg(paused_reason)::text
    )
)::boolean AS no_live_schedule;
