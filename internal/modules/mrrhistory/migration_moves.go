package mrrhistory

// A live price migration's pending moves, as subscriptions.MigrationMoves
// decides them short of a provider refusal still to come: subscription s on
// price sp moves to rule g's target tp. A move is computed from its rule,
// never stored.

// migrationMovePending is what makes s's move by g pending: g is live and
// sp one of its sources, s was in its cohort and is still billing, nothing
// blocks the move, and no change of s's own is pending.
const migrationMovePending = `g.canceled_at IS NULL AND g.created_at >= s.created_at
    AND (g.from_price_id = sp.id OR (g.from_product_id = sp.product_id AND g.from_price_key = sp.key AND g.to_price_id <> sp.id AND g.created_at >= sp.created_at))
    AND s.status IN ('active', 'past_due', 'awaiting_method') AND s.deleted_at IS NULL AND s.rail NOT IN ('ccbill', 'solana')
    AND tp.currency = sp.currency AND NOT tp.archived
    AND NOT (s.collection_policy = 'engine' AND (sp.billing_interval_months IS NOT NULL OR tp.billing_interval_months IS NOT NULL))
    AND NOT EXISTS (SELECT 1 FROM billing.scheduled_changes c WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
    AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = s.merchant_id
      AND i.idempotency_key = 'price_migration_push:' || g.id::text || ':' || s.id::text AND i.status IN ('failed_terminal', 'superseded', 'expired'))`

// migrationMoveColumns are a move's price_id, quantity (the seats its
// renewal bills), unit_mrr, effective_at (its instant) and created_at.
const migrationMoveColumns = `g.to_price_id AS price_id,
    CASE WHEN tp.quantity IS NULL THEN 1 ELSE greatest(COALESCE(s.quantity, (tp.quantity->>'min')::integer), 1) END AS quantity,
    g.unit_mrr, greatest(g.effective_at, g.notice_ends_at) AS effective_at, g.created_at`

// MigrationMoveOfS is the pending move of the subscription aliased s in the
// enclosing query, for a LATERAL join.
const MigrationMoveOfS = `(SELECT ` + migrationMoveColumns + `
  FROM billing.prices sp
  JOIN billing.price_migrations g ON g.merchant_id = sp.merchant_id
  JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
  WHERE sp.merchant_id = s.merchant_id AND sp.id = s.price_id AND ` + migrationMovePending + `)`

// MigrationMovesSQL is the merchant's pending moves, from its live rules:
// subscription_id and migrationMoveColumns.
func MigrationMovesSQL(m string) string {
	return `(SELECT s.id AS subscription_id, ` + migrationMoveColumns + `
  FROM billing.price_migrations g
  JOIN billing.prices sp ON sp.merchant_id = g.merchant_id
  JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
  JOIN billing.subscriptions s ON s.merchant_id = sp.merchant_id AND s.price_id = sp.id
  WHERE g.merchant_id = ` + m + ` AND ` + migrationMovePending + `)`
}
