-- billing.psps: merchant-scoped PSP identities. A PSP's configuration
-- (settings, credentials, archived) is its document in a file or Vault; a row
-- holds the identity history points at and what OpenRails discovers.

-- name: SetPSPLivePostureProof :exec
UPDATE billing.psps SET live_posture_proof = sqlc.arg(digest)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: ClearPSPLivePostureProof :exec
UPDATE billing.psps SET live_posture_proof = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND live_posture_proof = sqlc.arg(digest)::text;

-- name: HasPSPLivePostureProof :one
SELECT EXISTS (
    SELECT 1 FROM billing.psps
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
      AND live_posture_proof = sqlc.arg(digest)::text
);

-- name: RegisterPSP :one
-- Records a PSP document's identity under its natural-key id, current under
-- the document's key, with its declared environment: every non-live
-- environment is one money class, so a declaration moving between them
-- corrects the row in place, except Solana whose network is immutable.
-- An identity another merchant owns answers no row;
-- a key another current PSP of the merchant holds violates psps_key_key.
INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id)
VALUES (sqlc.arg(id)::uuid, sqlc.arg(merchant_id)::uuid, sqlc.arg(key)::text,
        lower(sqlc.arg(rail)::text), sqlc.arg(environment)::text, sqlc.arg(account_id)::text)
ON CONFLICT (rail, live, account_id) DO UPDATE SET
    key = EXCLUDED.key,
    environment = EXCLUDED.environment,
    superseded_at = NULL,
    updated_at = now()
WHERE billing.psps.merchant_id = EXCLUDED.merchant_id
  AND (billing.psps.rail <> 'solana' OR billing.psps.environment = EXCLUDED.environment)
RETURNING *;

-- name: PSPHeldBilling :one
-- What needs the PSP's own account: cards in its vault, subscriptions it
-- bills itself, and OpenRails-run subscriptions renewing on it.
SELECT
    (SELECT count(*) FROM billing.payment_methods m
     WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.psp_id = sqlc.arg(psp_id)::uuid
       AND m.status IN ('active', 'requires_action'))::bigint AS vaulted_methods,
    (SELECT count(*) FROM billing.subscriptions s
     WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid
       AND s.collection_policy <> 'engine' AND s.status <> 'ended' AND s.deleted_at IS NULL)::bigint AS provider_subscriptions,
    (SELECT count(*) FROM billing.subscriptions s
     WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid
       AND s.collection_policy = 'engine' AND s.status <> 'ended' AND s.deleted_at IS NULL)::bigint AS engine_subscriptions;

-- name: SupersedePSP :execrows
-- The PSP's key now names another account: it drains and releases its
-- gateway account's fingerprint. Guarded by superseded_at IS NULL so concurrent
-- replicas reloading the same transition do not double-report the move.
UPDATE billing.psps
SET superseded_at = now(), credential_fingerprint = NULL, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND superseded_at IS NULL;

-- name: GetPSP :one
SELECT * FROM billing.psps
WHERE psps.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1;

-- name: ListPSPsForMerchant :many
-- Every PSP identity of the merchant, both environments and superseded ones
-- included, oldest first.
SELECT * FROM billing.psps
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY created_at, id;

-- CROSS-MERCHANT: PSP ownership by the global (rail, money class, account_id)
-- natural key, for webhook routing and the uniqueness preflight, both of which
-- run before any merchant context exists.
-- name: ResolvePSPOwnerByRailIdentity :one
SELECT id, merchant_id, key, rail, environment, account_id, superseded_at
FROM billing.psps
WHERE rail = lower(sqlc.arg(rail)::text)
  AND live = sqlc.arg(live)::bool
  AND account_id = sqlc.arg(account_id)::text;

-- CROSS-MERCHANT: an ordered page of merchants after the cursor holding a
-- current PSP on one of the named rails (undeleted merchant). Ids only; each
-- merchant's PSPs are read inside its own scope, where its configuration says
-- which are archived.
-- name: ListRailArmedMerchants :many
SELECT DISTINCT p.merchant_id
FROM billing.psps p
JOIN billing.merchants m ON m.id = p.merchant_id
WHERE p.rail = ANY(sqlc.arg(rails)::text[])
  AND p.superseded_at IS NULL
  AND m.deleted_at IS NULL
  AND (sqlc.narg(after_merchant_id)::uuid IS NULL OR p.merchant_id > sqlc.narg(after_merchant_id)::uuid)
ORDER BY p.merchant_id
LIMIT sqlc.arg(merchant_limit)::int;

-- name: GetPSPForCutoverWrite :one
SELECT * FROM billing.psps
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
FOR SHARE;

-- name: CountPSPOpenObligations :many
SELECT psp.id AS psp_id,
       ((SELECT count(*) FROM billing.subscriptions sub
          WHERE sub.merchant_id = psp.merchant_id AND sub.psp_id = psp.id
            AND sub.status IN ('active', 'past_due') AND sub.deleted_at IS NULL)
      + (SELECT count(*) FROM billing.payments payment
          WHERE payment.merchant_id = psp.merchant_id AND payment.psp_id = psp.id
            AND payment.status = 'pending' AND payment.deleted_at IS NULL)
      + (SELECT count(*) FROM billing.actions intent
          WHERE intent.merchant_id = psp.merchant_id AND intent.psp_id = psp.id
            AND intent.status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify'))
       )::bigint AS open_obligations
FROM billing.psps psp
WHERE psp.merchant_id = sqlc.arg(merchant_id)::uuid AND psp.id = ANY(sqlc.arg(psp_ids)::uuid[]);

-- name: ListPSPsDeletable :many
-- Reports whether each named PSP has zero tied billing history across every
-- ledger, catalog binding, import, and audit table referencing billing.psps
-- (or its self-scoped card vault), and can therefore be permanently deleted.
SELECT psp.id AS psp_id,
       (NOT EXISTS (SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id = psp.merchant_id AND s.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.payments p WHERE p.merchant_id = psp.merchant_id AND p.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.payment_attempts pa WHERE pa.merchant_id = psp.merchant_id AND pa.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.payment_collections pc WHERE pc.merchant_id = psp.merchant_id AND pc.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.invoices inv WHERE inv.merchant_id = psp.merchant_id AND inv.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.checkout_sessions cs WHERE cs.merchant_id = psp.merchant_id AND cs.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.payment_methods pm WHERE pm.merchant_id = psp.merchant_id AND (pm.psp_id = psp.id OR pm.card_vault_id IN (SELECT cv.id FROM billing.card_vaults cv WHERE cv.merchant_id = psp.merchant_id AND cv.psp_id = psp.id)))
    AND NOT EXISTS (SELECT 1 FROM billing.mandates m WHERE m.merchant_id = psp.merchant_id AND m.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.disputes d WHERE d.merchant_id = psp.merchant_id AND d.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.actions a WHERE a.merchant_id = psp.merchant_id AND (a.psp_id = psp.id OR a.card_vault_id IN (SELECT cv.id FROM billing.card_vaults cv WHERE cv.merchant_id = psp.merchant_id AND cv.psp_id = psp.id)))
    AND NOT EXISTS (SELECT 1 FROM billing.webhook_events w WHERE w.merchant_id = psp.merchant_id AND (w.psp_id = psp.id OR w.card_vault_id IN (SELECT cv.id FROM billing.card_vaults cv WHERE cv.merchant_id = psp.merchant_id AND cv.psp_id = psp.id)))
    AND NOT EXISTS (SELECT 1 FROM billing.imports imp WHERE imp.merchant_id = psp.merchant_id AND imp.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.import_records ir WHERE ir.merchant_id = psp.merchant_id AND ir.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.psp_customers pcust WHERE pcust.merchant_id = psp.merchant_id AND pcust.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.prices pr WHERE pr.merchant_id = psp.merchant_id AND pr.provider_psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.price_psp_bindings pb WHERE pb.merchant_id = psp.merchant_id AND pb.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.solana_plans sp WHERE sp.merchant_id = psp.merchant_id AND sp.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.retired_credentials rc WHERE rc.merchant_id = psp.merchant_id AND (rc.psp_id = psp.id OR rc.card_vault_id IN (SELECT cv.id FROM billing.card_vaults cv WHERE cv.merchant_id = psp.merchant_id AND cv.psp_id = psp.id)))
    AND NOT EXISTS (SELECT 1 FROM billing.maintenance_runs mr WHERE mr.merchant_id = psp.merchant_id AND mr.psp_id = psp.id)
    AND NOT EXISTS (SELECT 1 FROM billing.mrr_movement_lines ml WHERE ml.merchant_id = psp.merchant_id AND ml.psp_id = psp.id)
       )::bool AS deletable
FROM billing.psps psp
WHERE psp.merchant_id = sqlc.arg(merchant_id)::uuid AND psp.id = ANY(sqlc.arg(psp_ids)::uuid[]);

-- name: LockPSPForDelete :one
SELECT id FROM billing.psps
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: DeletePSPSyncState :exec
DELETE FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (psp_id = sqlc.arg(psp_id)::uuid
       OR card_vault_id IN (SELECT cv.id FROM billing.card_vaults cv WHERE cv.merchant_id = sqlc.arg(merchant_id)::uuid AND cv.psp_id = sqlc.arg(psp_id)::uuid));

-- name: DeletePSPReadsForPSP :exec
DELETE FROM billing.psp_reads
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: DeleteProviderSchedulesForPSP :exec
DELETE FROM billing.provider_schedules
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: DeletePSPIncidents :exec
DELETE FROM billing.incidents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: DeletePSPCardVaults :exec
DELETE FROM billing.card_vaults
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: DeletePSP :execrows
DELETE FROM billing.psps
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: SetPSPCredentialsValidated :exec
-- When the provider last accepted the PSP's credentials. Validating live
-- credentials also clears any stale credential-related failure on
-- psp_sync_state so Connections stops reporting missing or refused credentials
-- immediately while leaving stale_since, read_at, and caught_up_at untouched.
WITH validated AS (
    UPDATE billing.psps
    SET credentials_validated_at = sqlc.narg(validated_at)::timestamptz, updated_at = now()
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND superseded_at IS NULL
    RETURNING merchant_id, id
)
UPDATE billing.psp_sync_state s
SET failing_since = NULL, failed_at = NULL, failure = NULL, updated_at = now()
FROM validated v
WHERE s.merchant_id = v.merchant_id
  AND s.psp_id = v.id
  AND sqlc.narg(validated_at)::timestamptz IS NOT NULL
  AND s.failure IN ('not_configured', 'credentials_refused');

-- name: SetPSPWebhookEndpoint :exec
-- The provider webhook endpoint OpenRails manages for the PSP.
UPDATE billing.psps SET webhook_endpoint_id = sqlc.narg(endpoint_id)::text, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND superseded_at IS NULL;

-- name: SetPSPCredentialFingerprint :execrows
-- Records the keyed fingerprint of the credential naming the PSP's gateway
-- account. The live fingerprint index refuses it when another PSP on the rail
-- already holds it.
UPDATE billing.psps SET credential_fingerprint = sqlc.arg(fingerprint)::text, credential_duplicate_at = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND superseded_at IS NULL;

-- name: ClearPSPCredentialFingerprint :exec
-- An archived PSP releases its gateway account.
UPDATE billing.psps SET credential_fingerprint = NULL, credential_duplicate_at = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND (credential_fingerprint IS NOT NULL OR credential_duplicate_at IS NOT NULL);

-- name: MarkPSPCredentialDuplicate :execrows
-- The PSP declares a gateway account another live PSP already declares.
UPDATE billing.psps SET credential_fingerprint = sqlc.narg(fingerprint)::text,
    credential_duplicate_at = COALESCE(credential_duplicate_at, sqlc.arg(found_at)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND superseded_at IS NULL;

-- name: ClearPSPCredentialDuplicate :exec
UPDATE billing.psps SET credential_duplicate_at = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND credential_duplicate_at IS NOT NULL;


-- name: SetPSPWebhookDigest :exec
-- The configuration digest the PSP's managed webhook endpoint was settled at.
UPDATE billing.psps SET webhook_digest = sqlc.arg(digest)::text, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND superseded_at IS NULL;

-- name: ListPSPWebhookDigests :many
-- The merchant's current PSPs on the rail, each with the configuration digest
-- its webhook endpoint was last settled at.
SELECT id, webhook_digest FROM billing.psps
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND rail = sqlc.arg(rail)::text AND superseded_at IS NULL;

-- name: LockStripePSPWebhook :one
-- Locks the Stripe PSP's row: a queued endpoint pass and a pass settling take
-- it in turn, so a change either reaches the pass or queues the next one.
SELECT key FROM billing.psps
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND rail = 'stripe' AND id = sqlc.arg(id)::uuid
  AND superseded_at IS NULL
FOR UPDATE;

-- name: InsertPSPDeletion :exec
INSERT INTO billing.psp_deletions (merchant_id, psp_id, key, revision)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(key)::text, sqlc.arg(revision)::bigint);

-- name: GetPSPDeletion :one
SELECT * FROM billing.psp_deletions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: ListPSPDeletions :many
SELECT * FROM billing.psp_deletions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid;

-- name: DeletePSPDeletion :exec
DELETE FROM billing.psp_deletions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid;
