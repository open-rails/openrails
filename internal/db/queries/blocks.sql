-- Orphans: provider facts kept under the cause that stops OpenRails placing
-- them (blocks.Cause), and the truth of each cause.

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
-- The open items of the merchant's incident of a cause to place, a page
-- after the key cursor: one a placement gave up on is not.
SELECT r.* FROM billing.incident_items r
JOIN billing.incidents f ON f.id = r.incident_id
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.type = sqlc.arg(type)::text
  AND f.psp_id = sqlc.arg(psp_id)::uuid AND f.subject = sqlc.arg(cause)::text
  AND r.cleared_at IS NULL AND NOT r.body ? 'placement_error' AND r.key > sqlc.arg(after)::text
ORDER BY r.key
LIMIT sqlc.arg(row_limit)::int;

-- name: CausePlaceable :one
-- Whether the merchant's open incident of an orphan cause holds an item to
-- place (ListCauseRecords).
SELECT EXISTS (
    SELECT 1 FROM billing.incident_items r
    JOIN billing.incidents f ON f.id = r.incident_id
    WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.type = sqlc.arg(type)::text
      AND f.psp_id = sqlc.arg(psp_id)::uuid AND f.subject = sqlc.arg(cause)::text AND f.state <> 'resolved'
      AND r.cleared_at IS NULL AND NOT r.body ? 'placement_error'
);

-- name: ListOrphanRecords :many
-- Select the open items of a key on the PSP's orphan incidents, but the
-- incident keep_id (the uuid zero keeps none).
SELECT r.* FROM billing.incident_items r
JOIN billing.incidents f ON f.id = r.incident_id
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.type = ANY(sqlc.arg(types)::text[])
  AND r.key = sqlc.arg(key)::text AND r.cleared_at IS NULL
  AND f.psp_id = sqlc.arg(psp_id)::uuid AND r.incident_id <> sqlc.arg(keep_id)::uuid;

-- name: IncidentOpen :one
-- Whether the incident of a type, PSP and subject is open, a merchant's or
-- the deployment's.
SELECT EXISTS (
    SELECT 1 FROM billing.incidents
    WHERE type = sqlc.arg(type)::text AND subject = sqlc.arg(subject)::text
      AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid
      AND state = 'open'
);

-- name: ListUnlandedNMISchedulesByVault :many
-- Parked orphan subscriptions on the named vaults that no local subscription holds.
SELECT DISTINCT (r.body->>'customer')::text AS vault, (r.body->>'subscription')::text AS schedule_id
FROM billing.incidents f
JOIN billing.incident_items r ON r.incident_id = f.id AND r.merchant_id = f.merchant_id
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.psp_id = sqlc.arg(psp_id)::uuid
  AND f.type = 'orphan.unplaced' AND f.state = 'open'
  AND r.cleared_at IS NULL AND NOT r.body ? 'placement_error'
  AND r.body->>'orphan' = 'subscription' AND r.body->>'rail' = 'nmi'
  AND r.body->>'customer' = ANY(sqlc.arg(vaults)::text[])
  AND r.body->>'subscription' <> ''
  AND NOT EXISTS (
      SELECT 1 FROM billing.subscriptions s
      WHERE s.merchant_id = f.merchant_id AND s.psp_id = f.psp_id
        AND s.rail_subscription_key = r.body->>'subscription' AND s.deleted_at IS NULL
  );

-- name: ListOpenCauseIncidents :many
-- CROSS-MERCHANT: the open incidents of orphan causes, one per cause, a page
-- after the cursor.
SELECT id, merchant_id::uuid AS merchant_id, type, subject FROM billing.incidents
WHERE type = ANY(sqlc.arg(types)::text[]) AND state = 'open' AND merchant_id IS NOT NULL
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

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

-- name: GetIncidentItem :one
-- One item of an incident as it stands.
SELECT * FROM billing.incident_items
WHERE incident_id = sqlc.arg(incident_id)::uuid AND key = sqlc.arg(key)::text;

-- name: RedactKeptFacts :exec
-- A kept event's or charge's body leaves its item once placed: the item
-- keeps its keys.
UPDATE billing.incident_items
SET body = body - 'event' - 'transaction', updated_at = now()
WHERE incident_id = sqlc.arg(incident_id)::uuid AND key = sqlc.arg(key)::text
  AND (body ? 'event' OR body ? 'transaction');

-- name: ListUnlinkedNoMoneyTransactionOrphans :many
-- CROSS-MERCHANT: open NMI kept transaction items on open customer.unlinked
-- orphan.unplaced incidents whose stored transaction has no succeeded
-- money-moving action (sale, refund or credit), keyset-paged by
-- (incident_id, key).
SELECT r.*
FROM billing.incident_items r
JOIN billing.incidents f ON f.id = r.incident_id
WHERE f.type = 'orphan.unplaced' AND f.state = 'open' AND f.merchant_id IS NOT NULL
  AND left(f.subject, 18) = 'customer.unlinked:'
  AND r.cleared_at IS NULL
  AND r.body->>'orphan' = 'transaction'
  AND r.body->>'rail' = 'nmi'
  AND jsonb_typeof(r.body->'transaction'->'Actions') = 'array'
  AND NOT EXISTS (
      SELECT 1 FROM jsonb_array_elements(r.body->'transaction'->'Actions') a
      WHERE lower(btrim(a->>'ActionType')) IN ('sale', 'refund', 'credit')
        AND btrim(a->>'Success') = '1'
  )
  AND (r.incident_id, r.key) > (sqlc.arg(after_incident_id)::uuid, sqlc.arg(after_key)::text)
ORDER BY r.incident_id, r.key
LIMIT sqlc.arg(row_limit)::int;

-- name: ListHighTransactionOnlyUnlinkedOrphans :many
-- CROSS-MERCHANT: open customer.unlinked orphan.unplaced incidents still
-- above low severity or needing a person while holding only kept transaction
-- items (no live subscription, price, event, or placement_error), keyset-paged
-- by id.
SELECT f.id, f.merchant_id::uuid AS merchant_id
FROM billing.incidents f
WHERE f.type = 'orphan.unplaced' AND f.state = 'open' AND f.merchant_id IS NOT NULL
  AND left(f.subject, 18) = 'customer.unlinked:'
  AND (f.severity <> 'low' OR f.needs_person)
  AND EXISTS (
      SELECT 1 FROM billing.incident_items r
      WHERE r.incident_id = f.id AND r.cleared_at IS NULL
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.incident_items r
      WHERE r.incident_id = f.id AND r.cleared_at IS NULL
        AND (COALESCE(r.body->>'orphan', '') <> 'transaction' OR r.body ? 'placement_error')
  )
  AND f.id > sqlc.arg(after_id)::uuid
ORDER BY f.id
LIMIT sqlc.arg(row_limit)::int;
