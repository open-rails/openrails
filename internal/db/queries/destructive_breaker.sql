-- The destructive-action breaker counts each action once, from its own
-- record, on the application's clock: an admitted command
-- (destructive_actions, erasures aside; one whatever its targets), a
-- customer's own cancel (its status change), a customer's own card removal
-- (its provider operation's admitted_at), and an irreversible provider write
-- no admitted command owns, once sent. Pending commands count in both windows.
-- A verified configuration save spends at the attempt, even when readback is late.

-- name: BreakerMerchantSpend :one
WITH spent AS (
 SELECT 1 AS units, admitted_at AS at, true AS pending FROM billing.destructive_actions
 WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND kind<>'erase_contact'
   AND (state IN ('started','uncertain') OR (state='reserved' AND admitted_at>=sqlc.arg(reserved_since)::timestamptz))
 UNION ALL
 SELECT 1, CASE WHEN kind='configuration_change' THEN started_at ELSE greatest(admitted_at,finished_at) END, false FROM billing.destructive_actions
 WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND kind<>'erase_contact' AND state='succeeded'
   AND greatest(admitted_at,finished_at)>=sqlc.arg(day_since)::timestamptz
   AND (kind<>'configuration_change' OR started_at>=sqlc.arg(day_since)::timestamptz)
 UNION ALL
 SELECT 1, occurred_at, false FROM billing.subscription_changes
 WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND kind='status' AND origin='user' AND occurred_at>=sqlc.arg(day_since)::timestamptz
   AND ((to_status='ended' AND from_status IS DISTINCT FROM 'ended' AND decision IS DISTINCT FROM 'period_ended')
        OR (to_status<>'ended' AND end_reason IS NOT NULL AND decision='cancel'))
 UNION ALL
 SELECT 1, admitted_at, false FROM billing.actions
 WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND admitted_at>=sqlc.arg(day_since)::timestamptz
 UNION ALL
 SELECT 1, coalesce(executed_at,updated_at), false FROM billing.actions
 WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND destructive_action_id IS NULL AND irreversible AND updated_at>=sqlc.arg(day_since)::timestamptz
   AND origin<>'user' AND intent_type=ANY(sqlc.arg(write_types)::text[])
   AND NOT (intent_type='method_delete' AND origin='system' AND actor IN ('openrails:automation|retention','openrails:automation|merchant_purge'))
   AND (
           (executed_at IS NOT NULL AND executed_at>=sqlc.arg(day_since)::timestamptz)
        OR status IN ('unknown_needs_verify','failed_retryable','failed_terminal')
        OR (status='in_flight' AND sent_attempt=attempts))
)
SELECT coalesce(sum(units) FILTER (WHERE pending OR at>=sqlc.arg(hour_since)::timestamptz),0)::bigint AS hourly,
 coalesce(sum(units),0)::bigint AS daily FROM spent;

-- name: BreakerDeploymentSpend :one
WITH spent AS (
 SELECT 1 AS units, admitted_at AS at, true AS pending FROM billing.destructive_actions
 WHERE kind<>'erase_contact'
   AND (state IN ('started','uncertain') OR (state='reserved' AND admitted_at>=sqlc.arg(reserved_since)::timestamptz))
 UNION ALL
 SELECT 1, CASE WHEN kind='configuration_change' THEN started_at ELSE greatest(admitted_at,finished_at) END, false FROM billing.destructive_actions
 WHERE kind<>'erase_contact' AND state='succeeded'
   AND greatest(admitted_at,finished_at)>=sqlc.arg(day_since)::timestamptz
   AND (kind<>'configuration_change' OR started_at>=sqlc.arg(day_since)::timestamptz)
 UNION ALL
 SELECT 1, occurred_at, false FROM billing.subscription_changes
 WHERE kind='status' AND origin='user' AND occurred_at>=sqlc.arg(day_since)::timestamptz
   AND ((to_status='ended' AND from_status IS DISTINCT FROM 'ended' AND decision IS DISTINCT FROM 'period_ended')
        OR (to_status<>'ended' AND end_reason IS NOT NULL AND decision='cancel'))
 UNION ALL
 SELECT 1, admitted_at, false FROM billing.actions
 WHERE admitted_at>=sqlc.arg(day_since)::timestamptz
 UNION ALL
 SELECT 1, coalesce(executed_at,updated_at), false FROM billing.actions
 WHERE destructive_action_id IS NULL AND irreversible AND updated_at>=sqlc.arg(day_since)::timestamptz
   AND origin<>'user' AND intent_type=ANY(sqlc.arg(write_types)::text[])
   AND NOT (intent_type='method_delete' AND origin='system' AND actor IN ('openrails:automation|retention','openrails:automation|merchant_purge'))
   AND (
           (executed_at IS NOT NULL AND executed_at>=sqlc.arg(day_since)::timestamptz)
        OR status IN ('unknown_needs_verify','failed_retryable','failed_terminal')
        OR (status='in_flight' AND sent_attempt=attempts))
)
SELECT coalesce(sum(units) FILTER (WHERE pending OR at>=sqlc.arg(hour_since)::timestamptz),0)::bigint AS hourly,
 coalesce(sum(units),0)::bigint AS daily FROM spent;

-- Decline cleanups (the vaults of declined cards) spend an allowance of their
-- own, so a card-testing flood cannot exhaust the actions' quota.
-- name: BreakerCleanupSpend :one
SELECT count(*) FILTER (WHERE coalesce(executed_at,updated_at)>=sqlc.arg(hour_since)::timestamptz OR status='in_flight')::bigint AS hourly,
 count(*)::bigint AS daily
FROM billing.actions
WHERE (sqlc.narg(merchant_id)::uuid IS NULL OR merchant_id=sqlc.narg(merchant_id)::uuid)
  AND destructive_action_id IS NULL AND irreversible AND intent_type=ANY(sqlc.arg(cleanup_types)::text[]) AND updated_at>=sqlc.arg(day_since)::timestamptz
  AND ((executed_at IS NOT NULL AND executed_at>=sqlc.arg(day_since)::timestamptz)
    OR status IN ('unknown_needs_verify','failed_retryable','failed_terminal')
    OR (status='in_flight' AND sent_attempt=attempts));

-- Whether some active merchant has at least `required` active customers,
-- reading only as many as that decides.
-- name: DestructiveAnyMerchantActivityAtLeast :one
SELECT EXISTS (
 SELECT 1 FROM (
  SELECT s.merchant_id,s.customer_id FROM billing.subscriptions s
  JOIN billing.prices p ON p.merchant_id=s.merchant_id AND p.id=s.price_id
  JOIN billing.merchants m ON m.id=s.merchant_id
  WHERE s.status IN ('active','past_due') AND s.deleted_at IS NULL AND p.amount>0
    AND m.deleted_at IS NULL AND m.status='active'
  UNION
  SELECT p.merchant_id,p.customer_id FROM billing.payments p
  JOIN billing.merchants m ON m.id=p.merchant_id
  WHERE p.occurred_at>=sqlc.arg(since)::timestamptz AND p.reversal_kind IS NULL
    AND p.amount>0 AND p.deleted_at IS NULL
    AND m.deleted_at IS NULL AND m.status='active'
 ) active GROUP BY merchant_id HAVING count(*)>=sqlc.arg(required)::bigint
)::boolean AS reached;

-- The breaker's admission of a customer's own card removal, on the
-- application's clock; a retry keeps the first.
-- name: StampActionAdmission :exec
UPDATE billing.actions SET admitted_at=sqlc.arg(at)::timestamptz
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid AND admitted_at IS NULL;
