-- name: NotificationFactExists :one
-- Erased facts still own their deduplication identity.
SELECT EXISTS (SELECT 1 FROM billing.eventlog_events
               WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::text)::boolean AS found;

-- name: TransactionStartedAt :one
-- When the transaction began: a fact's time when its caller names none.
SELECT transaction_timestamp()::timestamptz AS started_at;

-- name: GetNoticeFact :one
-- A customer fact as its notice and message jobs deliver it: recorded_at is
-- the notice's sequence, and read_at less recorded_at its age, both on the
-- database's clock; customer_erased, that its customer's erasure is on the
-- log, which erased every fact before it. An erased or pruned fact delivers
-- nothing.
SELECT e.event_type, e.occurred_at, e.recorded_at, clock_timestamp()::timestamptz AS read_at, e.subject_id::text AS customer_id, e.data,
  EXISTS (SELECT 1 FROM billing.eventlog_events x WHERE x.merchant_id = e.merchant_id AND x.subject_id = e.subject_id
    AND x.event_type = 'customer.erased' AND x.source = 'host' AND x.subject_type = 'customer')::boolean AS customer_erased
FROM billing.eventlog_events e
WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid AND e.id = sqlc.arg(id)::text
  AND e.source = 'notification' AND e.subject_type = 'customer' AND e.erased_at IS NULL;

-- name: GetErasureFact :one
-- A customer's erasure as its notice job withdraws the customer's notices:
-- recorded_at is their withdrawals' sequence, past every notice its facts made;
-- read_at less recorded_at its age.
SELECT recorded_at, clock_timestamp()::timestamptz AS read_at, subject_id::text AS customer_id FROM billing.eventlog_events
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::text
  AND source = 'host' AND event_type = 'customer.erased' AND subject_type = 'customer';

-- name: ListNoticeChanges :many
-- A customer's facts that may change one notice, newest first: facts of its
-- kind and its updates and resolutions, naming its subscription or invoice
-- (by public id). The caller maps each to the notice it changes.
SELECT id, event_type, data FROM billing.eventlog_events
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subject_id = sqlc.arg(customer_id)::uuid::text
  AND source = 'notification' AND subject_type = 'customer' AND erased_at IS NULL
  AND (event_type = sqlc.arg(kind)::text OR (event_type IN ('notice_updated', 'notice_resolved') AND data->>'notice_kind' = sqlc.arg(kind)::text))
  AND (data->>'subscription_id' = sqlc.arg(subject)::text OR data->>'invoice_id' = sqlc.arg(subject)::text)
ORDER BY position DESC
LIMIT 20;

-- name: GetNotificationFactForDelivery :one
-- An erased or pruned fact has no customer-visible payload to send.
SELECT data, occurred_at FROM billing.eventlog_events
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::text AND erased_at IS NULL;

-- The access ledger, rather than billing status, determines whether stopping a
-- subscription actually ended membership. A future grant after a gap does not
-- mean that access remains active now.
-- name: SubscriptionNotificationAccess :one
SELECT COALESCE(bool_or(starts_at <= sqlc.arg(at_time)::timestamptz AND closes_at > sqlc.arg(at_time)::timestamptz), false)::boolean AS retained,
       CASE WHEN bool_or(starts_at <= sqlc.arg(at_time)::timestamptz AND closes_at = 'infinity'::timestamptz) THEN '0001-01-01 00:00:00+00'::timestamptz
            ELSE COALESCE(max(closes_at) FILTER (WHERE starts_at <= sqlc.arg(at_time)::timestamptz AND closes_at > sqlc.arg(at_time)::timestamptz), '0001-01-01 00:00:00+00'::timestamptz) END::timestamptz AS retained_until,
       COALESCE(max(closes_at) FILTER (WHERE closes_at <= sqlc.arg(at_time)::timestamptz), '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS closed_at
FROM (
    SELECT starts_at, LEAST(COALESCE(ends_at, 'infinity'::timestamptz), COALESCE(revoked_at, 'infinity'::timestamptz)) AS closes_at
    FROM billing.product_access access
    WHERE access.merchant_id = sqlc.arg(merchant_id)::uuid AND access.customer_id = sqlc.arg(customer_id)::uuid
      AND access.deleted_at IS NULL
      AND access.product_id IN (
          SELECT owned.product_id FROM billing.product_access owned
          WHERE owned.merchant_id = access.merchant_id AND owned.customer_id = access.customer_id
            AND owned.source_type IN ('subscription', 'grace') AND owned.source_id = sqlc.arg(subscription_id)::text
            AND owned.deleted_at IS NULL
      )
) AS windows;

-- name: PremiumEndedNotificationExistsSince :one
SELECT EXISTS(SELECT 1 FROM billing.eventlog_events WHERE merchant_id=sqlc.arg(merchant_id)::uuid
AND subject_id=sqlc.arg(customer_id)::uuid::text AND event_type='premium_ended' AND source='notification'
AND data->>'product_id'=sqlc.arg(product_id)::text
AND occurred_at>=sqlc.arg(since)::timestamptz)::boolean AS found;

-- name: ActiveCustomerSubscriptionExists :one
SELECT EXISTS (SELECT 1 FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(subscription_id)::uuid AND status = 'active')::boolean AS active;

-- name: ListRestoredProductSubscriptions :many
-- The customer's subscriptions to subscription_id's product, itself
-- included, whose access is live at at_time.
SELECT prior.id FROM billing.subscriptions prior
JOIN billing.subscriptions current ON current.merchant_id = prior.merchant_id
 AND current.customer_id = prior.customer_id AND current.product_id = prior.product_id
WHERE current.merchant_id = sqlc.arg(merchant_id)::uuid AND current.customer_id = sqlc.arg(customer_id)::uuid
  AND current.id = sqlc.arg(subscription_id)::uuid
  AND EXISTS (SELECT 1 FROM billing.product_access access WHERE access.merchant_id = prior.merchant_id
   AND access.customer_id = prior.customer_id AND access.product_id = prior.product_id
   AND access.deleted_at IS NULL AND access.starts_at <= sqlc.arg(at_time)::timestamptz
   AND LEAST(COALESCE(access.ends_at, 'infinity'), COALESCE(access.revoked_at, 'infinity')) > sqlc.arg(at_time)::timestamptz)
ORDER BY prior.id;
