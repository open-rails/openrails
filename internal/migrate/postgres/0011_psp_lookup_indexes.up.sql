-- ListPSPFreshness checks per-PSP subscription existence and live
-- provider-billed subscription existence via LATERAL ... ORDER BY s.id LIMIT 1.
-- Partial covering indexes turn each lookup into an index-only scan instead of
-- scanning every subscription when a PSP has no matching rows.

CREATE INDEX IF NOT EXISTS subscriptions_merchant_psp_active_idx
    ON billing.subscriptions (merchant_id, psp_id, id)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS subscriptions_merchant_psp_live_idx
    ON billing.subscriptions (merchant_id, psp_id, id)
    WHERE deleted_at IS NULL AND collection_policy <> 'engine' AND status IN ('active', 'past_due');
