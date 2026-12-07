-- MRR Layer-2 projector queue, derived tables, and Layer-3 incremental rollups.

-- name: EnqueueMRRRecompute :exec
INSERT INTO billing.mrr_recompute_queue (merchant_id, customer_id)
SELECT DISTINCT sqlc.arg(merchant_id)::uuid, c.customer_id
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(customer_id);

-- name: CountMRRRecomputeQueueCustomers :one
SELECT count(*)::bigint AS pending_customers
FROM (
    SELECT DISTINCT q.customer_id
    FROM billing.mrr_recompute_queue q
    WHERE q.merchant_id = sqlc.arg(merchant_id)::uuid
    LIMIT sqlc.arg(cap)::integer
) sub;

-- name: ClaimMRRRecomputeRows :many
-- Claims visible queue rows for up to batch_limit distinct customers using
-- FOR UPDATE SKIP LOCKED so concurrent workers drain disjoint customers without
-- blocking, and returns the exact claimed row IDs so concurrent writers with
-- lower bigserial IDs committing later are never deleted unprojected.
WITH unlocked AS (
    SELECT q.id, q.customer_id
    FROM billing.mrr_recompute_queue q
    WHERE q.merchant_id = sqlc.arg(merchant_id)::uuid
    ORDER BY q.id ASC
    LIMIT sqlc.arg(scan_limit)::integer
    FOR UPDATE OF q SKIP LOCKED
), target_customers AS (
    SELECT u.customer_id
    FROM unlocked u
    GROUP BY u.customer_id
    ORDER BY min(u.id) ASC, u.customer_id ASC
    LIMIT sqlc.arg(batch_limit)::integer
)
SELECT u.id, u.customer_id
FROM unlocked u
JOIN target_customers tc ON tc.customer_id = u.customer_id
ORDER BY u.customer_id ASC, u.id ASC;

-- name: DeleteMRRRecomputeQueueByIDs :exec
DELETE FROM billing.mrr_recompute_queue
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = ANY(sqlc.arg(ids)::bigint[]);

-- name: LockMRRMerchantCheckpointShared :exec
SELECT pg_advisory_xact_lock_shared(
    hashtextextended('mrr_ckpt:' || sqlc.arg(merchant_id)::text, 0)
);

-- name: LockMRRCustomers :exec
SELECT pg_advisory_xact_lock(
    hashtextextended('mrr_proj:' || sqlc.arg(merchant_id)::text || ':' || c.customer_id::text, 0)
)
FROM (
    SELECT DISTINCT customer_id
    FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS u(customer_id)
    ORDER BY customer_id
) c;

-- name: LockMRRMerchantCheckpoint :exec
SELECT pg_advisory_xact_lock(
    hashtextextended('mrr_ckpt:' || sqlc.arg(merchant_id)::text, 0)
);

-- name: ListCustomerMRRLogs :many
-- A subscription on a test PSP of a merchant that has a live one projects
-- nothing (internal/shared/livemoney).
SELECT r.merchant_id, r.id, r.subscription_id, r.subscription_item_id, r.customer_id, r.kind,
       r.occurred_at, r.change_id, r.currency, r.product_id, r.price_id,
       r.mrr_before, r.mrr, r.cause, r.imported, r.returned,
       r.action, r.cancel_type, r.decided_at, r.ends_at, r.risk_reason
FROM billing.mrr_log r
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid
  AND r.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND NOT EXISTS (
      SELECT 1 FROM billing.subscriptions s
      JOIN billing.psps t ON t.merchant_id = s.merchant_id AND t.id = s.psp_id AND NOT t.live
      WHERE s.merchant_id = r.merchant_id AND s.id = r.subscription_id
        AND EXISTS (SELECT 1 FROM billing.psps l WHERE l.merchant_id = s.merchant_id AND l.live))
ORDER BY r.customer_id, r.occurred_at, r.id;

-- name: EnqueueTestPSPMRRRecompute :exec
-- A merchant's first live PSP, registered in this transaction, takes its
-- test PSPs' subscriptions out of MRR: their customers project again.
INSERT INTO billing.mrr_recompute_queue (merchant_id, customer_id)
SELECT DISTINCT s.merchant_id, s.customer_id
FROM billing.subscriptions s
JOIN billing.psps t ON t.merchant_id = s.merchant_id AND t.id = s.psp_id AND NOT t.live
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND EXISTS (SELECT 1 FROM billing.psps n WHERE n.merchant_id = s.merchant_id AND n.id = sqlc.arg(psp_id)::uuid AND n.live AND n.created_at = now())
  AND NOT EXISTS (SELECT 1 FROM billing.psps o WHERE o.merchant_id = s.merchant_id AND o.id <> sqlc.arg(psp_id)::uuid AND o.live);

-- name: ListCustomerMRRSubPSPs :many
SELECT s.id, s.psp_id
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.id = ANY(sqlc.arg(subscription_ids)::uuid[]);

-- name: ListMRRProductGroups :many
SELECT p.id, COALESCE('tier_group:' || p.tier_group, 'prod_' || p.id::text)::text AS product_group
FROM billing.products p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.id = ANY(sqlc.arg(product_ids)::uuid[]);

-- name: ListMRRPricePlans :many
SELECT p.id, (split_part(r.public_id, ':', 1) || ':' || split_part(r.public_id, ':', 2))::text AS plan_key
FROM billing.prices p
CROSS JOIN LATERAL (
    SELECT o.public_id
    FROM billing.prices o
    WHERE o.merchant_id = p.merchant_id
      AND o.product_id = p.product_id
      AND (
          o.id = p.id
          OR (
              p.provider_owned
              AND o.currency = p.currency
              AND o.amount = p.amount
              AND o.billing_interval_hours IS NOT DISTINCT FROM p.billing_interval_hours
              AND o.billing_interval_months IS NOT DISTINCT FROM p.billing_interval_months
              AND o.quantity IS NOT DISTINCT FROM p.quantity
          )
      )
    ORDER BY o.provider_owned, o.key, o.revision
    LIMIT 1
) r
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.id = ANY(sqlc.arg(price_ids)::uuid[]);

-- name: ListPersistedMRRMovementsByCustomers :many
SELECT merchant_id, id, customer_id, currency, occurred_at, delta, mrr_before, mrr_after,
       logo_delta, customer_logo_delta, cohort_at, run_started_at, cause, kind, voluntary, scheduled
FROM billing.mrr_movements
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, occurred_at, id, currency;

-- name: ListPersistedMRRMovementLinesByCustomers :many
SELECT merchant_id, id, movement_id, subscription_id, subscription_item_id, customer_id,
       psp_id, currency, product_id, product_group, price_id, plan_key, occurred_at,
       mrr_before, mrr_after, delta, subscriber_delta, sub_run_started_at,
       cause, imported, returned, scheduled
FROM billing.mrr_movement_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, occurred_at, id, subscription_item_id;

-- name: DeletePersistedMRRItemIntervalsByCustomers :exec
DELETE FROM billing.mrr_item_intervals
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: DeletePersistedMRRMovementsByCustomers :exec
DELETE FROM billing.mrr_movements
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: DeletePersistedMRRMovementLinesByCustomers :exec
DELETE FROM billing.mrr_movement_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: DeletePersistedMRRCancelEpisodesByCustomers :exec
DELETE FROM billing.mrr_cancel_episodes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: DeletePersistedMRRRiskCasesByCustomers :exec
DELETE FROM billing.mrr_risk_cases
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: InsertMRRItemIntervals :exec
INSERT INTO billing.mrr_item_intervals (
    merchant_id, subscription_id, subscription_item_id, customer_id,
    valid_from, valid_to, currency, product_id, price_id, mrr, risk_reason
)
SELECT sqlc.arg(merchant_id)::uuid, r.subscription_id, r.subscription_item_id, r.customer_id,
       r.valid_from, COALESCE(r.valid_to, 'infinity'::timestamptz),
       r.currency, r.product_id, r.price_id, r.mrr, r.risk_reason
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(
    subscription_id uuid, subscription_item_id uuid, customer_id uuid,
    valid_from timestamptz, valid_to timestamptz,
    currency text, product_id uuid, price_id uuid, mrr bigint, risk_reason text
);

-- name: InsertMRRMovements :exec
INSERT INTO billing.mrr_movements (
    merchant_id, id, customer_id, currency, occurred_at, delta, mrr_before, mrr_after,
    logo_delta, customer_logo_delta, cohort_at, run_started_at, cause, kind, voluntary, scheduled
)
SELECT sqlc.arg(merchant_id)::uuid, r.id, r.customer_id, r.currency, r.occurred_at, r.delta,
       r.mrr_before, r.mrr_after, r.logo_delta, r.customer_logo_delta, r.cohort_at,
       r.run_started_at, r.cause, r.kind, r.voluntary, r.scheduled
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(
    id uuid, customer_id uuid, currency text, occurred_at timestamptz, delta bigint,
    mrr_before bigint, mrr_after bigint, logo_delta integer, customer_logo_delta integer,
    cohort_at timestamptz, run_started_at timestamptz, cause text, kind text,
    voluntary boolean, scheduled boolean
);

-- name: InsertMRRMovementLines :exec
INSERT INTO billing.mrr_movement_lines (
    merchant_id, id, movement_id, subscription_id, subscription_item_id, customer_id,
    psp_id, currency, product_id, product_group, price_id, plan_key, occurred_at,
    mrr_before, mrr_after, delta, subscriber_delta, sub_run_started_at,
    cause, imported, returned, scheduled
)
SELECT sqlc.arg(merchant_id)::uuid, r.id, r.movement_id, r.subscription_id, r.subscription_item_id,
       r.customer_id, r.psp_id, r.currency, r.product_id, r.product_group, r.price_id, r.plan_key,
       r.occurred_at, r.mrr_before, r.mrr_after, r.delta, r.subscriber_delta, r.sub_run_started_at,
       r.cause, r.imported, r.returned, r.scheduled
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(
    id uuid, movement_id uuid, subscription_id uuid, subscription_item_id uuid, customer_id uuid,
    psp_id uuid, currency text, product_id uuid, product_group text, price_id uuid, plan_key text,
    occurred_at timestamptz, mrr_before bigint, mrr_after bigint, delta bigint,
    subscriber_delta integer, sub_run_started_at timestamptz,
    cause text, imported boolean, returned boolean, scheduled boolean
);

-- name: InsertMRRCancelEpisodes :exec
INSERT INTO billing.mrr_cancel_episodes (
    merchant_id, id, subscription_id, customer_id, cancel_type,
    decided_at, ends_at, stated_at, reversed_at, has_items
)
SELECT sqlc.arg(merchant_id)::uuid, r.id, r.subscription_id, r.customer_id, r.cancel_type,
       r.decided_at, r.ends_at, r.stated_at, r.reversed_at, r.has_items
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(
    id uuid, subscription_id uuid, customer_id uuid, cancel_type text,
    decided_at timestamptz, ends_at timestamptz, stated_at timestamptz,
    reversed_at timestamptz, has_items boolean
);

-- name: InsertMRRRiskCases :exec
INSERT INTO billing.mrr_risk_cases (
    merchant_id, subscription_id, customer_id, currency, case_no,
    opened_at, entry_reason, closed_at, outcome, mrr_at_exit, voluntary, product_id
)
SELECT sqlc.arg(merchant_id)::uuid, r.subscription_id, r.customer_id, r.currency, r.case_no,
       r.opened_at, r.entry_reason, r.closed_at, r.outcome, r.mrr_at_exit, r.voluntary, r.product_id
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(
    subscription_id uuid, customer_id uuid, currency text, case_no integer,
    opened_at timestamptz, entry_reason text, closed_at timestamptz,
    outcome text, mrr_at_exit bigint, voluntary boolean, product_id uuid
);

-- name: ApplyMRRRollupHourlyDeltas :exec
INSERT INTO billing.mrr_rollup_hourly (
    merchant_id, currency, product_id, psp_id, bucket_at,
    mrr_delta, logo_delta, customer_logo_delta,
    new_mrr, expansion_mrr, contraction_mrr, churn_mrr, reactivation_mrr, correction_mrr,
    new_logos, reactivation_logos, churn_logos, correction_logos,
    voluntary_churn_logos, involuntary_churn_logos, chargeback_churn_logos, unknown_churn_logos,
    scheduled_churn_mrr
)
SELECT sqlc.arg(merchant_id)::uuid, r.currency, r.product_id, r.psp_id, r.bucket_at,
       r.mrr_delta, r.logo_delta, r.customer_logo_delta,
       r.new_mrr, r.expansion_mrr, r.contraction_mrr, r.churn_mrr, r.reactivation_mrr, r.correction_mrr,
       r.new_logos, r.reactivation_logos, r.churn_logos, r.correction_logos,
       r.voluntary_churn_logos, r.involuntary_churn_logos, r.chargeback_churn_logos, r.unknown_churn_logos,
       r.scheduled_churn_mrr
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(
    currency text, product_id uuid, psp_id uuid, bucket_at timestamptz,
    mrr_delta bigint, logo_delta bigint, customer_logo_delta bigint,
    new_mrr bigint, expansion_mrr bigint, contraction_mrr bigint, churn_mrr bigint, reactivation_mrr bigint, correction_mrr bigint,
    new_logos bigint, reactivation_logos bigint, churn_logos bigint, correction_logos bigint,
    voluntary_churn_logos bigint, involuntary_churn_logos bigint, chargeback_churn_logos bigint, unknown_churn_logos bigint,
    scheduled_churn_mrr bigint
)
ON CONFLICT (merchant_id, currency, product_id, psp_id, bucket_at) DO UPDATE SET
    mrr_delta               = billing.mrr_rollup_hourly.mrr_delta               + EXCLUDED.mrr_delta,
    logo_delta              = billing.mrr_rollup_hourly.logo_delta              + EXCLUDED.logo_delta,
    customer_logo_delta     = billing.mrr_rollup_hourly.customer_logo_delta     + EXCLUDED.customer_logo_delta,
    new_mrr                 = billing.mrr_rollup_hourly.new_mrr                 + EXCLUDED.new_mrr,
    expansion_mrr           = billing.mrr_rollup_hourly.expansion_mrr           + EXCLUDED.expansion_mrr,
    contraction_mrr         = billing.mrr_rollup_hourly.contraction_mrr         + EXCLUDED.contraction_mrr,
    churn_mrr               = billing.mrr_rollup_hourly.churn_mrr               + EXCLUDED.churn_mrr,
    reactivation_mrr        = billing.mrr_rollup_hourly.reactivation_mrr        + EXCLUDED.reactivation_mrr,
    correction_mrr          = billing.mrr_rollup_hourly.correction_mrr          + EXCLUDED.correction_mrr,
    new_logos               = billing.mrr_rollup_hourly.new_logos               + EXCLUDED.new_logos,
    reactivation_logos      = billing.mrr_rollup_hourly.reactivation_logos      + EXCLUDED.reactivation_logos,
    churn_logos             = billing.mrr_rollup_hourly.churn_logos             + EXCLUDED.churn_logos,
    correction_logos        = billing.mrr_rollup_hourly.correction_logos        + EXCLUDED.correction_logos,
    voluntary_churn_logos   = billing.mrr_rollup_hourly.voluntary_churn_logos   + EXCLUDED.voluntary_churn_logos,
    involuntary_churn_logos = billing.mrr_rollup_hourly.involuntary_churn_logos + EXCLUDED.involuntary_churn_logos,
    chargeback_churn_logos  = billing.mrr_rollup_hourly.chargeback_churn_logos  + EXCLUDED.chargeback_churn_logos,
    unknown_churn_logos     = billing.mrr_rollup_hourly.unknown_churn_logos     + EXCLUDED.unknown_churn_logos,
    scheduled_churn_mrr     = billing.mrr_rollup_hourly.scheduled_churn_mrr     + EXCLUDED.scheduled_churn_mrr;

-- name: PruneZeroMRRRollupHourly :exec
DELETE FROM billing.mrr_rollup_hourly h
USING jsonb_to_recordset(sqlc.arg(keys)::jsonb) AS k(currency text, product_id uuid, psp_id uuid, bucket_at timestamptz)
WHERE h.merchant_id = sqlc.arg(merchant_id)::uuid
  AND h.currency = k.currency
  AND h.product_id = k.product_id
  AND h.psp_id = k.psp_id
  AND h.bucket_at = k.bucket_at
  AND h.mrr_delta = 0
  AND h.logo_delta = 0
  AND h.customer_logo_delta = 0
  AND h.new_mrr = 0
  AND h.expansion_mrr = 0
  AND h.contraction_mrr = 0
  AND h.churn_mrr = 0
  AND h.reactivation_mrr = 0
  AND h.correction_mrr = 0
  AND h.new_logos = 0
  AND h.reactivation_logos = 0
  AND h.churn_logos = 0
  AND h.correction_logos = 0
  AND h.voluntary_churn_logos = 0
  AND h.involuntary_churn_logos = 0
  AND h.chargeback_churn_logos = 0
  AND h.unknown_churn_logos = 0
  AND h.scheduled_churn_mrr = 0;

-- name: ApplyMRRCohortMonthlyDeltas :exec
INSERT INTO billing.mrr_cohort_monthly (
    merchant_id, currency, product_id, cohort_month, activity_month,
    cohort_members, mrr_delta, logo_delta
)
SELECT sqlc.arg(merchant_id)::uuid, r.currency, r.product_id, r.cohort_month, r.activity_month,
       r.cohort_members, r.mrr_delta, r.logo_delta
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(
    currency text, product_id uuid, cohort_month date, activity_month date,
    cohort_members bigint, mrr_delta bigint, logo_delta bigint
)
ON CONFLICT (merchant_id, currency, product_id, cohort_month, activity_month) DO UPDATE SET
    cohort_members = billing.mrr_cohort_monthly.cohort_members + EXCLUDED.cohort_members,
    mrr_delta      = billing.mrr_cohort_monthly.mrr_delta      + EXCLUDED.mrr_delta,
    logo_delta     = billing.mrr_cohort_monthly.logo_delta     + EXCLUDED.logo_delta;

-- name: PruneZeroMRRCohortMonthly :exec
DELETE FROM billing.mrr_cohort_monthly c
USING jsonb_to_recordset(sqlc.arg(keys)::jsonb) AS k(currency text, product_id uuid, cohort_month date, activity_month date)
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
  AND c.currency = k.currency
  AND c.product_id = k.product_id
  AND c.cohort_month = k.cohort_month
  AND c.activity_month = k.activity_month
  AND c.cohort_members = 0
  AND c.mrr_delta = 0
  AND c.logo_delta = 0;

-- name: ApplyMRRRetentionMonthlyDeltas :exec
INSERT INTO billing.mrr_retention_monthly (
    merchant_id, currency, product_id, month_utc,
    base_mrr_drop, base_mrr_lost, base_mrr_corrected, base_pruned,
    churned_voluntary, churned_involuntary, churned_chargeback, churned_unknown
)
SELECT sqlc.arg(merchant_id)::uuid, r.currency, r.product_id, r.month_utc,
       r.base_mrr_drop, r.base_mrr_lost, r.base_mrr_corrected, r.base_pruned,
       r.churned_voluntary, r.churned_involuntary, r.churned_chargeback, r.churned_unknown
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(
    currency text, product_id uuid, month_utc date,
    base_mrr_drop bigint, base_mrr_lost bigint, base_mrr_corrected bigint, base_pruned bigint,
    churned_voluntary bigint, churned_involuntary bigint, churned_chargeback bigint, churned_unknown bigint
)
ON CONFLICT (merchant_id, currency, product_id, month_utc) DO UPDATE SET
    base_mrr_drop       = billing.mrr_retention_monthly.base_mrr_drop       + EXCLUDED.base_mrr_drop,
    base_mrr_lost       = billing.mrr_retention_monthly.base_mrr_lost       + EXCLUDED.base_mrr_lost,
    base_mrr_corrected  = billing.mrr_retention_monthly.base_mrr_corrected  + EXCLUDED.base_mrr_corrected,
    base_pruned         = billing.mrr_retention_monthly.base_pruned         + EXCLUDED.base_pruned,
    churned_voluntary   = billing.mrr_retention_monthly.churned_voluntary   + EXCLUDED.churned_voluntary,
    churned_involuntary = billing.mrr_retention_monthly.churned_involuntary + EXCLUDED.churned_involuntary,
    churned_chargeback  = billing.mrr_retention_monthly.churned_chargeback  + EXCLUDED.churned_chargeback,
    churned_unknown     = billing.mrr_retention_monthly.churned_unknown     + EXCLUDED.churned_unknown;

-- name: PruneZeroMRRRetentionMonthly :exec
DELETE FROM billing.mrr_retention_monthly m
USING jsonb_to_recordset(sqlc.arg(keys)::jsonb) AS k(currency text, product_id uuid, month_utc date)
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid
  AND m.currency = k.currency
  AND m.product_id = k.product_id
  AND m.month_utc = k.month_utc
  AND m.base_mrr_drop = 0
  AND m.base_mrr_lost = 0
  AND m.base_mrr_corrected = 0
  AND m.base_pruned = 0
  AND m.churned_voluntary = 0
  AND m.churned_involuntary = 0
  AND m.churned_chargeback = 0
  AND m.churned_unknown = 0;

-- name: GetMRRCheckpointWatermark :one
SELECT merchant_id, dirty_from, checkpoint_through, projected_through_id,
       max_log_occurred_at, backfill_cursor, backfilled_at, updated_at
FROM billing.mrr_checkpoint_watermark
WHERE merchant_id = sqlc.arg(merchant_id)::uuid;

-- name: SetMRRBackfillCursor :exec
INSERT INTO billing.mrr_checkpoint_watermark (
    merchant_id, backfill_cursor, updated_at
)
VALUES (
    sqlc.arg(merchant_id)::uuid,
    sqlc.narg(backfill_cursor)::uuid,
    now()
)
ON CONFLICT (merchant_id) DO UPDATE SET
    backfill_cursor = EXCLUDED.backfill_cursor,
    updated_at = now();

-- name: BumpMRRCheckpointWatermark :exec
INSERT INTO billing.mrr_checkpoint_watermark (
    merchant_id, dirty_from, projected_through_id, max_log_occurred_at, updated_at
)
VALUES (
    sqlc.arg(merchant_id)::uuid,
    sqlc.narg(dirty_from)::date,
    sqlc.arg(projected_through_id)::bigint,
    sqlc.narg(max_log_occurred_at)::timestamptz,
    now()
)
ON CONFLICT (merchant_id) DO UPDATE SET
    dirty_from = CASE
        WHEN billing.mrr_checkpoint_watermark.dirty_from IS NULL THEN EXCLUDED.dirty_from
        WHEN EXCLUDED.dirty_from IS NULL THEN billing.mrr_checkpoint_watermark.dirty_from
        ELSE LEAST(billing.mrr_checkpoint_watermark.dirty_from, EXCLUDED.dirty_from)
    END,
    projected_through_id = GREATEST(billing.mrr_checkpoint_watermark.projected_through_id, EXCLUDED.projected_through_id),
    max_log_occurred_at = CASE
        WHEN billing.mrr_checkpoint_watermark.max_log_occurred_at IS NULL THEN EXCLUDED.max_log_occurred_at
        WHEN EXCLUDED.max_log_occurred_at IS NULL THEN billing.mrr_checkpoint_watermark.max_log_occurred_at
        ELSE GREATEST(billing.mrr_checkpoint_watermark.max_log_occurred_at, EXCLUDED.max_log_occurred_at)
    END,
    updated_at = now();

-- name: MarkMRRMerchantBackfilled :exec
INSERT INTO billing.mrr_checkpoint_watermark (
    merchant_id, max_log_occurred_at, backfill_cursor, backfilled_at, updated_at
)
SELECT sqlc.arg(merchant_id)::uuid,
       (SELECT max(l.occurred_at) FROM billing.mrr_log l WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid),
       NULL,
       now(),
       now()
ON CONFLICT (merchant_id) DO UPDATE SET
    max_log_occurred_at = GREATEST(billing.mrr_checkpoint_watermark.max_log_occurred_at, EXCLUDED.max_log_occurred_at),
    backfill_cursor = NULL,
    backfilled_at = COALESCE(billing.mrr_checkpoint_watermark.backfilled_at, EXCLUDED.backfilled_at),
    updated_at = now();

-- name: DeleteMRRCheckpointsAfter :exec
DELETE FROM billing.mrr_checkpoint_daily
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND day_utc > sqlc.arg(dirty_from)::date;

-- name: RebuildMRRCheckpointsAfter :exec
WITH base AS (
    SELECT DISTINCT ON (c.currency, c.product_id, c.psp_id)
           c.currency, c.product_id, c.psp_id, c.mrr, c.logos, c.customer_logos
    FROM billing.mrr_checkpoint_daily c
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
      AND c.day_utc <= sqlc.arg(dirty_from)::date
    ORDER BY c.currency, c.product_id, c.psp_id, c.day_utc DESC
), daily AS (
    SELECT h.currency, h.product_id, h.psp_id,
           ((h.bucket_at AT TIME ZONE 'UTC')::date + 1) AS ckpt_day,
           sum(h.mrr_delta)::bigint AS mrr_delta,
           sum(h.logo_delta)::bigint AS logo_delta,
           sum(h.customer_logo_delta)::bigint AS customer_logo_delta
    FROM billing.mrr_rollup_hourly h
    WHERE h.merchant_id = sqlc.arg(merchant_id)::uuid
      AND h.bucket_at >= (sqlc.arg(dirty_from)::date::timestamp AT TIME ZONE 'UTC')
    GROUP BY h.currency, h.product_id, h.psp_id, ((h.bucket_at AT TIME ZONE 'UTC')::date + 1)
)
INSERT INTO billing.mrr_checkpoint_daily (
    merchant_id, currency, product_id, psp_id, day_utc, mrr, logos, customer_logos
)
SELECT sqlc.arg(merchant_id)::uuid, d.currency, d.product_id, d.psp_id, d.ckpt_day,
       (COALESCE(b.mrr, 0) + sum(d.mrr_delta) OVER w)::bigint,
       (COALESCE(b.logos, 0) + sum(d.logo_delta) OVER w)::bigint,
       (COALESCE(b.customer_logos, 0) + sum(d.customer_logo_delta) OVER w)::bigint
FROM daily d
LEFT JOIN base b
  ON b.currency = d.currency AND b.product_id = d.product_id AND b.psp_id = d.psp_id
WINDOW w AS (PARTITION BY d.currency, d.product_id, d.psp_id ORDER BY d.ckpt_day ROWS UNBOUNDED PRECEDING)
ON CONFLICT (merchant_id, currency, product_id, psp_id, day_utc) DO UPDATE SET
    mrr            = EXCLUDED.mrr,
    logos          = EXCLUDED.logos,
    customer_logos = EXCLUDED.customer_logos;

-- name: ClearMRRCheckpointDirty :exec
UPDATE billing.mrr_checkpoint_watermark
SET dirty_from = NULL,
    checkpoint_through = GREATEST(
        checkpoint_through,
        (SELECT max(day_utc) FROM billing.mrr_checkpoint_daily WHERE merchant_id = sqlc.arg(merchant_id)::uuid)
    ),
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid;

-- name: ListMRRBackfillCustomersChunk :many
SELECT customer_id
FROM (
    SELECT DISTINCT l.customer_id
    FROM billing.mrr_log l
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
      AND l.customer_id > sqlc.arg(after_customer_id)::uuid
    UNION
    SELECT DISTINCT i.customer_id
    FROM billing.mrr_item_intervals i
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
      AND i.customer_id > sqlc.arg(after_customer_id)::uuid
    UNION
    SELECT DISTINCT m.customer_id
    FROM billing.mrr_movements m
    WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid
      AND m.customer_id > sqlc.arg(after_customer_id)::uuid
    UNION
    SELECT DISTINCT ln.customer_id
    FROM billing.mrr_movement_lines ln
    WHERE ln.merchant_id = sqlc.arg(merchant_id)::uuid
      AND ln.customer_id > sqlc.arg(after_customer_id)::uuid
    UNION
    SELECT DISTINCT ep.customer_id
    FROM billing.mrr_cancel_episodes ep
    WHERE ep.merchant_id = sqlc.arg(merchant_id)::uuid
      AND ep.customer_id > sqlc.arg(after_customer_id)::uuid
    UNION
    SELECT DISTINCT rc.customer_id
    FROM billing.mrr_risk_cases rc
    WHERE rc.merchant_id = sqlc.arg(merchant_id)::uuid
      AND rc.customer_id > sqlc.arg(after_customer_id)::uuid
) u
ORDER BY customer_id ASC
LIMIT sqlc.arg(chunk_limit)::integer;

-- name: ListUnbackfilledMRRMerchants :many
-- CROSS-MERCHANT: merchants that have mrr_log rows but have not yet finished
-- initial Layer-2/Layer-3 backfill.
SELECT l.merchant_id
FROM (SELECT DISTINCT merchant_id FROM billing.mrr_log) l
LEFT JOIN billing.mrr_checkpoint_watermark w ON w.merchant_id = l.merchant_id
WHERE w.backfilled_at IS NULL
ORDER BY l.merchant_id ASC
LIMIT sqlc.arg(max_merchants)::integer;

-- name: ListMRRWorkMerchants :many
-- CROSS-MERCHANT: merchants with pending recompute queue rows or dirty daily checkpoints.
SELECT merchant_id
FROM (
    SELECT DISTINCT merchant_id FROM billing.mrr_recompute_queue
    UNION
    SELECT merchant_id FROM billing.mrr_checkpoint_watermark WHERE dirty_from IS NOT NULL
) m
ORDER BY merchant_id ASC
LIMIT sqlc.arg(max_merchants)::integer;
