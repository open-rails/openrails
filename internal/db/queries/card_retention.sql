-- Automated dead-card vault retention evaluation, scheduling, retired
-- credentials, daily budget accounting, and platform-only merchant purge.

-- name: SchedulePaymentMethodRetentionEarlier :execrows
-- Pulls retention_due_at earlier (e.g. on a confirmed stolen/fraud decline)
-- without touching updated_at so prior close timestamps remain intact.
UPDATE billing.payment_methods
SET retention_due_at = LEAST(retention_due_at, sqlc.arg(due_at)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND erased_at IS NULL
  AND status IN ('active', 'closed')
  AND custodian <> 'stripe'
  AND (retention_due_at IS NULL OR retention_due_at > sqlc.arg(due_at)::timestamptz);

-- name: SetPaymentMethodRetentionDueAt :execrows
-- Reschedules or clears retention_due_at during lazy evaluation without
-- modifying updated_at.
UPDATE billing.payment_methods
SET retention_due_at = sqlc.narg(due_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND erased_at IS NULL;

-- CROSS-MERCHANT: due-work scan over payment_methods_retention_due_idx.
-- name: ListDueCardRetentionPaymentMethods :many
SELECT retention_due_at::timestamptz AS retention_due_at, merchant_id, id
FROM billing.payment_methods
WHERE erased_at IS NULL
  AND erasure_operation_id IS NULL
  AND retention_due_at IS NOT NULL
  AND retention_due_at <= sqlc.arg(now)::timestamptz
  AND (
      sqlc.narg(after_due_at)::timestamptz IS NULL
      OR (retention_due_at, merchant_id, id) > (sqlc.narg(after_due_at)::timestamptz, sqlc.arg(after_merchant_id)::uuid, sqlc.arg(after_id)::uuid)
  )
ORDER BY retention_due_at, merchant_id, id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListMerchantDueCardRetentionPaymentMethods :many
-- Single-merchant due-work scan for read-only preview.
SELECT id
FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND erased_at IS NULL
  AND erasure_operation_id IS NULL
  AND retention_due_at IS NOT NULL
  AND retention_due_at <= sqlc.arg(now)::timestamptz
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListNMIScheduleDependentMethods :many
-- A known billed vault is a dependency even across customers and local card
-- links. An unread schedule with neither a link nor a known vault holds its
-- customer's cards until an exact, current absence probe qualifies.
SELECT pm.id FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pm.id = ANY(sqlc.arg(ids)::uuid[])
  AND pm.custodian = 'nmi'
  AND EXISTS (
    SELECT 1 FROM billing.subscriptions sub
    LEFT JOIN billing.provider_schedules ps ON ps.merchant_id = sub.merchant_id AND ps.psp_id = sub.psp_id
      AND ps.rail_subscription_key = sub.rail_subscription_key
    WHERE sub.merchant_id = pm.merchant_id AND sub.customer_id = pm.customer_id AND sub.psp_id = pm.psp_id
      AND sub.deleted_at IS NULL AND ps.remote_customer_ref IS NULL
      AND sub.collection_policy = 'nmi_schedule' AND sub.payment_method_id IS NULL
      AND sub.status IN ('active', 'past_due') AND NOT sub.cancel_at_period_end
      AND (sub.provider_read_at IS NULL OR (ps.status = 'absent' AND ps.observed_at >= sub.provider_read_at))
      AND (
          ps.status = 'absent' AND ps.observation_source = 'probe'
          AND ps.observed_at >= GREATEST(sub.created_at, sqlc.arg(now)::timestamptz - INTERVAL '24 hours')
          AND ps.observed_at <= sqlc.arg(now)::timestamptz
          AND NOT EXISTS (
              SELECT 1 FROM billing.psps p
              WHERE p.merchant_id = ps.merchant_id AND p.id = ps.psp_id
                AND p.credentials_validated_at > ps.observed_at
          )
          AND NOT EXISTS (
              SELECT 1 FROM billing.psp_reads r
              WHERE r.merchant_id = sub.merchant_id AND r.subscription_id = sub.id
                AND (r.blocked_by IS NOT NULL OR (r.last_error IS NOT NULL AND r.last_read_at >= ps.observed_at))
          )
          AND NOT EXISTS (
              SELECT 1 FROM billing.incidents i
              JOIN billing.incident_items item ON item.incident_id = i.id
              WHERE i.merchant_id = sub.merchant_id AND i.psp_id = sub.psp_id
                AND i.type = 'provider.unapplied' AND i.subject = 'psp_read_unreadable'
                AND item.key = 'subscription:' || sub.id::text AND item.last_seen_at >= ps.updated_at
          )
      ) IS NOT TRUE
    UNION ALL
    SELECT 1 FROM billing.provider_schedules ps
    JOIN billing.subscriptions sub ON sub.merchant_id = ps.merchant_id AND sub.psp_id = ps.psp_id
      AND sub.rail_subscription_key = ps.rail_subscription_key AND sub.deleted_at IS NULL
    WHERE ps.merchant_id = pm.merchant_id AND ps.psp_id = pm.psp_id AND ps.remote_customer_ref = pm.rail_customer_ref
      AND sub.collection_policy = 'nmi_schedule'
      AND (ps.status IN ('active', 'past_due', 'paused')
           OR (ps.status = 'absent' AND sub.status IN ('active', 'past_due')))
    UNION ALL
    SELECT 1 FROM billing.subscriptions sub
    JOIN LATERAL (
        SELECT a.executed_at, a.result_evidence->>'new_vault_id' AS vault
        FROM billing.actions a
        WHERE a.merchant_id = sub.merchant_id AND a.subscription_id = sub.id AND a.psp_id = sub.psp_id
          AND a.intent_type = 'nmi_payment_source_update' AND a.status = 'succeeded'
        ORDER BY a.executed_at DESC, a.id DESC LIMIT 1
    ) swap ON swap.vault = pm.rail_customer_ref
    LEFT JOIN billing.provider_schedules ps ON ps.merchant_id = sub.merchant_id AND ps.psp_id = sub.psp_id
      AND ps.rail_subscription_key = sub.rail_subscription_key
    WHERE sub.merchant_id = pm.merchant_id AND sub.customer_id = pm.customer_id AND sub.psp_id = pm.psp_id
      AND sub.deleted_at IS NULL AND sub.collection_policy = 'nmi_schedule'
      AND (sub.status IN ('active', 'past_due') OR ps.status IN ('active', 'past_due', 'paused'))
      -- A vaultless observation can advance the mirror's timestamp without
      -- supplying a new vault. Require positive evidence for a new vault.
      AND (ps.observed_at IS NULL OR ps.observed_at < swap.executed_at
           OR (ps.status <> 'canceled' AND NOT EXISTS (
               SELECT 1 FROM billing.provider_schedule_observations o
               WHERE o.merchant_id = ps.merchant_id AND o.psp_id = ps.psp_id
                 AND o.rail_subscription_key = ps.rail_subscription_key
                 AND o.observed_at > swap.executed_at
                 AND o.remote_customer_ref = ps.remote_customer_ref
                 AND o.status IN ('active', 'past_due', 'paused')
           )))
);

-- name: LoadCardRetentionFacts :many
-- Batched card facts for lazy dead-card retention evaluation.
SELECT
    pm.id,
    pm.merchant_id,
    pm.customer_id,
    pm.rail,
    pm.custodian,
    pm.card_vault_id,
    pm.psp_id,
    pm.rail_customer_ref,
    pm.rail_method_ref,
    pm.card_brand,
    pm.card_last4,
    pm.card_exp_month,
    pm.card_exp_year,
    pm.status,
    pm.card_changed_at,
    pm.created_at,
    pm.updated_at,
    pm.retention_due_at,
    pm.vault_environment,
    pm.network_token_id,
    pm.charge_via,
    COALESCE(c.environment, p.environment, '')::text AS active_vault_environment,
    COALESCE(
        (SELECT max(m.ended_at)
         FROM billing.mandates m
         WHERE m.merchant_id = pm.merchant_id
           AND m.payment_method_id = pm.id
           AND m.end_reason = 'closed'),
        pm.updated_at
    )::timestamptz AS closed_at,
    COALESCE(ld.attempted_at, '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS last_decline_at,
    COALESCE(ld.reason, '')::text AS last_decline_reason,
    COALESCE(
        GREATEST(
            (SELECT max(a.attempted_at)
             FROM billing.payment_attempts a
             WHERE a.merchant_id = pm.merchant_id
               AND a.payment_method_id = pm.id
               AND a.outcome = 'approved'),
            (SELECT max(pay.occurred_at)
             FROM billing.payments pay
             WHERE pay.merchant_id = pm.merchant_id
               AND pay.payment_method_id = pm.id
               AND pay.reversal_kind IS NULL
               AND pay.deleted_at IS NULL)
        ),
        '0001-01-01 00:00:00+00'::timestamptz
    )::timestamptz AS last_approved_at,
    COALESCE(
        GREATEST(
            (SELECT max(COALESCE(s.ended_at, s.canceled_at, s.updated_at))
             FROM billing.subscriptions s
             WHERE s.merchant_id = pm.merchant_id
               AND s.payment_method_id = pm.id
               AND s.status = 'ended'
               AND s.deleted_at IS NULL),
            (SELECT max(m.ended_at)
             FROM billing.mandates m
             WHERE m.merchant_id = pm.merchant_id
               AND m.payment_method_id = pm.id
               AND m.ended_at IS NOT NULL)
        ),
        '0001-01-01 00:00:00+00'::timestamptz
    )::timestamptz AS last_dependency_ended_at,
    EXISTS (
        SELECT 1
        FROM billing.subscriptions s
        LEFT JOIN billing.customers cu
            ON cu.merchant_id = s.merchant_id
           AND cu.id = s.customer_id
           AND s.payment_method_id IS NULL
           AND s.price_id IS NOT NULL
           AND s.card_subscription
        WHERE s.merchant_id = pm.merchant_id
          AND COALESCE(s.payment_method_id, cu.default_payment_method_id) = pm.id
          AND s.deleted_at IS NULL
          AND NOT s.cancel_at_period_end
          AND s.status IN ('active', 'past_due')
    )::boolean AS has_live_subscription,
    EXISTS (
        SELECT 1
        FROM billing.actions a
        JOIN billing.subscriptions s ON s.merchant_id = a.merchant_id AND s.id = a.subscription_id
        LEFT JOIN billing.customers cu
            ON cu.merchant_id = s.merchant_id
           AND cu.id = s.customer_id
           AND s.payment_method_id IS NULL
           AND s.price_id IS NOT NULL
           AND s.card_subscription
        WHERE a.merchant_id = pm.merchant_id
          AND a.intent_type = 'provider_cancel'
          AND a.status = ANY (ARRAY['pending'::text, 'in_flight'::text, 'failed_retryable'::text, 'unknown_needs_verify'::text])
          AND s.deleted_at IS NULL
          AND COALESCE(s.payment_method_id, cu.default_payment_method_id) = pm.id
    )::boolean AS has_unresolved_provider_stop,
    EXISTS (
        SELECT 1
        FROM billing.mandates m
        WHERE m.merchant_id = pm.merchant_id
          AND m.payment_method_id = pm.id
          AND m.kind IN ('recurring', 'unscheduled')
          AND m.status IN ('active', 'requires_reconsent')
    )::boolean AS has_live_mandate,
    EXISTS (
        SELECT 1
        FROM billing.customers cu
        WHERE cu.merchant_id = pm.merchant_id
          AND cu.default_payment_method_id = pm.id
    )::boolean AS is_customer_default,
    (
        EXISTS (
            SELECT 1
            FROM billing.actions ri
            WHERE ri.merchant_id = pm.merchant_id
              AND ri.status = ANY (ARRAY['pending'::text, 'in_flight'::text, 'failed_retryable'::text, 'unknown_needs_verify'::text])
              AND (ri.payment_method_id = pm.id
                   OR (CASE WHEN ri.intent_type = 'initial_membership' THEN ri.payload->'terms'->>'payment_method_id' ELSE ri.payload->>'payment_method_id' END) = pm.id::text
                   OR (ri.intent_type = 'nmi_payment_source_update'
                       AND pm.id::text IN (ri.payload->>'new_payment_method_id', ri.payload->>'old_payment_method_id')))
        )
        OR EXISTS (
            SELECT 1
            FROM billing.actions ri
            JOIN billing.subscriptions s ON s.merchant_id = ri.merchant_id AND s.id = ri.subscription_id
            LEFT JOIN billing.customers cu
                ON cu.merchant_id = s.merchant_id
               AND cu.id = s.customer_id
               AND s.payment_method_id IS NULL
               AND s.price_id IS NOT NULL
               AND s.card_subscription
            WHERE ri.merchant_id = pm.merchant_id
              AND COALESCE(s.payment_method_id, cu.default_payment_method_id) = pm.id
              AND s.deleted_at IS NULL
              AND ri.status = ANY (ARRAY['in_flight'::text, 'unknown_needs_verify'::text])
        )
    )::boolean AS has_pending_operation,
    (
        EXISTS (
            SELECT 1
            FROM billing.invoices i
            WHERE i.merchant_id = pm.merchant_id
              AND i.payment_method_id = pm.id
              AND i.status = 'open'
              AND i.payment_status IN ('processing', 'requires_action')
        )
        OR EXISTS (
            SELECT 1
            FROM billing.checkout_sessions cs
            WHERE cs.merchant_id = pm.merchant_id
              AND cs.payment_method_id = pm.id
              AND cs.status = 'open'
        )
    )::boolean AS has_open_payable,
    (
        EXISTS (
            SELECT 1
            FROM billing.actions a
            JOIN billing.payments pay ON pay.merchant_id = a.merchant_id AND pay.id = a.payment_id
            WHERE a.merchant_id = pm.merchant_id
              AND a.intent_type = 'refund'
              AND a.status = ANY (ARRAY['pending'::text, 'in_flight'::text, 'failed_retryable'::text, 'unknown_needs_verify'::text])
              AND pay.payment_method_id = pm.id
        )
        OR EXISTS (
            SELECT 1
            FROM billing.payments r
            JOIN billing.payments orig ON orig.merchant_id = r.merchant_id AND orig.id = r.refunded_payment_id
            WHERE r.merchant_id = pm.merchant_id
              AND r.reversal_kind = 'refund'
              AND r.status = 'pending'
              AND r.deleted_at IS NULL
              AND orig.payment_method_id = pm.id
        )
    )::boolean AS has_unresolved_refund,
    (CASE WHEN pm.psp_id IS NOT NULL AND pm.rail_customer_ref IS NOT NULL THEN
        (SELECT count(*)
         FROM billing.payment_methods other
         WHERE other.merchant_id = pm.merchant_id
           AND other.psp_id = pm.psp_id
           AND other.rail_customer_ref = pm.rail_customer_ref
           AND other.erased_at IS NULL
           AND other.id <> pm.id)
     ELSE 0 END)::bigint AS native_vault_aliases,
    (CASE WHEN pm.psp_id IS NULL AND pm.rail_method_ref IS NOT NULL THEN
        (SELECT count(*)
         FROM billing.payment_methods other
         WHERE other.merchant_id = pm.merchant_id
           AND other.card_vault_id = pm.card_vault_id
           AND other.rail_method_ref = pm.rail_method_ref
           AND other.erased_at IS NULL
           AND other.id <> pm.id)
     ELSE 0 END)::bigint AS custodian_aliases
FROM billing.payment_methods pm
JOIN billing.card_vaults c ON c.merchant_id = pm.merchant_id AND c.id = pm.card_vault_id
LEFT JOIN billing.psps p ON p.merchant_id = pm.merchant_id AND p.id = pm.psp_id
LEFT JOIN LATERAL (
    SELECT a.attempted_at, a.reason
    FROM billing.payment_attempts a
    WHERE a.merchant_id = pm.merchant_id
      AND a.payment_method_id = pm.id
      AND a.outcome <> 'approved'
    ORDER BY a.attempted_at DESC, a.id DESC
    LIMIT 1
) ld ON true
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pm.id = ANY(sqlc.arg(ids)::uuid[])
  AND pm.erased_at IS NULL
  AND pm.erasure_operation_id IS NULL;

-- name: RecordRetiredCredential :execrows
-- Records an orphaned custodian handle left behind by token rotation or
-- custody remap so the retention sweep erases it after 7 days.
INSERT INTO billing.retired_credentials (
    merchant_id, custodian, card_vault_id, psp_id, payment_method_id,
    rail_customer_ref, rail_method_ref, vault_environment,
    reason, retired_at, retention_due_at, created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(custodian)::text, sqlc.arg(card_vault_id)::uuid,
    sqlc.narg(psp_id)::uuid, sqlc.narg(payment_method_id)::uuid,
    NULLIF(sqlc.arg(rail_customer_ref)::text, ''), NULLIF(sqlc.arg(rail_method_ref)::text, ''),
    NULLIF(sqlc.narg(vault_environment)::text, ''),
    sqlc.arg(reason)::text, sqlc.arg(retired_at)::timestamptz, sqlc.arg(retention_due_at)::timestamptz,
    sqlc.arg(retired_at)::timestamptz, sqlc.arg(retired_at)::timestamptz
)
ON CONFLICT (merchant_id, card_vault_id, rail_customer_ref, rail_method_ref) DO NOTHING;

-- CROSS-MERCHANT: due-work scan over retired_credentials_retention_due_idx.
-- name: ListDueRetiredCredentials :many
SELECT retention_due_at, merchant_id, id
FROM billing.retired_credentials
WHERE erased_at IS NULL
  AND erasure_operation_id IS NULL
  AND retention_due_at <= sqlc.arg(now)::timestamptz
  AND (
      sqlc.narg(after_due_at)::timestamptz IS NULL
      OR (retention_due_at, merchant_id, id) > (sqlc.narg(after_due_at)::timestamptz, sqlc.arg(after_merchant_id)::uuid, sqlc.arg(after_id)::uuid)
  )
ORDER BY retention_due_at, merchant_id, id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListMerchantDueRetiredCredentials :many
SELECT *
FROM billing.retired_credentials
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND erased_at IS NULL
  AND erasure_operation_id IS NULL
  AND retention_due_at <= sqlc.arg(now)::timestamptz
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListRetiredCredentialsByIDs :many
SELECT *
FROM billing.retired_credentials
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = ANY(sqlc.arg(ids)::uuid[])
  AND erased_at IS NULL
  AND erasure_operation_id IS NULL
ORDER BY retention_due_at, id;

-- name: RescheduleRetiredCredential :execrows
UPDATE billing.retired_credentials
SET retention_due_at = sqlc.arg(due_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND erased_at IS NULL;

-- name: MarkRetiredCredentialErased :execrows
UPDATE billing.retired_credentials
SET erased_at = sqlc.arg(now)::timestamptz,
    erased_by = sqlc.arg(erased_by)::text,
    erasure_operation_id = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND erased_at IS NULL;

-- name: CountLivePaymentMethodsUsingCustodianHandle :one
SELECT count(*)::bigint
FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND card_vault_id = sqlc.arg(card_vault_id)::uuid
  AND rail_method_ref = sqlc.arg(rail_method_ref)::text
  AND erased_at IS NULL;

-- name: CountLivePaymentMethodsUsingNativeHandle :one
SELECT
    count(*)::bigint AS vault_rows,
    count(*) FILTER (
        WHERE rail_method_ref = NULLIF(sqlc.arg(rail_method_ref)::text, '')
           OR (rail_method_ref IS NULL AND sqlc.arg(rail_method_ref)::text = '')
    )::bigint AS exact_rows
FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail_customer_ref = sqlc.arg(rail_customer_ref)::text
  AND erased_at IS NULL;

-- name: CountMerchantCardRetentionDailySpend :one
-- Rolling 24-hour count of automated card-retention erasures for one merchant
-- across both payment_methods delete actions and retired_credentials.
-- Compares engine-clock columns (never the DB now() default created_at).
SELECT (
    (SELECT count(*)
     FROM billing.actions a
     WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
       AND a.intent_type = 'method_delete'
       AND a.origin = 'system'
       AND a.actor = 'openrails:automation|retention'
       AND a.status NOT IN ('superseded', 'discarded', 'expired')
       AND COALESCE(a.executed_at, a.next_attempt_at, a.updated_at) >= sqlc.arg(since)::timestamptz)
    +
    (SELECT count(*)
     FROM billing.retired_credentials rc
     WHERE rc.merchant_id = sqlc.arg(merchant_id)::uuid
       AND rc.erased_by = 'retention'
       AND rc.erased_at >= sqlc.arg(since)::timestamptz)
)::bigint;

-- name: CountMerchantUnerasedPlatformCredentials :one
-- Counts platform-held credentials that must be confirmed erased before a
-- merchant purge may delete local rows.
SELECT (
    (SELECT count(*)
     FROM billing.payment_methods pm
     WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
       AND pm.custodian = 'platform'
       AND pm.erased_at IS NULL)
    +
    (SELECT count(*)
     FROM billing.retired_credentials rc
     WHERE rc.merchant_id = sqlc.arg(merchant_id)::uuid
       AND rc.custodian = 'platform'
       AND rc.erased_at IS NULL)
)::bigint;

-- name: ListMerchantUnerasedPlatformPaymentMethods :many
SELECT *
FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND custodian = 'platform'
  AND erased_at IS NULL
  AND erasure_operation_id IS NULL
ORDER BY created_at, id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListMerchantUnerasedPlatformRetiredCredentials :many
SELECT *
FROM billing.retired_credentials
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND custodian = 'platform'
  AND erased_at IS NULL
  AND erasure_operation_id IS NULL
ORDER BY created_at, id
LIMIT sqlc.arg(row_limit)::int;
