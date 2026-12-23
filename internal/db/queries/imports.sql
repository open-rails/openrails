-- name: LockMerchantImports :exec
-- One import of a merchant lands at a time, until its transaction ends.
SELECT pg_advisory_xact_lock(hashtextextended('openrails.import:' || sqlc.arg(merchant_id)::uuid::text, 0));

-- name: EnsureBookImport :one
-- The merchant's book; preserves accumulated counts across multi-batch imports.
INSERT INTO billing.imports AS i (merchant_id, kind, status, as_of, imported, updated, skipped, blocked)
VALUES (sqlc.arg(merchant_id)::uuid, 'book', 'landed', sqlc.arg(as_of)::timestamptz, 0, 0, 0, 0)
ON CONFLICT (merchant_id) WHERE kind = 'book' DO UPDATE SET as_of = GREATEST(i.as_of, EXCLUDED.as_of), updated_at = now()
RETURNING *;

-- name: AddImportCounts :exec
UPDATE billing.imports
SET imported = imported + sqlc.arg(imported)::int, updated = updated + sqlc.arg(updated)::int,
    skipped = skipped + sqlc.arg(skipped)::int, blocked = blocked + sqlc.arg(blocked)::int, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: ListImportRecordsBySource :many
-- What earlier runs recorded of these source ids of one kind.
SELECT * FROM billing.import_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND kind = sqlc.arg(kind)::text AND source_id = ANY(sqlc.arg(source_ids)::text[]);

-- name: UpsertImportOutcomes :exec
-- A refused row keeps its landed object. A host book leaves a roster record
-- with the run that staged it. An unresolved row waits for its provider read.
INSERT INTO billing.import_records AS r (merchant_id, import_id, kind, source_id, psp_id, provider_ref, customer_id, object_id, state, reason, pending_end, applied_as_of, first_active_as_of)
SELECT sqlc.arg(merchant_id)::uuid, sqlc.arg(import_id)::uuid, o.kind, o.source_id, NULLIF(o.psp_id, '00000000-0000-0000-0000-000000000000'::uuid),
    NULLIF(o.provider_ref, ''), NULLIF(o.customer_id, '00000000-0000-0000-0000-000000000000'::uuid),
    NULLIF(o.object_id, '00000000-0000-0000-0000-000000000000'::uuid), o.state, NULLIF(o.reason, ''), NULLIF(o.pending_end, '')::jsonb,
    NULLIF(o.observed_at, '')::timestamptz, NULLIF(o.first_active_as_of, '')::timestamptz
FROM unnest(sqlc.arg(kinds)::text[], sqlc.arg(source_ids)::text[], sqlc.arg(psp_ids)::uuid[], sqlc.arg(provider_refs)::text[],
    sqlc.arg(customer_ids)::uuid[], sqlc.arg(object_ids)::uuid[], sqlc.arg(states)::text[], sqlc.arg(reasons)::text[],
    sqlc.arg(pending_ends)::text[], sqlc.arg(observed_ats)::text[], sqlc.arg(first_active_as_ofs)::text[])
    AS o(kind, source_id, psp_id, provider_ref, customer_id, object_id, state, reason, pending_end, observed_at, first_active_as_of)
ON CONFLICT (merchant_id, kind, source_id) DO UPDATE SET
    import_id = CASE WHEN sqlc.arg(book)::boolean AND r.kind = 'subscription' AND r.data IS NOT NULL THEN r.import_id ELSE EXCLUDED.import_id END,
    psp_id = COALESCE(EXCLUDED.psp_id, r.psp_id), provider_ref = COALESCE(EXCLUDED.provider_ref, r.provider_ref),
    customer_id = COALESCE(EXCLUDED.customer_id, r.customer_id),
    object_id = CASE WHEN EXCLUDED.state = 'blocked' THEN r.object_id ELSE EXCLUDED.object_id END,
    state = CASE WHEN EXCLUDED.state = 'blocked' AND r.object_id IS NOT NULL THEN r.state
        WHEN r.state = 'unresolved' AND EXCLUDED.state IN ('awaiting_schedule', 'awaiting_read') THEN r.state ELSE EXCLUDED.state END,
    reason = CASE WHEN r.state = 'unresolved' AND EXCLUDED.state IN ('awaiting_schedule', 'awaiting_read') THEN COALESCE(EXCLUDED.reason, r.reason) ELSE EXCLUDED.reason END,
    pending_end = COALESCE(EXCLUDED.pending_end, r.pending_end), applied_as_of = GREATEST(EXCLUDED.applied_as_of, r.applied_as_of),
    first_active_as_of = COALESCE(LEAST(r.first_active_as_of, EXCLUDED.first_active_as_of), EXCLUDED.first_active_as_of, r.first_active_as_of),
    updated_at = now()
WHERE NOT (sqlc.arg(book)::boolean AND EXCLUDED.state = 'blocked' AND r.data IS NOT NULL)
    AND ROW(r.import_id, r.psp_id, r.provider_ref, r.customer_id, r.object_id, r.state, r.reason, r.pending_end, r.applied_as_of, r.first_active_as_of)
    IS DISTINCT FROM ROW(
        CASE WHEN sqlc.arg(book)::boolean AND r.kind = 'subscription' AND r.data IS NOT NULL THEN r.import_id ELSE EXCLUDED.import_id END,
        COALESCE(EXCLUDED.psp_id, r.psp_id), COALESCE(EXCLUDED.provider_ref, r.provider_ref), COALESCE(EXCLUDED.customer_id, r.customer_id),
        CASE WHEN EXCLUDED.state = 'blocked' THEN r.object_id ELSE EXCLUDED.object_id END,
        CASE WHEN EXCLUDED.state = 'blocked' AND r.object_id IS NOT NULL THEN r.state
            WHEN r.state = 'unresolved' AND EXCLUDED.state IN ('awaiting_schedule', 'awaiting_read') THEN r.state ELSE EXCLUDED.state END,
        CASE WHEN r.state = 'unresolved' AND EXCLUDED.state IN ('awaiting_schedule', 'awaiting_read') THEN COALESCE(EXCLUDED.reason, r.reason) ELSE EXCLUDED.reason END,
        COALESCE(EXCLUDED.pending_end, r.pending_end), GREATEST(EXCLUDED.applied_as_of, r.applied_as_of),
        COALESCE(LEAST(r.first_active_as_of, EXCLUDED.first_active_as_of), EXCLUDED.first_active_as_of, r.first_active_as_of));

-- name: CreatePSPImport :one
INSERT INTO billing.imports (merchant_id, kind, psp_id, rail, status, history_since, rules, imported, updated, skipped, blocked)
VALUES (sqlc.arg(merchant_id)::uuid, 'roster', sqlc.arg(psp_id)::uuid, sqlc.arg(rail)::text, 'pulling', sqlc.narg(history_since)::timestamptz,
    sqlc.arg(rules)::jsonb, 0, 0, 0, 0)
RETURNING *;

-- name: GetPSPImport :one
SELECT * FROM billing.imports WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: LockPSPImport :one
SELECT * FROM billing.imports WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'roster' FOR UPDATE;

-- name: ListPSPImportsPage :many
-- The merchant's roster and book imports, newest first. Implicit internal
-- adoptions (which create an empty or adoption-only book row) are excluded.
SELECT * FROM billing.imports
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(psp_id)::uuid IS NULL OR psp_id = sqlc.narg(psp_id)::uuid)
  AND (
    kind = 'roster'
    OR EXISTS (
      SELECT 1 FROM billing.import_records r
      WHERE r.merchant_id = billing.imports.merchant_id
        AND r.import_id = billing.imports.id
        AND r.source_id NOT LIKE '%-adoption:%'
    )
  )
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (created_at, id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListPSPImportsByIDs :many
SELECT * FROM billing.imports WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY created_at DESC, id DESC;

-- name: UpdatePSPImportRules :one
UPDATE billing.imports SET rules = sqlc.arg(rules)::jsonb, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'roster'
RETURNING *;

-- name: MarkPSPImportPulled :execrows
-- Finishes an active pull or relink without overwriting a later phase.
UPDATE billing.imports SET status = 'pulled', error = NULL, error_code = NULL, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'roster' AND status = 'pulling';

-- name: RequestPSPImportRelink :one
UPDATE billing.imports SET status = 'pulling', error = NULL, error_code = NULL, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'roster'
  AND status IN ('pulled', 'applied')
RETURNING *;

-- name: FailPSPImport :one
-- Marks an active pull or apply failed; error_code is set only on permanent
-- failure. A rescued job from another phase or an already-settled import is
-- left untouched.
UPDATE billing.imports SET status = 'failed', error = sqlc.narg(error)::text, error_code = sqlc.narg(error_code)::text, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'roster'
  AND status IN ('pulling', 'applying') AND status = sqlc.arg(from_status)::text
RETURNING *;

-- name: SetPSPImportRoster :exec
-- The roster was read at pulled_at; history then starts at history_since.
UPDATE billing.imports SET as_of = sqlc.arg(pulled_at)::timestamptz, history_since = sqlc.narg(history_since)::timestamptz,
    history_through = sqlc.narg(history_since)::timestamptz, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'roster' AND status = 'pulling';

-- name: SetPSPImportHistoryThrough :exec
UPDATE billing.imports SET history_through = sqlc.arg(history_through)::timestamptz, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'roster' AND status = 'pulling';

-- name: SetPSPImportApplied :execrows
UPDATE billing.imports SET status = 'applied', error = NULL, error_code = NULL, applied_at = sqlc.arg(applied_at)::timestamptz, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'roster' AND status = 'applying';

-- name: RequestPSPImportApply :one
UPDATE billing.imports SET status = 'applying', error = NULL, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'roster'
  AND status IN ('pulled', 'applied')
RETURNING *;

-- name: DeletePSPImport :execrows
-- Hard delete: the records it last wrote go with it; what it landed stays.
DELETE FROM billing.imports WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'roster';

-- name: GetLatestPSPImportRules :one
-- The rules of the PSP's latest import: a new import starts from them.
SELECT rules FROM billing.imports
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND kind = 'roster'
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: GetPSPImportSuccessor :many
-- A later import of the same PSP that pulled: it supersedes this one.
SELECT n.id FROM billing.imports n
WHERE n.merchant_id = sqlc.arg(merchant_id)::uuid AND n.psp_id = sqlc.arg(psp_id)::uuid AND n.kind = 'roster'
  AND n.created_at > sqlc.arg(created_at)::timestamptz AND n.status IN ('pulled', 'applied')
ORDER BY n.created_at LIMIT 1;

-- name: CountPSPImportRecords :many
-- An import's records: a roster pull counts only its staged provider objects
-- (customer, subscription, transaction), while a book import counts every kind
-- it recorded (including payment_method, grant and purchase).
SELECT r.kind, r.state, count(*)::int AS records
FROM billing.import_records r
JOIN billing.imports i ON i.merchant_id = r.merchant_id AND i.id = r.import_id
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.import_id = sqlc.arg(import_id)::uuid
  AND (i.kind = 'book' OR r.kind IN ('customer', 'subscription', 'transaction'))
GROUP BY r.kind, r.state
ORDER BY r.kind, r.state;

-- name: UpsertPSPImportRecords :exec
-- A pull stages each provider object by its PSP and ref: a re-pull refreshes
-- what the provider says and takes the record into this import; links and
-- outcomes are kept. Once erasure has scrubbed a record, refs still refresh
-- while facts and data stay scrubbed.
INSERT INTO billing.import_records AS prior (merchant_id, import_id, kind, source_id, psp_id, provider_ref, customer_ref, subscription_ref, occurred_at, facts, data, state)
SELECT sqlc.arg(merchant_id)::uuid, sqlc.arg(import_id)::uuid, r.kind, sqlc.arg(psp_id)::uuid::text || ':' ||
    CASE WHEN r.kind = 'subscription' THEN billing.rail_subscription_key(p.rail, r.ref) ELSE r.ref END, sqlc.arg(psp_id)::uuid, r.ref,
    NULLIF(r.customer_ref, ''), NULLIF(r.subscription_ref, ''), NULLIF(r.occurred_at, '0001-01-01 00:00:00+00'::timestamptz), r.facts, r.data, 'unmatched'
FROM unnest(sqlc.arg(kinds)::text[], sqlc.arg(refs)::text[], sqlc.arg(customer_refs)::text[], sqlc.arg(subscription_refs)::text[],
    sqlc.arg(occurred_ats)::timestamptz[], sqlc.arg(facts)::jsonb[], sqlc.arg(data)::jsonb[])
    AS r(kind, ref, customer_ref, subscription_ref, occurred_at, facts, data)
JOIN billing.psps p ON p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(psp_id)::uuid
ON CONFLICT (merchant_id, kind, source_id) DO UPDATE SET import_id = EXCLUDED.import_id, provider_ref = EXCLUDED.provider_ref, customer_ref = EXCLUDED.customer_ref,
    subscription_ref = EXCLUDED.subscription_ref, occurred_at = EXCLUDED.occurred_at,
    facts = CASE WHEN prior.erased_at IS NOT NULL THEN COALESCE(prior.facts, '{}'::jsonb) ELSE EXCLUDED.facts END,
    data = CASE WHEN prior.erased_at IS NOT NULL THEN COALESCE(prior.data, '{}'::jsonb) ELSE EXCLUDED.data END,
    updated_at = now();

-- name: MergePSPImportRecords :exec
-- Facts a provider states across several reads (a CCBill member's signup,
-- then its end) fill one record: each read's keys replace only their own.
-- Once erasure has scrubbed a record, refs still refresh while facts and data
-- stay scrubbed.
INSERT INTO billing.import_records AS prior (merchant_id, import_id, kind, source_id, psp_id, provider_ref, customer_ref, subscription_ref, occurred_at, facts, data, state)
SELECT sqlc.arg(merchant_id)::uuid, sqlc.arg(import_id)::uuid, r.kind, sqlc.arg(psp_id)::uuid::text || ':' ||
    CASE WHEN r.kind = 'subscription' THEN billing.rail_subscription_key(p.rail, r.ref) ELSE r.ref END, sqlc.arg(psp_id)::uuid, r.ref,
    NULLIF(r.customer_ref, ''), NULLIF(r.subscription_ref, ''), NULLIF(r.occurred_at, '0001-01-01 00:00:00+00'::timestamptz), r.facts, r.data, 'unmatched'
FROM unnest(sqlc.arg(kinds)::text[], sqlc.arg(refs)::text[], sqlc.arg(customer_refs)::text[], sqlc.arg(subscription_refs)::text[],
    sqlc.arg(occurred_ats)::timestamptz[], sqlc.arg(facts)::jsonb[], sqlc.arg(data)::jsonb[])
    AS r(kind, ref, customer_ref, subscription_ref, occurred_at, facts, data)
JOIN billing.psps p ON p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(psp_id)::uuid
ON CONFLICT (merchant_id, kind, source_id) DO UPDATE SET import_id = EXCLUDED.import_id, provider_ref = EXCLUDED.provider_ref,
    customer_ref = COALESCE(EXCLUDED.customer_ref, prior.customer_ref),
    subscription_ref = COALESCE(EXCLUDED.subscription_ref, prior.subscription_ref),
    occurred_at = COALESCE(EXCLUDED.occurred_at, prior.occurred_at),
    facts = CASE WHEN prior.erased_at IS NOT NULL THEN COALESCE(prior.facts, '{}'::jsonb) ELSE COALESCE(prior.facts, '{}'::jsonb) || EXCLUDED.facts END,
    data = CASE WHEN prior.erased_at IS NOT NULL THEN COALESCE(prior.data, '{}'::jsonb) ELSE COALESCE(prior.data, '{}'::jsonb) || EXCLUDED.data END,
    updated_at = now();

-- name: ListPSPImportRecordsByKind :many
-- One kind's records in id order, for linking and attribution.
SELECT * FROM billing.import_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND import_id = sqlc.arg(import_id)::uuid AND kind = sqlc.arg(kind)::text
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListPSPImportRecordsPage :many
SELECT r.*
FROM billing.import_records r
JOIN billing.imports i ON i.merchant_id = r.merchant_id AND i.id = r.import_id
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.import_id = sqlc.arg(import_id)::uuid
  AND (i.kind = 'book' OR r.kind IN ('customer', 'subscription', 'transaction'))
  AND (sqlc.narg(state)::text IS NULL OR r.state = sqlc.narg(state)::text)
  AND (sqlc.narg(kind)::text IS NULL OR r.kind = sqlc.narg(kind)::text)
  AND r.id > sqlc.arg(after_id)::uuid
ORDER BY r.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListPSPImportRecordsByIDs :many
SELECT r.*
FROM billing.import_records r
JOIN billing.imports i ON i.merchant_id = r.merchant_id AND i.id = r.import_id
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.import_id = sqlc.arg(import_id)::uuid
  AND r.id = ANY(sqlc.arg(ids)::uuid[])
  AND (i.kind = 'book' OR r.kind IN ('customer', 'subscription', 'transaction'))
ORDER BY r.id;

-- name: SetPSPImportRecordLinks :exec
-- Rules decided these records; landed ones keep their outcome.
UPDATE billing.import_records r
SET state = l.state, customer_id = NULLIF(l.customer_id, '00000000-0000-0000-0000-000000000000'::uuid), linked_via = NULLIF(l.linked_via, ''),
    reason = NULLIF(l.reason, ''), updated_at = now()
FROM unnest(sqlc.arg(ids)::uuid[], sqlc.arg(states)::text[], sqlc.arg(customer_ids)::uuid[], sqlc.arg(linked_vias)::text[], sqlc.arg(reasons)::text[])
    AS l(id, state, customer_id, linked_via, reason)
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.import_id = sqlc.arg(import_id)::uuid AND r.id = l.id
  AND r.state IN ('unmatched', 'linked', 'conflict', 'blocked');

-- name: SetPSPImportRecordManualLinks :execrows
UPDATE billing.import_records r
SET manual_customer_id = NULLIF(l.customer_id, '00000000-0000-0000-0000-000000000000'::uuid), updated_at = now()
FROM unnest(sqlc.arg(ids)::uuid[], sqlc.arg(customer_ids)::uuid[]) AS l(id, customer_id)
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.import_id = sqlc.arg(import_id)::uuid AND r.id = l.id
  AND r.kind IN ('customer', 'subscription', 'transaction');

-- name: SetPSPImportRecordManualPrices :execrows
-- The prices the merchant picked by hand for subscriptions; the nil uuid clears one.
UPDATE billing.import_records r
SET manual_price_id = NULLIF(l.price_id, '00000000-0000-0000-0000-000000000000'::uuid), updated_at = now()
FROM unnest(sqlc.arg(ids)::uuid[], sqlc.arg(price_ids)::uuid[]) AS l(id, price_id)
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.import_id = sqlc.arg(import_id)::uuid AND r.id = l.id AND r.kind = 'subscription';

-- name: ListPSPImportLinkedCustomers :many
-- The customers with records waiting to land, in order.
SELECT DISTINCT customer_id::uuid AS customer_id FROM billing.import_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND import_id = sqlc.arg(import_id)::uuid AND state = 'linked'
  AND (facts IS NOT NULL OR data IS NOT NULL)
  AND kind IN ('customer', 'subscription') AND customer_id > sqlc.arg(after_customer_id)::uuid
ORDER BY 1
LIMIT sqlc.arg(row_limit)::int;

-- name: ListPSPImportCustomerRecords :many
-- Every linked or landed record of these customers: a book carries a
-- customer whole.
SELECT * FROM billing.import_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND import_id = sqlc.arg(import_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND (facts IS NOT NULL OR data IS NOT NULL)
  AND state NOT IN ('unmatched', 'conflict', 'blocked')
ORDER BY customer_id, kind, id;

-- name: SetPSPImportRecordsLanded :exec
-- The records a landing book carried, landed as their customer.
UPDATE billing.import_records r SET state = 'landed', object_id = r.customer_id, reason = NULL, updated_at = now()
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.import_id = sqlc.arg(import_id)::uuid AND r.id = ANY(sqlc.arg(ids)::uuid[])
  AND r.state = 'linked';

-- name: ListPSPImportLinkedPlans :many
-- The provider plans the linked subscriptions name.
SELECT DISTINCT data->>'plan' AS plan FROM billing.import_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND import_id = sqlc.arg(import_id)::uuid AND kind = 'subscription' AND state = 'linked'
  AND (data->>'plan') IS NOT NULL
  AND COALESCE(data->>'plan', '') <> ''
ORDER BY 1;

-- name: ListPSPProviderPrices :many
-- The live provider prices mirroring these provider objects of one PSP.
SELECT COALESCE(b.plan_id, b.price_ref, b.recurring_billing_option_id)::text AS ref, price.public_id, price.amount, price.currency,
    price.billing_interval_hours, price.billing_interval_months
FROM billing.price_psp_bindings b
JOIN billing.prices price ON price.merchant_id = b.merchant_id AND price.id = b.price_id
WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.psp_id = sqlc.arg(psp_id)::uuid AND price.provider_owned AND price.deleted_at IS NULL
  AND (b.plan_id = ANY(sqlc.arg(refs)::text[]) OR b.price_ref = ANY(sqlc.arg(refs)::text[]) OR b.recurring_billing_option_id = ANY(sqlc.arg(refs)::text[]));

-- name: ListPSPProviderPricesOfPSP :many
-- Every live provider price bound to one PSP, archived ones included, for
-- rails whose subscriptions name no provider object (CCBill).
SELECT price.id, price.public_id, price.amount, price.currency, price.billing_interval_hours, price.billing_interval_months
FROM billing.price_psp_bindings b
JOIN billing.prices price ON price.merchant_id = b.merchant_id AND price.id = b.price_id
WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.psp_id = sqlc.arg(psp_id)::uuid AND price.provider_owned AND price.deleted_at IS NULL
ORDER BY price.public_id;

-- name: ListPSPSubscriptionsToRespell :many
-- The PSP's live subscriptions a provider read names by identity but spells
-- otherwise.
SELECT s.id FROM billing.subscriptions s
JOIN billing.psps p ON p.merchant_id = s.merchant_id AND p.id = s.psp_id
CROSS JOIN unnest(sqlc.arg(refs)::text[]) AS r(ref)
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(psp_id)::uuid AND s.deleted_at IS NULL
  AND s.rail_subscription_key = billing.rail_subscription_key(p.rail, r.ref)
  AND s.rail_subscription_id <> r.ref;

-- name: RespellPSPSubscriptions :many
-- The provider's spelling of a provider id wins: a provider read naming the
-- PSP's subscriptions by identity rewrites those spelled otherwise.
UPDATE billing.subscriptions s SET rail_subscription_id = r.ref
FROM billing.psps p CROSS JOIN unnest(sqlc.arg(refs)::text[]) AS r(ref)
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(psp_id)::uuid
  AND s.merchant_id = p.merchant_id AND s.id = ANY(sqlc.arg(ids)::uuid[]) AND s.psp_id = p.id AND s.deleted_at IS NULL
  AND s.rail_subscription_key = billing.rail_subscription_key(p.rail, r.ref)
  AND s.rail_subscription_id <> r.ref
RETURNING s.*;

-- name: MarkImportUnresolved :one
-- A read of its provider could not settle an imported subscription that has
-- not ended: one that has is history, and nothing is raised for it.
UPDATE billing.import_records r SET state = 'unresolved', reason = sqlc.arg(reason)::text, updated_at = now()
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.object_id = sqlc.arg(object_id)::uuid AND r.kind = 'subscription'
  AND r.state IN ('awaiting_schedule', 'awaiting_read', 'read', 'unresolved')
  AND EXISTS (SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id = r.merchant_id AND s.id = r.object_id
      AND s.status <> 'ended' AND s.deleted_at IS NULL)
RETURNING r.import_id, r.psp_id;

-- name: ListPSPImportUnlandedSubscriptions :many
-- The import's staged subscriptions it did not land, a page after the
-- cursor: what its review queue hands to orphans once it is applied, failed
-- or deleted.
SELECT * FROM billing.import_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND import_id = sqlc.arg(import_id)::uuid AND kind = 'subscription'
  AND state IN ('unmatched', 'linked', 'conflict', 'blocked') AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- One PSP's live linked book: statuses that still bill or grant access, with a
-- rail handle. The roster plausibility breaker is measured against it.
-- name: CountLiveLinkedSubscriptionsForPSP :one
SELECT count(*) FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND status IN ('active', 'past_due')
  AND rail_subscription_id IS NOT NULL
  AND deleted_at IS NULL;

-- name: FillMissingImportedStarts :many
-- A book's start date for imported subscriptions whose start is still unknown,
-- even when a provider read already ran without stating a start date (e.g. CCBill,
-- where StampProviderRead falls back to created_at to satisfy subscriptions_started_check).
UPDATE billing.subscriptions s
SET started_at = r.started_at, row_version = s.row_version + 1, updated_at = sqlc.arg(now)::timestamptz
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(id uuid, started_at timestamptz)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = r.id
  AND s.deleted_at IS NULL
  AND (
      s.started_at IS NULL
      OR (s.rail = 'ccbill' AND s.started_at = s.created_at AND r.started_at < s.started_at)
  )
  AND r.started_at <= sqlc.arg(now)::timestamptz
  AND (s.ended_at IS NULL OR r.started_at <= s.ended_at)
RETURNING s.*;
