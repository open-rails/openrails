-- Read-only mirror of external recurring schedules observed at PSPs (NMI,
-- Stripe, CCBill). Local merchant actions never mutate this table directly;
-- only PSP rosters, probes, webhooks, history reads, and confirmed
-- provider_cancel actions write here.

-- name: UpsertProviderSchedule :exec
INSERT INTO billing.provider_schedules (
    merchant_id,
    psp_id,
    rail,
    rail_subscription_id,
    status,
    raw_status,
    remote_customer_ref,
    remote_plan_id,
    remote_item_count,
    amount,
    raw_amount,
    currency,
    interval_days,
    interval_months,
    period_starts_at,
    next_billing_at,
    last_billed_at,
    started_at,
    canceled_at,
    end_reason,
    observed_at,
    observation_source,
    last_roster_seen_at
) VALUES (
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(psp_id)::uuid,
    sqlc.arg(rail)::text,
    sqlc.arg(rail_subscription_id)::text,
    sqlc.arg(status)::text,
    sqlc.narg(raw_status)::text,
    sqlc.narg(remote_customer_ref)::text,
    sqlc.narg(remote_plan_id)::text,
    sqlc.narg(remote_item_count)::integer,
    sqlc.narg(amount)::bigint,
    sqlc.narg(raw_amount)::text,
    sqlc.narg(currency)::text,
    sqlc.narg(interval_days)::integer,
    sqlc.narg(interval_months)::integer,
    sqlc.narg(period_starts_at)::timestamptz,
    sqlc.narg(next_billing_at)::timestamptz,
    sqlc.narg(last_billed_at)::timestamptz,
    sqlc.narg(started_at)::timestamptz,
    sqlc.narg(canceled_at)::timestamptz,
    sqlc.narg(end_reason)::text,
    sqlc.arg(observed_at)::timestamptz,
    sqlc.arg(observation_source)::text,
    sqlc.narg(last_roster_seen_at)::timestamptz
)
ON CONFLICT (merchant_id, psp_id, rail_subscription_key)
DO UPDATE SET
    rail_subscription_id = EXCLUDED.rail_subscription_id,
    status = EXCLUDED.status,
    raw_status = EXCLUDED.raw_status,
    remote_customer_ref = COALESCE(EXCLUDED.remote_customer_ref, billing.provider_schedules.remote_customer_ref),
    remote_plan_id = COALESCE(EXCLUDED.remote_plan_id, billing.provider_schedules.remote_plan_id),
    remote_item_count = COALESCE(EXCLUDED.remote_item_count, billing.provider_schedules.remote_item_count),
    amount = CASE
        WHEN EXCLUDED.amount IS NOT NULL OR EXCLUDED.raw_amount IS NOT NULL THEN EXCLUDED.amount
        ELSE billing.provider_schedules.amount
    END,
    raw_amount = CASE
        WHEN EXCLUDED.amount IS NOT NULL OR EXCLUDED.raw_amount IS NOT NULL THEN EXCLUDED.raw_amount
        ELSE billing.provider_schedules.raw_amount
    END,
    currency = CASE
        WHEN EXCLUDED.amount IS NOT NULL OR EXCLUDED.raw_amount IS NOT NULL THEN EXCLUDED.currency
        ELSE COALESCE(EXCLUDED.currency, billing.provider_schedules.currency)
    END,
    interval_days = CASE
        WHEN EXCLUDED.interval_days IS NOT NULL OR EXCLUDED.interval_months IS NOT NULL THEN EXCLUDED.interval_days
        ELSE billing.provider_schedules.interval_days
    END,
    interval_months = CASE
        WHEN EXCLUDED.interval_days IS NOT NULL OR EXCLUDED.interval_months IS NOT NULL THEN EXCLUDED.interval_months
        ELSE billing.provider_schedules.interval_months
    END,
    period_starts_at = COALESCE(EXCLUDED.period_starts_at, billing.provider_schedules.period_starts_at),
    next_billing_at = COALESCE(EXCLUDED.next_billing_at, billing.provider_schedules.next_billing_at),
    last_billed_at = COALESCE(EXCLUDED.last_billed_at, billing.provider_schedules.last_billed_at),
    started_at = COALESCE(EXCLUDED.started_at, billing.provider_schedules.started_at),
    canceled_at = CASE
        WHEN EXCLUDED.status IN ('active', 'past_due', 'paused') THEN NULL
        ELSE COALESCE(EXCLUDED.canceled_at, billing.provider_schedules.canceled_at)
    END,
    end_reason = CASE
        WHEN EXCLUDED.status IN ('active', 'past_due', 'paused') THEN NULL
        ELSE COALESCE(EXCLUDED.end_reason, billing.provider_schedules.end_reason)
    END,
    observed_at = EXCLUDED.observed_at,
    observation_source = EXCLUDED.observation_source,
    last_roster_seen_at = COALESCE(EXCLUDED.last_roster_seen_at, billing.provider_schedules.last_roster_seen_at),
    updated_at = now()
WHERE billing.provider_schedules.observed_at <= EXCLUDED.observed_at;

-- name: MarkMissingProviderSchedulesAbsent :execrows
-- Marks live mirrored schedules not seen in a plausible exhaustive roster pass
-- as absent. Callers MUST verify RosterBreaker before running this query.
UPDATE billing.provider_schedules
SET status = 'absent',
    raw_status = NULL,
    observed_at = sqlc.arg(pass_started_at)::timestamptz,
    observation_source = 'roster',
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND status IN ('active', 'past_due', 'paused')
  AND (last_roster_seen_at IS NULL OR last_roster_seen_at < sqlc.arg(pass_started_at)::timestamptz)
  AND observed_at <= sqlc.arg(pass_started_at)::timestamptz;

-- name: MarkProviderScheduleCanceled :exec
-- Records an explicit provider cancellation (from provider_cancel completion
-- or a confirmed deletion tombstone).
INSERT INTO billing.provider_schedules (
    merchant_id,
    psp_id,
    rail,
    rail_subscription_id,
    status,
    raw_status,
    canceled_at,
    end_reason,
    observed_at,
    observation_source
) VALUES (
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(psp_id)::uuid,
    sqlc.arg(rail)::text,
    sqlc.arg(rail_subscription_id)::text,
    'canceled',
    sqlc.narg(raw_status)::text,
    sqlc.narg(canceled_at)::timestamptz,
    sqlc.narg(end_reason)::text,
    sqlc.arg(observed_at)::timestamptz,
    sqlc.arg(observation_source)::text
)
ON CONFLICT (merchant_id, psp_id, rail_subscription_key)
DO UPDATE SET
    rail_subscription_id = EXCLUDED.rail_subscription_id,
    status = 'canceled',
    raw_status = COALESCE(EXCLUDED.raw_status, billing.provider_schedules.raw_status),
    canceled_at = COALESCE(billing.provider_schedules.canceled_at, EXCLUDED.canceled_at),
    end_reason = COALESCE(billing.provider_schedules.end_reason, EXCLUDED.end_reason),
    observed_at = EXCLUDED.observed_at,
    observation_source = EXCLUDED.observation_source,
    updated_at = now()
WHERE billing.provider_schedules.observed_at <= EXCLUDED.observed_at;

-- name: MarkProviderScheduleAbsent :exec
-- Records a direct probe E_NOT_FOUND / 404 resource_missing without
-- downgrading an already-confirmed provider cancellation tombstone.
INSERT INTO billing.provider_schedules (
    merchant_id,
    psp_id,
    rail,
    rail_subscription_id,
    status,
    observed_at,
    observation_source
) VALUES (
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(psp_id)::uuid,
    sqlc.arg(rail)::text,
    sqlc.arg(rail_subscription_id)::text,
    'absent',
    sqlc.arg(observed_at)::timestamptz,
    sqlc.arg(observation_source)::text
)
ON CONFLICT (merchant_id, psp_id, rail_subscription_key)
DO UPDATE SET
    rail_subscription_id = EXCLUDED.rail_subscription_id,
    status = 'absent',
    raw_status = NULL,
    observed_at = EXCLUDED.observed_at,
    observation_source = EXCLUDED.observation_source,
    updated_at = now()
WHERE billing.provider_schedules.observed_at <= EXCLUDED.observed_at
  AND billing.provider_schedules.status <> 'canceled';

-- name: GetProviderSchedule :one
SELECT *
FROM billing.provider_schedules
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail_subscription_key = billing.rail_subscription_key(sqlc.arg(rail)::text, sqlc.arg(rail_subscription_id)::text);

-- name: CountLiveProviderSchedulesByPSP :one
SELECT count(*)::bigint
FROM billing.provider_schedules
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND status IN ('active', 'past_due', 'paused');

-- name: CountLiveProviderLinkedSubscriptionsByPSP :one
SELECT count(*)::bigint
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND deleted_at IS NULL
  AND collection_policy <> 'engine'
  AND rail_subscription_id IS NOT NULL
  AND status IN ('active', 'past_due');

-- ---------------------------------------------------------------------------
-- Subscription provider-schedule sync status read model (batched by ids)
-- ---------------------------------------------------------------------------

-- name: ListSubscriptionProviderSyncState :many
-- Batched read-time inputs for deriving each subscription's provider-schedule
-- sync standing (verified, unverified, unconfirmed). Skips engine-only
-- subscriptions that have no mirrored provider schedule.
SELECT
    s.id AS subscription_id,
    s.collection_policy,
    s.status AS subscription_status,
    s.provider_read_at,
    s.current_period_ends_at,
    ps.status AS schedule_status,
    ps.observed_at AS schedule_observed_at,
    ps.observation_source AS schedule_observation_source,
    ps.next_billing_at AS schedule_next_billing_at,
    r.reasons AS read_reasons,
    (st.stale_since IS NOT NULL)::boolean AS psp_stale
FROM billing.subscriptions s
LEFT JOIN billing.provider_schedules ps
    ON ps.merchant_id = s.merchant_id
   AND ps.psp_id = s.psp_id
   AND ps.rail_subscription_key = s.rail_subscription_key
LEFT JOIN billing.psp_reads r
    ON r.merchant_id = s.merchant_id
   AND r.subscription_id = s.id
LEFT JOIN billing.psp_sync_state st
    ON st.merchant_id = s.merchant_id
   AND st.psp_id = s.psp_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.id = ANY(sqlc.arg(ids)::uuid[])
  AND s.deleted_at IS NULL
  AND (s.collection_policy <> 'engine' OR ps.rail_subscription_key IS NOT NULL);

-- name: RecordVerifiedNMIScheduleVault :exec
-- A confirmed swap proves the vault even when the read supplies no cadence.
INSERT INTO billing.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status,
    remote_customer_ref, observed_at, observation_source)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, 'nmi', sqlc.arg(rail_subscription_id)::text,
    'active', sqlc.arg(vault)::text, sqlc.arg(observed_at)::timestamptz, 'action')
ON CONFLICT (merchant_id, psp_id, rail_subscription_key) DO UPDATE
SET remote_customer_ref = EXCLUDED.remote_customer_ref, observed_at = EXCLUDED.observed_at,
    observation_source = EXCLUDED.observation_source, updated_at = now()
WHERE billing.provider_schedules.observed_at <= EXCLUDED.observed_at;
