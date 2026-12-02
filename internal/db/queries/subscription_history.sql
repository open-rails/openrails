-- name: ListSubscriptionHistory :many
-- Bounded source pages, merged by time/source/id. Every join and source
-- is merchant-scoped. No current subscription values supply historical facts.
WITH changes AS (
    SELECT 1::int AS source, c.id, c.occurred_at AS at, c.occurred_at AS recorded_at,
           c.kind, COALESCE(c.decision, '')::text AS reason,
           COALESCE(c.from_status, '')::text AS from_status, COALESCE(c.to_status, '')::text AS to_status,
           COALESCE(c.cancel_type, '')::text AS cancel_type,
           c.from_current_period_ends_at AS from_period_end, c.to_current_period_ends_at AS to_period_end,
           ''::text AS category, ''::text AS decline_cause, ''::text AS action, ''::text AS observed_via, ''::text AS origin,
           c.operation_id, NULL::uuid AS invoice_id, NULL::uuid AS payment_id,
           NULL::uuid AS renewal_id, NULL::uuid AS payment_method_id, NULL::uuid AS psp_id,
           0::bigint AS amount, ''::text AS currency, 0::int AS attempt,
           COALESCE(c.origin, '')::text AS attribution_origin, COALESCE(c.actor, '')::text AS actor, COALESCE(c.executor, '')::text AS executor,
           c.from_payment_method_id, c.to_payment_method_id, c.from_next_retry_at, c.to_next_retry_at, c.from_last_retry_at, c.to_last_retry_at, c.from_retry_attempts, c.to_retry_attempts, c.from_transient_retries, c.to_transient_retries, c.from_grace_ends_at, c.to_grace_ends_at,
           fp.public_id AS from_price_id, tp.public_id AS to_price_id, c.price_migration_id
    FROM billing.subscription_changes c
    LEFT JOIN billing.prices fp ON fp.merchant_id = c.merchant_id AND fp.id = c.from_price_id
    LEFT JOIN billing.prices tp ON tp.merchant_id = c.merchant_id AND tp.id = c.to_price_id
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.subscription_id = sqlc.arg(subscription_id)::uuid
      AND (sqlc.narg(after_at)::timestamptz IS NULL
           OR (c.occurred_at, 1::int, c.id) < (sqlc.narg(after_at)::timestamptz, sqlc.arg(after_source)::int, sqlc.arg(after_id)::uuid))
    ORDER BY c.occurred_at DESC, c.id DESC LIMIT sqlc.arg(row_limit)::int
), attempts AS (
    SELECT 2::int AS source, a.id, a.attempted_at AS at, a.created_at AS recorded_at,
           a.kind, COALESCE(a.reason, '')::text AS reason,
           ''::text AS from_status, ''::text AS to_status, ''::text AS cancel_type,
           NULL::timestamptz AS from_period_end, NULL::timestamptz AS to_period_end,
           a.outcome AS category, COALESCE(a.decline_cause, '')::text AS decline_cause, COALESCE(a.action, '')::text AS action, a.observed_via, a.source AS origin,
           a.provider_intent_id AS operation_id, a.invoice_id, a.payment_id,
           CASE WHEN a.renewal_due_at IS NOT NULL THEN md5('renewal:' || a.subscription_id::text || ':' || extract(epoch FROM a.renewal_due_at)::text)::uuid END AS renewal_id,
           a.payment_method_id,
           a.psp_id, a.amount, COALESCE(a.currency, '')::text AS currency, 0::int AS attempt,
           ''::text AS attribution_origin, ''::text AS actor, ''::text AS executor,
           NULL::uuid AS from_payment_method_id, NULL::uuid AS to_payment_method_id, NULL::timestamptz AS from_next_retry_at, NULL::timestamptz AS to_next_retry_at, NULL::timestamptz AS from_last_retry_at, NULL::timestamptz AS to_last_retry_at, NULL::int AS from_retry_attempts, NULL::int AS to_retry_attempts, NULL::int AS from_transient_retries, NULL::int AS to_transient_retries, NULL::timestamptz AS from_grace_ends_at, NULL::timestamptz AS to_grace_ends_at,
           NULL::text AS from_price_id, NULL::text AS to_price_id, NULL::uuid AS price_migration_id
    FROM billing.payment_attempts a
    WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.subscription_id = sqlc.arg(subscription_id)::uuid
      AND (sqlc.narg(after_at)::timestamptz IS NULL
           OR (a.attempted_at, 2::int, a.id) < (sqlc.narg(after_at)::timestamptz, sqlc.arg(after_source)::int, sqlc.arg(after_id)::uuid))
    ORDER BY a.attempted_at DESC, a.id DESC LIMIT sqlc.arg(row_limit)::int
), operations AS (
    SELECT 3::int AS source, l.id, l.occurred_at AS at, l.occurred_at AS recorded_at,
           COALESCE(l.changes->>'kind', '')::text AS kind, COALESCE(l.changes->>'reason_code', '')::text AS reason,
           ''::text AS from_status, ''::text AS to_status, ''::text AS cancel_type,
           NULL::timestamptz AS from_period_end, NULL::timestamptz AS to_period_end,
           l.action AS category, ''::text AS decline_cause, ''::text AS action, ''::text AS observed_via, ''::text AS origin,
           l.operation_id, NULL::uuid AS invoice_id, NULL::uuid AS payment_id,
           NULL::uuid AS renewal_id, NULL::uuid AS payment_method_id, l.psp_id,
           0::bigint AS amount, ''::text AS currency, COALESCE((l.changes->>'attempt')::int, 0) AS attempt,
           COALESCE(l.changes->>'origin', '')::text AS attribution_origin,
           (CASE WHEN l.actor ~ '^(staff|customer):' THEN substr(l.actor, strpos(l.actor, ':') + 1) ELSE '' END)::text AS actor,
           COALESCE(l.changes->>'executor', '')::text AS executor,
           NULL::uuid AS from_payment_method_id, NULL::uuid AS to_payment_method_id, NULL::timestamptz AS from_next_retry_at, NULL::timestamptz AS to_next_retry_at, NULL::timestamptz AS from_last_retry_at, NULL::timestamptz AS to_last_retry_at, NULL::int AS from_retry_attempts, NULL::int AS to_retry_attempts, NULL::int AS from_transient_retries, NULL::int AS to_transient_retries, NULL::timestamptz AS from_grace_ends_at, NULL::timestamptz AS to_grace_ends_at,
           NULL::text AS from_price_id, NULL::text AS to_price_id, NULL::uuid AS price_migration_id
    FROM billing.operation_log l
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.subscription_id = sqlc.arg(subscription_id)::uuid
      AND (sqlc.narg(after_at)::timestamptz IS NULL
           OR (l.occurred_at, 3::int, l.id) < (sqlc.narg(after_at)::timestamptz, sqlc.arg(after_source)::int, sqlc.arg(after_id)::uuid))
    ORDER BY l.occurred_at DESC, l.id DESC LIMIT sqlc.arg(row_limit)::int
)
SELECT * FROM changes
UNION ALL SELECT * FROM attempts
UNION ALL SELECT * FROM operations
ORDER BY at DESC, source DESC, id DESC LIMIT sqlc.arg(row_limit)::int;
