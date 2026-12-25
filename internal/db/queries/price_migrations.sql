-- billing.price_migrations: a rule moving the subscribers of one price, or
-- of every version of a price key but the target that existed at creation,
-- to another price at their renewal. A rule's cohort is every subscription
-- on a source created by the rule's creation; its moves are computed here,
-- never stored. A move's push is the provider intent keyed
-- price_migration_push:<migration>:<subscription>.

-- name: CreatePriceMigration :one
-- created_at is the engine clock's, as its cohort's subscriptions' and
-- prices' are: the cohort compares them.
INSERT INTO billing.price_migrations (
    merchant_id, from_price_id, from_product_id, from_price_key, to_price_id, unit_mrr,
    effective_at, notice_ends_at, acknowledged_short_notice, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.narg(from_price_id)::uuid, sqlc.narg(from_product_id)::uuid,
    sqlc.narg(from_price_key)::text, sqlc.arg(to_price_id)::uuid, sqlc.arg(unit_mrr)::bigint,
    sqlc.arg(effective_at)::timestamptz, sqlc.narg(notice_ends_at)::timestamptz,
    sqlc.arg(acknowledged_short_notice)::bool, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: CancelPriceMigration :one
UPDATE billing.price_migrations SET canceled_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND canceled_at IS NULL
RETURNING *;

-- name: GetPriceMigration :one
SELECT sqlc.embed(m), source.public_id AS from_price_public_id, target.public_id AS to_price_public_id, product.key AS product_key
FROM billing.price_migrations m
LEFT JOIN billing.prices source ON source.merchant_id = m.merchant_id AND source.id = m.from_price_id
JOIN billing.prices target ON target.merchant_id = m.merchant_id AND target.id = m.to_price_id
LEFT JOIN billing.products product ON product.merchant_id = m.merchant_id AND product.id = m.from_product_id
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.id = sqlc.arg(id)::uuid;

-- name: ListPriceMigrationsByIDs :many
SELECT sqlc.embed(m), source.public_id AS from_price_public_id, target.public_id AS to_price_public_id, product.key AS product_key
FROM billing.price_migrations m
LEFT JOIN billing.prices source ON source.merchant_id = m.merchant_id AND source.id = m.from_price_id
JOIN billing.prices target ON target.merchant_id = m.merchant_id AND target.id = m.to_price_id
LEFT JOIN billing.products product ON product.merchant_id = m.merchant_id AND product.id = m.from_product_id
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY m.created_at DESC, m.id DESC;

-- name: ListPriceMigrationsPage :many
SELECT sqlc.embed(m), source.public_id AS from_price_public_id, target.public_id AS to_price_public_id, product.key AS product_key
FROM billing.price_migrations m
LEFT JOIN billing.prices source ON source.merchant_id = m.merchant_id AND source.id = m.from_price_id
JOIN billing.prices target ON target.merchant_id = m.merchant_id AND target.id = m.to_price_id
LEFT JOIN billing.products product ON product.merchant_id = m.merchant_id AND product.id = m.from_product_id
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(from_product_id)::uuid IS NULL OR (m.from_product_id = sqlc.narg(from_product_id)::uuid AND m.from_price_key = sqlc.narg(from_price_key)::text))
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (m.created_at, m.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY m.created_at DESC, m.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: LockLivePriceMigration :one
-- A live migration, share-locked while its notices or a push admission are
-- recorded, so they commit before a cancel or find the rule canceled.
SELECT id FROM billing.price_migrations
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND canceled_at IS NULL
FOR SHARE;

-- name: LockMigrationProduct :one
-- A creation holds its sources' product: creations of one product's rules
-- take turns.
SELECT id FROM billing.products
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR NO KEY UPDATE;

-- name: ListLiveProductMigrations :many
-- The live rules whose sources are the product's prices. Call under the
-- product's row lock: a creation reads them to refuse an overlap.
SELECT m.* FROM billing.price_migrations m
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.canceled_at IS NULL
  AND (m.from_product_id = sqlc.arg(product_id)::uuid
       OR m.from_price_id IN (SELECT p.id FROM billing.prices p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.product_id = sqlc.arg(product_id)::uuid))
ORDER BY m.created_at, m.id;

-- name: ListPriceMigrationSources :many
-- A rule's sources: its price, or its key's versions but the target that
-- existed when it was created.
SELECT p.* FROM billing.price_migrations m
JOIN billing.prices p ON p.merchant_id = m.merchant_id
  AND (p.id = m.from_price_id
       OR (p.product_id = m.from_product_id AND p.key = m.from_price_key AND p.id <> m.to_price_id AND p.created_at <= m.created_at))
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.id = sqlc.arg(id)::uuid
ORDER BY p.id;

-- name: ListSubscriptionMigrations :many
-- The live rule moving each named subscription, with its move's push
-- status ('' when none was queued). A price is the source of at most one
-- live rule.
SELECT s.id AS subscription_id, sqlc.embed(m), COALESCE(i.status, '')::text AS push_status,
       n.recorded_at AS notice_recorded_at,
       EXISTS (
           SELECT 1 FROM billing.subscription_items si
           WHERE si.merchant_id = s.merchant_id
             AND si.subscription_id = s.id
             AND NOT si.is_primary
             AND si.removed_at IS NULL
             AND NOT si.pending_remove
       )::boolean AS has_live_addons
FROM billing.subscriptions s
JOIN billing.prices p ON p.merchant_id = s.merchant_id AND p.id = s.price_id
JOIN billing.price_migrations m ON m.merchant_id = s.merchant_id AND m.canceled_at IS NULL AND m.created_at >= s.created_at
  AND (m.from_price_id = p.id
       OR (m.from_product_id = p.product_id AND m.from_price_key = p.key AND m.to_price_id <> p.id AND m.created_at >= p.created_at))
LEFT JOIN billing.actions i ON i.merchant_id = s.merchant_id
  AND i.idempotency_key = 'price_migration_push:' || m.id::text || ':' || s.id::text
LEFT JOIN billing.price_migration_notices n ON n.merchant_id = s.merchant_id AND n.price_migration_id = m.id AND n.subscription_id = s.id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND s.status IN ('active', 'past_due')
  AND (s.collection_policy = 'engine' OR s.provider_read_at IS NOT NULL OR s.current_period_ends_at IS NOT NULL)
  AND NOT EXISTS (SELECT 1 FROM billing.psp_reads pr WHERE pr.merchant_id = s.merchant_id AND pr.subscription_id = s.id AND 'unverified' = ANY(pr.reasons))
  AND NOT s.cancel_at_period_end AND s.deleted_at IS NULL;

-- name: CountMigrationCohort :many
-- A rule's cohort still on its sources, grouped by what decides each one's
-- move: the source, what bills it, its push and whether a change of its own
-- is pending.
SELECT s.price_id, s.rail, s.collection_policy, s.psp_id, (s.rail_subscription_id IS NOT NULL)::boolean AS has_rail_reference,
       COALESCE(i.status, '')::text AS push_status,
       EXISTS (
           SELECT 1 FROM billing.subscription_items si
           WHERE si.merchant_id = s.merchant_id
             AND si.subscription_id = s.id
             AND NOT si.is_primary
             AND si.removed_at IS NULL
             AND NOT si.pending_remove
       )::boolean AS has_live_addons,
       count(*) AS subscriptions
FROM billing.price_migrations m
JOIN billing.prices p ON p.merchant_id = m.merchant_id
  AND (p.id = m.from_price_id
       OR (p.product_id = m.from_product_id AND p.key = m.from_price_key AND p.id <> m.to_price_id AND p.created_at <= m.created_at))
JOIN billing.subscriptions s ON s.merchant_id = p.merchant_id AND s.price_id = p.id AND s.created_at <= m.created_at
  AND s.status IN ('active', 'past_due')
  AND (s.collection_policy = 'engine' OR s.provider_read_at IS NOT NULL OR s.current_period_ends_at IS NOT NULL)
  AND NOT EXISTS (SELECT 1 FROM billing.psp_reads pr WHERE pr.merchant_id = s.merchant_id AND pr.subscription_id = s.id AND 'unverified' = ANY(pr.reasons))
  AND NOT s.cancel_at_period_end AND s.deleted_at IS NULL
LEFT JOIN billing.actions i ON i.merchant_id = s.merchant_id
  AND i.idempotency_key = 'price_migration_push:' || m.id::text || ':' || s.id::text
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.id = sqlc.arg(id)::uuid
GROUP BY 1, 2, 3, 4, 5, 6, 7;

-- name: CountAppliedMigrationMoves :one
SELECT count(DISTINCT subscription_id) FROM billing.subscription_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND price_migration_id = sqlc.arg(price_migration_id)::uuid AND kind = 'price';

-- name: RecordBlockedMigrationMove :exec
-- A move that fell due and cannot be made, once per migration and subscription.
INSERT INTO billing.subscription_changes (merchant_id, subscription_id, kind, occurred_at, decision, from_price_id, price_migration_id, origin, actor, executor)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, 'price_migration_blocked', sqlc.arg(occurred_at)::timestamptz,
        sqlc.arg(reason)::text, sqlc.arg(from_price_id)::uuid, sqlc.arg(price_migration_id)::uuid,
        sqlc.narg(origin)::text, sqlc.narg(actor)::text, sqlc.narg(executor)::text)
ON CONFLICT (merchant_id, price_migration_id, subscription_id) WHERE kind = 'price_migration_blocked' DO NOTHING;

-- name: RecordRailBlockedMigrationMoves :execrows
-- A new rule's cohort on CCBill and Solana, whom only the customer's own
-- redirect or signature moves: each move recorded blocked with the rule.
INSERT INTO billing.subscription_changes (merchant_id, subscription_id, kind, occurred_at, decision, from_price_id, price_migration_id, origin, actor, executor)
SELECT m.merchant_id, s.id, 'price_migration_blocked', sqlc.arg(occurred_at)::timestamptz, 'rail_requires_user_action', s.price_id, m.id,
       sqlc.narg(origin)::text, sqlc.narg(actor)::text, sqlc.narg(executor)::text
FROM billing.price_migrations m
JOIN billing.prices p ON p.merchant_id = m.merchant_id
  AND (p.id = m.from_price_id
       OR (p.product_id = m.from_product_id AND p.key = m.from_price_key AND p.id <> m.to_price_id AND p.created_at <= m.created_at))
JOIN billing.subscriptions s ON s.merchant_id = p.merchant_id AND s.price_id = p.id AND s.created_at <= m.created_at
  AND s.status IN ('active', 'past_due')
  AND (s.collection_policy = 'engine' OR s.provider_read_at IS NOT NULL OR s.current_period_ends_at IS NOT NULL)
  AND NOT EXISTS (SELECT 1 FROM billing.psp_reads pr WHERE pr.merchant_id = s.merchant_id AND pr.subscription_id = s.id AND 'unverified' = ANY(pr.reasons))
  AND NOT s.cancel_at_period_end AND s.deleted_at IS NULL AND s.rail IN ('ccbill', 'solana')
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.id = sqlc.arg(id)::uuid
ON CONFLICT (merchant_id, price_migration_id, subscription_id) WHERE kind = 'price_migration_blocked' DO NOTHING;

-- name: ListLivePriceMigrations :many
-- A page of every merchant's live rules: the push scan.
SELECT merchant_id, id, created_at FROM billing.price_migrations
WHERE canceled_at IS NULL
  AND (sqlc.narg(after_merchant_id)::uuid IS NULL
       OR (merchant_id, created_at, id) > (sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY merchant_id, created_at, id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListMigrationPushesDue :many
-- A rule's provider-run subscribers in their last period before the move
-- (their period ends at or after it), with no change of their own pending
-- and no push yet, by id.
SELECT sqlc.embed(s), m.to_price_id, (n.recorded_at IS NOT NULL)::boolean AS notified
FROM billing.price_migrations m
JOIN billing.prices p ON p.merchant_id = m.merchant_id
  AND (p.id = m.from_price_id
       OR (p.product_id = m.from_product_id AND p.key = m.from_price_key AND p.id <> m.to_price_id AND p.created_at <= m.created_at))
JOIN billing.subscriptions s ON s.merchant_id = p.merchant_id AND s.price_id = p.id AND s.collection_policy <> 'engine'
LEFT JOIN billing.price_migration_notices n ON n.merchant_id = s.merchant_id AND n.price_migration_id = m.id AND n.subscription_id = s.id
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.id = sqlc.arg(id)::uuid AND m.canceled_at IS NULL
  AND s.created_at <= m.created_at AND s.status IN ('active', 'past_due')
  AND (s.collection_policy = 'engine' OR s.provider_read_at IS NOT NULL OR s.current_period_ends_at IS NOT NULL)
  AND NOT EXISTS (SELECT 1 FROM billing.psp_reads pr WHERE pr.merchant_id = s.merchant_id AND pr.subscription_id = s.id AND 'unverified' = ANY(pr.reasons))
  AND NOT s.cancel_at_period_end AND s.deleted_at IS NULL
  AND s.rail NOT IN ('ccbill', 'solana') AND s.id > sqlc.arg(after_id)::uuid
  AND (sqlc.narg(subscription_id)::uuid IS NULL OR s.id = sqlc.narg(subscription_id)::uuid)
  AND s.current_period_ends_at >= greatest(m.effective_at, m.notice_ends_at, n.recorded_at)
  AND s.pending_price_id IS NULL
  AND NOT EXISTS (SELECT 1 FROM billing.actions i
                  WHERE i.merchant_id = s.merchant_id AND i.idempotency_key = 'price_migration_push:' || m.id::text || ':' || s.id::text)
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListMigrationNoticeCohort :many
-- A page of a rule's cohort still to tell, or one subscriber who became
-- eligible after the initial scan.
SELECT s.id, s.customer_id, p.product_id AS from_product_id, p.public_id AS from_price_id, p.amount AS old_amount
FROM billing.price_migrations m
JOIN billing.prices p ON p.merchant_id = m.merchant_id
  AND (p.id = m.from_price_id
       OR (p.product_id = m.from_product_id AND p.key = m.from_price_key AND p.id <> m.to_price_id AND p.created_at <= m.created_at))
JOIN billing.subscriptions s ON s.merchant_id = p.merchant_id AND s.price_id = p.id AND s.created_at <= m.created_at
  AND s.status IN ('active', 'past_due')
  AND (s.collection_policy = 'engine' OR s.provider_read_at IS NOT NULL OR s.current_period_ends_at IS NOT NULL)
  AND NOT EXISTS (SELECT 1 FROM billing.psp_reads pr WHERE pr.merchant_id = s.merchant_id AND pr.subscription_id = s.id AND 'unverified' = ANY(pr.reasons))
  AND NOT s.cancel_at_period_end AND s.deleted_at IS NULL
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.id = sqlc.arg(id)::uuid AND m.canceled_at IS NULL
  AND s.rail NOT IN ('ccbill', 'solana') AND s.id > sqlc.arg(after_id)::uuid
  AND (sqlc.narg(subscription_id)::uuid IS NULL OR s.id = sqlc.narg(subscription_id)::uuid)
  AND NOT EXISTS (SELECT 1 FROM billing.price_migration_notices n
                  WHERE n.merchant_id = s.merchant_id AND n.price_migration_id = m.id AND n.subscription_id = s.id)
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: RecordPriceMigrationNotice :execrows
INSERT INTO billing.price_migration_notices (merchant_id, price_migration_id, subscription_id, recorded_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(price_migration_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(recorded_at)::timestamptz)
ON CONFLICT DO NOTHING;

-- name: ListPriceCohortCredits :many
-- The credit promises the prices' subscribers a migration moves carry,
-- distinct: each one's latest invoice line of its product, which its
-- renewals take (GetSubscriptionLastLine).
WITH cohort AS (
    SELECT s.merchant_id, s.id, s.product_id
    FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.price_id = ANY(sqlc.arg(price_ids)::uuid[])
      AND s.status IN ('active', 'past_due') AND NOT s.cancel_at_period_end AND s.deleted_at IS NULL
      AND s.collection_policy = 'engine' AND s.rail NOT IN ('ccbill', 'solana')
), latest AS (
    SELECT DISTINCT ON (s.id) line.credit_grant
    FROM cohort s
    JOIN billing.invoice_lines line
      ON line.merchant_id = s.merchant_id AND line.subscription_id = s.id AND line.product_id = s.product_id AND line.source IS NULL
    JOIN billing.invoices o
      ON o.merchant_id = line.merchant_id AND o.id = line.invoice_id
    ORDER BY s.id, o.created_at DESC, line.position DESC
)
SELECT DISTINCT l.credit_grant
FROM latest l;

-- name: ListPushedStripeMigrationMoves :many
-- A rule's Stripe subscribers still on a source whose push was sent, and
-- whether the schedule it planted carries the move's key.
SELECT s.id, (COALESCE(i.result_evidence, '{}'::jsonb) ? 'schedule_tagged')::boolean AS tagged
FROM billing.price_migrations m
JOIN billing.prices p ON p.merchant_id = m.merchant_id
  AND (p.id = m.from_price_id
       OR (p.product_id = m.from_product_id AND p.key = m.from_price_key AND p.id <> m.to_price_id AND p.created_at <= m.created_at))
JOIN billing.subscriptions s ON s.merchant_id = p.merchant_id AND s.price_id = p.id AND s.created_at <= m.created_at
  AND s.rail = 'stripe' AND s.collection_policy = 'provider' AND s.deleted_at IS NULL
JOIN billing.actions i ON i.merchant_id = s.merchant_id
  AND i.idempotency_key = 'price_migration_push:' || m.id::text || ':' || s.id::text
  AND (i.status = 'succeeded' OR COALESCE(i.result_evidence, '{}'::jsonb) ? 'push_sent_at')
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.id = sqlc.arg(id)::uuid
ORDER BY s.id;

-- name: GetPushedMigrationForPrice :one
-- The migration whose push carried the subscription to price_id: its
-- provider switched it.
SELECT (i.payload->>'price_migration_id')::uuid AS price_migration_id
FROM billing.actions i
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.subscription_id = sqlc.arg(subscription_id)::uuid
  AND i.intent_type = 'price_migration_push' AND i.status = 'succeeded' AND i.price_id = sqlc.arg(price_id)::uuid
ORDER BY i.created_at DESC
LIMIT 1;
