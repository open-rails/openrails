-- Work blocked on a cause (provider_intents.blocked_by, psp_reads.blocked_by)
-- and the truth of the causes whose truth is a row (blocks.Cause).

-- name: ReleaseBlockedOperations :many
-- Clears a bounded batch of the merchant's operations blocked by cause, each
-- due now, and returns them in deterministic id order for their wakes.
-- everywhere releases every merchant's: a CROSS-MERCHANT release of a
-- deployment-wide cause (the deployment's breaker).
WITH batch AS (
    SELECT merchant_id, id FROM billing.provider_intents
    WHERE (sqlc.arg(everywhere)::boolean OR merchant_id = sqlc.arg(merchant_id)::uuid)
      AND blocked_by = sqlc.arg(cause)::text
    ORDER BY merchant_id, id
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE
)
UPDATE billing.provider_intents pi
SET blocked_by = NULL, next_attempt_at = LEAST(pi.next_attempt_at, sqlc.arg(now)::timestamptz), updated_at = now()
FROM batch
WHERE pi.merchant_id = batch.merchant_id AND pi.id = batch.id
RETURNING pi.merchant_id, pi.id;

-- name: ReleaseBlockedReads :many
-- Clears the merchant's PSP reads blocked by cause, each due now, and
-- returns each PSP they read once, for its job's wake. everywhere releases
-- every merchant's, as ReleaseBlockedOperations does.
WITH released AS (
    UPDATE billing.psp_reads
    SET blocked_by = NULL, due_at = LEAST(due_at, sqlc.arg(now)::timestamptz), updated_at = now()
    WHERE (sqlc.arg(everywhere)::boolean OR merchant_id = sqlc.arg(merchant_id)::uuid)
      AND blocked_by = sqlc.arg(cause)::text
    RETURNING merchant_id, psp_id
)
SELECT DISTINCT merchant_id, psp_id FROM released ORDER BY merchant_id, psp_id;

-- name: NextBlockCause :one
-- CROSS-MERCHANT: the first (merchant, cause) blocking an operation or a read
-- after the cursor: one probe of each blocked index, so a walk of the open
-- causes costs the causes, not the work they hold.
SELECT merchant_id, cause FROM (
    (SELECT merchant_id, blocked_by::text AS cause FROM billing.provider_intents
     WHERE blocked_by IS NOT NULL
       AND (merchant_id, blocked_by) > (sqlc.arg(after_merchant_id)::uuid, sqlc.arg(after_cause)::text)
     ORDER BY merchant_id, blocked_by
     LIMIT 1)
    UNION ALL
    (SELECT merchant_id, blocked_by::text AS cause FROM billing.psp_reads
     WHERE blocked_by IS NOT NULL
       AND (merchant_id, blocked_by) > (sqlc.arg(after_merchant_id)::uuid, sqlc.arg(after_cause)::text)
     ORDER BY merchant_id, blocked_by
     LIMIT 1)
) next
ORDER BY merchant_id, cause
LIMIT 1;

-- name: CountBlockedOperations :many
-- The merchant's operations blocked by cause, by type.
SELECT intent_type, count(*)::bigint AS operations FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND blocked_by = sqlc.arg(cause)::text
GROUP BY intent_type
ORDER BY intent_type;

-- name: CountBlockedReads :one
-- The merchant's subscriptions whose PSP read is blocked by cause.
SELECT count(*)::bigint FROM billing.psp_reads
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND blocked_by = sqlc.arg(cause)::text;

-- name: PSPFailingSince :one
-- Since when the PSP's reads have failed for want of an answer; NULL while
-- they succeed or fail for another reason.
SELECT failing_since FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND failure = 'unreachable';

-- name: ProviderPriceMapped :one
-- Whether a price maps the provider's price reference on the PSP.
SELECT EXISTS (
    SELECT 1 FROM billing.price_psp_bindings
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
      AND sqlc.arg(ref)::text IN (plan_id, price_ref, flex_id, recurring_billing_option_id)
);

-- name: ProviderCustomerLinked :one
-- Whether one customer is linked to the provider's customer reference on the
-- PSP, as converge attributes it: by psp_customers, or on NMI as the one
-- holder of the vault's live cards.
SELECT (EXISTS (
    SELECT 1 FROM billing.psp_customers
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
      AND remote_customer_ref = sqlc.arg(ref)::text
) OR (
    EXISTS (SELECT 1 FROM billing.psps WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(psp_id)::uuid AND rail = 'nmi')
    AND (SELECT count(DISTINCT customer_id) FROM billing.payment_methods
         WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
           AND rail_customer_ref = sqlc.arg(ref)::text AND status <> 'removed') = 1
))::boolean AS linked;

-- name: ProviderChargeKnown :one
-- Whether a payment records the provider's charge on the PSP.
SELECT EXISTS (
    SELECT 1 FROM billing.payments
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
      AND transaction_id = sqlc.arg(ref)::text AND deleted_at IS NULL
);

-- name: ProviderSubscriptionKnown :one
-- Whether a subscription holds the provider's subscription on the PSP (ref is
-- its rail key, billing.rail_subscription_key).
SELECT EXISTS (
    SELECT 1 FROM billing.subscriptions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
      AND rail_subscription_key = sqlc.arg(ref)::text AND deleted_at IS NULL
);

-- name: ListCauseRecords :many
-- The open records of the merchant's finding of a cause to place, a page
-- after the subject cursor: one a placement gave up on is not.
SELECT r.* FROM billing.operator_finding_records r
JOIN billing.operator_findings f ON f.merchant_id = r.merchant_id AND f.id = r.finding_id
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.finding_type = sqlc.arg(finding_type)::text
  AND f.psp_id = sqlc.arg(psp_id)::uuid AND f.cause_key = sqlc.arg(cause_key)::text
  AND r.cleared_at IS NULL AND NOT r.evidence ? 'placement_error' AND r.subject_key > sqlc.arg(after)::text
ORDER BY r.subject_key
LIMIT sqlc.arg(row_limit)::int;

-- name: CausePlaceable :one
-- Whether the merchant's open finding of an orphan cause holds a record to
-- place (ListCauseRecords).
SELECT EXISTS (
    SELECT 1 FROM billing.operator_finding_records r
    JOIN billing.operator_findings f ON f.merchant_id = r.merchant_id AND f.id = r.finding_id
    WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.finding_type = sqlc.arg(finding_type)::text
      AND f.psp_id = sqlc.arg(psp_id)::uuid AND f.cause_key = sqlc.arg(cause_key)::text AND f.resolved_at IS NULL
      AND r.cleared_at IS NULL AND NOT r.evidence ? 'placement_error'
);

-- name: ListOrphanRecords :many
-- Select the open records of a subject on the PSP's orphan findings, but the
-- finding keep_id (the uuid zero keeps none).
SELECT r.* FROM billing.operator_finding_records r
JOIN billing.operator_findings f ON f.merchant_id = r.merchant_id AND f.id = r.finding_id
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.finding_type = ANY(sqlc.arg(finding_types)::text[])
  AND r.subject_key = sqlc.arg(subject_key)::text AND r.cleared_at IS NULL
  AND f.psp_id = sqlc.arg(psp_id)::uuid AND r.finding_id <> sqlc.arg(keep_id)::uuid;

-- name: CauseFindingOpen :one
-- Whether the merchant's finding of a cause is open.
SELECT EXISTS (
    SELECT 1 FROM billing.operator_findings
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
      AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND cause_key = sqlc.arg(cause_key)::text
      AND resolved_at IS NULL
);

-- name: ListOpenTripScopes :many
-- CROSS-MERCHANT: the scopes of the open breaker trips, each with the
-- merchant it opened at (an erasure hold waits for a person). Few.
SELECT DISTINCT merchant_id, scope_key FROM billing.destructive_holds
WHERE cleared_at IS NULL AND scope <> 'erasure'
ORDER BY merchant_id, scope_key;

-- name: ListOpenCauseFindings :many
-- CROSS-MERCHANT: the open findings of causes, one per cause, a page after
-- the cursor.
SELECT id, merchant_id, finding_type, cause_key FROM billing.operator_findings
WHERE finding_type = ANY(sqlc.arg(finding_types)::text[]) AND resolved_at IS NULL
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: CauseHasWork :one
-- Whether anything still waits on the merchant's cause: an operation or a
-- read blocked on it, or another open record of its finding (a held renewal
-- or ending).
SELECT (EXISTS (
    SELECT 1 FROM billing.provider_intents
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND blocked_by = sqlc.arg(cause)::text
) OR EXISTS (
    SELECT 1 FROM billing.psp_reads
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND blocked_by = sqlc.arg(cause)::text
) OR EXISTS (
    SELECT 1 FROM billing.operator_finding_records
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid
      AND cleared_at IS NULL AND subject_key <> sqlc.arg(cause)::text
))::boolean AS waiting;

-- name: LockLatestPSPImport :one
-- The PSP's latest import that has not failed, shared-locked: an Apply,
-- failure or deletion handing its staged records to orphans holds it, so a
-- converge deciding whether the import holds a subscription waits for it.
SELECT id, status, rail FROM billing.imports
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND kind = 'roster' AND status <> 'failed'
ORDER BY created_at DESC, id DESC
LIMIT 1
FOR SHARE;

-- name: ImportStagedUnlanded :one
-- Whether the import staged a provider subscription and has not landed it.
SELECT EXISTS (
    SELECT 1 FROM billing.import_records
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND import_id = sqlc.arg(import_id)::uuid AND kind = 'subscription'
      AND source_id = sqlc.arg(psp_id)::uuid::text || ':' || billing.rail_subscription_key(sqlc.arg(rail)::text, sqlc.arg(subscription_ref)::text)
      AND state IN ('unmatched', 'linked', 'conflict', 'blocked')
);

-- name: UnblockImportRecordsOfPlan :execrows
-- The import records blocked on a provider plan just mapped, for that reason
-- (blocks.UnmappedPlanReason), wait no longer: a linked one's next Apply lands
-- it, an unlinked one waits for its link.
UPDATE billing.import_records
SET state = CASE WHEN customer_id IS NULL THEN 'unmatched' ELSE 'linked' END, reason = NULL, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND state = 'blocked'
  AND kind = 'subscription' AND data->>'plan' = sqlc.arg(plan)::text AND reason = sqlc.arg(reason)::text;

-- name: GetFindingRecord :one
-- One record of a finding as it stands.
SELECT * FROM billing.operator_finding_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid AND subject_key = sqlc.arg(subject_key)::text;

-- name: RedactKeptFacts :exec
-- A kept event's or charge's body leaves its record once placed: the record
-- keeps its keys.
UPDATE billing.operator_finding_records
SET evidence = evidence - 'event' - 'transaction', updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid AND subject_key = sqlc.arg(subject_key)::text
  AND (evidence ? 'event' OR evidence ? 'transaction');
