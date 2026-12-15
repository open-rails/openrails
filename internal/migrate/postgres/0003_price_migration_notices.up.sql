CREATE TABLE billing.price_migration_notices (
    merchant_id uuid NOT NULL,
    price_migration_id uuid NOT NULL,
    subscription_id uuid NOT NULL,
    recorded_at timestamptz NOT NULL,
    PRIMARY KEY (merchant_id, price_migration_id, subscription_id),
    FOREIGN KEY (merchant_id, price_migration_id) REFERENCES billing.price_migrations (merchant_id, id) ON DELETE CASCADE,
    FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE
);

COMMENT ON TABLE billing.price_migration_notices IS 'Evidence that a migration notice was recorded for a subscription. Retention: permanent, never pruned.';
