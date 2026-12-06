-- Multi-item subscriptions: recurring items per subscription (primary plan
-- plus add-ons and per-seat quantities), item-scoped MRR level facts, and
-- subscription item links on invoice lines and subscription changes.

-- Fail, and run again at the next start, rather than queue traffic behind a lock.
SET LOCAL lock_timeout = '5s';

-- Take ACCESS EXCLUSIVE locks upfront before backfilling/altering so weaker
-- locks cannot upgrade and deadlock with concurrent readers/writers.
LOCK TABLE billing.subscriptions,
           billing.invoice_lines,
           billing.subscription_changes,
           billing.mrr_log
    IN ACCESS EXCLUSIVE MODE;

-- ---------------------------------------------------------------------------
-- Subscription items
-- ---------------------------------------------------------------------------

-- Matches the live engine-owned subscription predicate enforced on
-- subscriptions_customer_id_product_id_key and subscriptions_customer_id_tier_group_key.
CREATE FUNCTION billing.subscription_is_live_engine(
    p_policy text,
    p_status text,
    p_deleted_at timestamptz,
    p_deletion_scheduled_at timestamptz
) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT p_policy = 'engine'
       AND p_deleted_at IS NULL
       AND (p_status IN ('active', 'pending', 'past_due', 'awaiting_method', 'unverified')
            OR p_deletion_scheduled_at IS NOT NULL);
$$;
COMMENT ON FUNCTION billing.subscription_is_live_engine(p_policy text, p_status text, p_deleted_at timestamptz, p_deletion_scheduled_at timestamptz) IS 'Reports whether a subscription holds live engine-owned customer product and tier-group slots.';

CREATE TABLE billing.subscription_items (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    "position" integer NOT NULL DEFAULT 0 CHECK ("position" BETWEEN 0 AND 99),
    is_primary boolean NOT NULL DEFAULT false,
    product_id uuid NOT NULL,
    price_id uuid,
    tier_group text,
    quantity integer CHECK (quantity IS NULL OR quantity BETWEEN 1 AND 10000),
    access_duration_hours_snapshot integer CHECK (access_duration_hours_snapshot IS NULL OR access_duration_hours_snapshot > 0),
    provider_access_default_snapshot boolean NOT NULL DEFAULT false,
    rail_item_id text CHECK (rail_item_id <> ''),
    pending_price_id uuid,
    pending_quantity integer CHECK (pending_quantity BETWEEN 1 AND 10000),
    pending_remove boolean NOT NULL DEFAULT false,
    pending_effective_at timestamptz,
    pending_at timestamptz,
    subscription_live_engine boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    removed_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_items_subscription_id_id_key UNIQUE (merchant_id, subscription_id, id),
    CONSTRAINT subscription_items_subscription_id_fkey FOREIGN KEY (merchant_id, customer_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_items_product_id_fkey FOREIGN KEY (merchant_id, product_id) REFERENCES billing.products (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_items_price_id_product_id_fkey FOREIGN KEY (merchant_id, price_id, product_id) REFERENCES billing.prices (merchant_id, id, product_id) ON DELETE RESTRICT,
    CONSTRAINT subscription_items_pending_price_id_fkey FOREIGN KEY (merchant_id, pending_price_id) REFERENCES billing.prices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_items_primary_price_check CHECK (is_primary OR price_id IS NOT NULL),
    CONSTRAINT subscription_items_primary_not_removed_check CHECK (NOT is_primary OR removed_at IS NULL),
    CONSTRAINT subscription_items_provider_access_choice_check CHECK (NOT provider_access_default_snapshot OR access_duration_hours_snapshot IS NULL),
    CONSTRAINT subscription_items_pending_check CHECK (
        (NOT pending_remove AND pending_price_id IS NULL AND pending_quantity IS NULL AND pending_effective_at IS NULL AND pending_at IS NULL)
        OR (
            removed_at IS NULL
            AND pending_effective_at IS NOT NULL
            AND pending_at IS NOT NULL
            AND (
                (pending_remove AND NOT is_primary AND pending_price_id IS NULL AND pending_quantity IS NULL)
                OR (NOT pending_remove AND (pending_price_id IS NOT NULL OR pending_quantity IS NOT NULL))
            )
        )
    )
);

COMMENT ON TABLE billing.subscription_items IS 'Recurring line items billed together on one subscription: one primary item mirrored with billing.subscriptions plus optional add-on items on supported rails.';
COMMENT ON COLUMN billing.subscription_items.is_primary IS 'True for the subscription''s primary plan item (position 0), mirrored with billing.subscriptions.product_id, price_id, quantity, and pending_* fields.';
COMMENT ON COLUMN billing.subscription_items.rail_item_id IS 'Provider subscription item identifier (Stripe si_...) on provider-owned Stripe subscriptions; NULL on engine-owned and other rails.';
COMMENT ON COLUMN billing.subscription_items.subscription_live_engine IS 'Mirrored from the parent subscription via billing.subscription_is_live_engine so customer-scoped product and tier-group uniqueness covers add-ons as well as primary items.';
COMMENT ON COLUMN billing.subscription_items.removed_at IS 'When a non-primary item left the subscription; NULL while live. Retained for invoice line and MRR history references.';

CREATE UNIQUE INDEX subscription_items_primary_live_key
    ON billing.subscription_items (merchant_id, subscription_id)
    WHERE is_primary AND removed_at IS NULL;
CREATE UNIQUE INDEX subscription_items_live_product_key
    ON billing.subscription_items (merchant_id, subscription_id, product_id)
    WHERE removed_at IS NULL;
CREATE UNIQUE INDEX subscription_items_live_tier_group_key
    ON billing.subscription_items (merchant_id, subscription_id, tier_group)
    WHERE tier_group IS NOT NULL AND removed_at IS NULL;
CREATE UNIQUE INDEX subscription_items_rail_item_key
    ON billing.subscription_items (merchant_id, subscription_id, rail_item_id)
    WHERE rail_item_id IS NOT NULL AND removed_at IS NULL;
CREATE UNIQUE INDEX subscription_items_customer_live_product_key
    ON billing.subscription_items (merchant_id, customer_id, product_id)
    WHERE subscription_live_engine AND removed_at IS NULL;
CREATE UNIQUE INDEX subscription_items_customer_live_tier_group_key
    ON billing.subscription_items (merchant_id, customer_id, tier_group)
    WHERE subscription_live_engine AND tier_group IS NOT NULL AND removed_at IS NULL;
CREATE INDEX subscription_items_subscription_pos_idx
    ON billing.subscription_items (merchant_id, subscription_id, "position", id)
    WHERE removed_at IS NULL;
CREATE INDEX subscription_items_price_id_idx
    ON billing.subscription_items (merchant_id, price_id)
    WHERE removed_at IS NULL AND price_id IS NOT NULL;
CREATE INDEX subscription_items_pending_idx
    ON billing.subscription_items (merchant_id, pending_effective_at)
    WHERE pending_effective_at IS NOT NULL AND removed_at IS NULL;

CREATE FUNCTION billing.guard_subscription_item() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    sub record;
    supports_multi boolean;
BEGIN
    SELECT s.collection_policy, s.rail, s.status, s.deleted_at, s.deletion_scheduled_at
    INTO sub
    FROM billing.subscriptions s
    WHERE s.merchant_id = NEW.merchant_id
      AND s.customer_id = NEW.customer_id
      AND s.id = NEW.subscription_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'subscription item % references missing subscription %', NEW.id, NEW.subscription_id USING ERRCODE = '23503';
    END IF;
    supports_multi := (sub.collection_policy = 'engine' AND sub.rail IN ('stripe', 'nmi'))
        OR (sub.collection_policy = 'provider' AND sub.rail = 'stripe');
    IF NOT NEW.is_primary AND NOT supports_multi THEN
        RAISE EXCEPTION 'additional subscription items are only supported on engine Stripe/NMI or provider Stripe subscriptions' USING ERRCODE = '23514';
    END IF;
    IF NEW.quantity IS NOT NULL AND NOT supports_multi THEN
        RAISE EXCEPTION 'subscription item quantity is only supported on engine Stripe/NMI or provider Stripe subscriptions' USING ERRCODE = '23514';
    END IF;
    IF NEW.rail_item_id IS NOT NULL AND NOT (sub.collection_policy = 'provider' AND sub.rail = 'stripe') THEN
        RAISE EXCEPTION 'subscription item rail_item_id is only supported on provider Stripe subscriptions' USING ERRCODE = '23514';
    END IF;
    NEW.subscription_live_engine := billing.subscription_is_live_engine(
        sub.collection_policy, sub.status, sub.deleted_at, sub.deletion_scheduled_at
    );
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.guard_subscription_item() IS 'Enforces rail/policy eligibility for multi-item subscriptions, item quantities, and provider item IDs, and keeps subscription_live_engine aligned with the parent subscription.';
REVOKE ALL ON FUNCTION billing.guard_subscription_item() FROM PUBLIC;

CREATE TRIGGER guard_subscription_item BEFORE INSERT OR UPDATE ON billing.subscription_items
    FOR EACH ROW EXECUTE FUNCTION billing.guard_subscription_item();

CREATE FUNCTION billing.sync_subscription_items_live_engine() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    was_live boolean;
    now_live boolean;
BEGIN
    was_live := billing.subscription_is_live_engine(OLD.collection_policy, OLD.status, OLD.deleted_at, OLD.deletion_scheduled_at);
    now_live := billing.subscription_is_live_engine(NEW.collection_policy, NEW.status, NEW.deleted_at, NEW.deletion_scheduled_at);
    IF now_live IS DISTINCT FROM was_live THEN
        UPDATE billing.subscription_items
        SET subscription_live_engine = now_live
        WHERE merchant_id = NEW.merchant_id
          AND subscription_id = NEW.id
          AND removed_at IS NULL
          AND subscription_live_engine IS DISTINCT FROM now_live;
    END IF;
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.sync_subscription_items_live_engine() IS 'Propagates live-engine slot status changes from billing.subscriptions to live billing.subscription_items rows.';
REVOKE ALL ON FUNCTION billing.sync_subscription_items_live_engine() FROM PUBLIC;

CREATE TRIGGER sync_subscription_items_live_engine
    AFTER UPDATE OF status, deleted_at, deletion_scheduled_at, collection_policy ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.sync_subscription_items_live_engine();

-- Backfill one primary item (position 0) for every existing subscription.
INSERT INTO billing.subscription_items (
    merchant_id, subscription_id, customer_id, "position", is_primary,
    product_id, price_id, tier_group, quantity,
    access_duration_hours_snapshot, provider_access_default_snapshot,
    pending_price_id, pending_quantity, pending_remove, pending_effective_at, pending_at,
    subscription_live_engine, created_at, updated_at
)
SELECT s.merchant_id, s.id, s.customer_id, 0, true,
       s.product_id, s.price_id, s.tier_group, s.quantity,
       s.access_duration_hours_snapshot, s.provider_access_default_snapshot,
       s.pending_price_id, s.pending_quantity, false, s.pending_effective_at, s.pending_at,
       billing.subscription_is_live_engine(s.collection_policy, s.status, s.deleted_at, s.deletion_scheduled_at),
       s.created_at, s.updated_at
FROM billing.subscriptions s;

-- ---------------------------------------------------------------------------
-- Link invoice lines to subscription items
-- ---------------------------------------------------------------------------

ALTER TABLE billing.invoice_lines
    ADD COLUMN subscription_item_id uuid,
    ADD CONSTRAINT invoice_lines_subscription_item_id_fkey
        FOREIGN KEY (merchant_id, subscription_id, subscription_item_id)
        REFERENCES billing.subscription_items (merchant_id, subscription_id, id) ON DELETE RESTRICT,
    ADD CONSTRAINT invoice_lines_subscription_item_check
        CHECK (subscription_item_id IS NULL OR subscription_id IS NOT NULL);

COMMENT ON COLUMN billing.invoice_lines.subscription_item_id IS 'The subscription item this invoice line billed or produced; NULL on non-subscription lines.';

CREATE INDEX invoice_lines_subscription_item_id_idx
    ON billing.invoice_lines (merchant_id, subscription_item_id)
    WHERE subscription_item_id IS NOT NULL;

UPDATE billing.invoice_lines l
SET subscription_item_id = i.id
FROM billing.subscription_items i
WHERE l.subscription_id IS NOT NULL
  AND l.subscription_item_id IS NULL
  AND i.merchant_id = l.merchant_id
  AND i.subscription_id = l.subscription_id
  AND i.is_primary
  AND i.removed_at IS NULL;

-- ---------------------------------------------------------------------------
-- Link subscription changes to subscription items
-- ---------------------------------------------------------------------------

ALTER TABLE billing.subscription_changes
    ADD COLUMN subscription_item_id uuid,
    ADD CONSTRAINT subscription_changes_subscription_item_id_fkey
        FOREIGN KEY (merchant_id, subscription_id, subscription_item_id)
        REFERENCES billing.subscription_items (merchant_id, subscription_id, id) ON DELETE RESTRICT;

COMMENT ON COLUMN billing.subscription_changes.subscription_item_id IS 'The subscription item affected by an item or pending change; NULL on subscription-wide changes.';

ALTER TABLE billing.subscription_changes DROP CONSTRAINT subscription_changes_kind_check;
ALTER TABLE billing.subscription_changes ADD CONSTRAINT subscription_changes_kind_check
    CHECK (kind IN ('status', 'card_selection', 'default_card', 'access', 'price', 'renewal_missed', 'terms', 'price_migration_blocked', 'pending_change', 'item_added', 'item_updated', 'item_removed'));

ALTER TABLE billing.subscription_changes DROP CONSTRAINT subscription_changes_price_check;
ALTER TABLE billing.subscription_changes ADD CONSTRAINT subscription_changes_price_check CHECK (
    (CASE
        WHEN kind IN ('price', 'item_added') THEN to_price_id IS NOT NULL
        WHEN kind = 'item_updated' THEN true
        WHEN kind = 'pending_change' THEN
            (subscription_item_id IS NULL AND (to_due_at IS NOT NULL) = (to_price_id IS NOT NULL))
            OR (subscription_item_id IS NOT NULL AND (to_price_id IS NULL OR to_due_at IS NOT NULL))
        ELSE to_price_id IS NULL
    END)
    AND (price_migration_id IS NULL OR kind IN ('price', 'price_migration_blocked'))
);

ALTER TABLE billing.subscription_changes DROP CONSTRAINT subscription_changes_terms_check;
ALTER TABLE billing.subscription_changes ADD CONSTRAINT subscription_changes_terms_check CHECK (
    (CASE
        WHEN kind = 'terms' THEN to_due_at IS NOT NULL
        WHEN kind = 'pending_change' THEN
            (subscription_item_id IS NULL AND (to_price_id IS NOT NULL) = (to_due_at IS NOT NULL))
            OR (subscription_item_id IS NOT NULL AND (to_price_id IS NULL OR to_due_at IS NOT NULL))
        ELSE to_due_at IS NULL
    END)
    AND (kind <> 'terms' OR (
        num_nulls(from_source, from_price_id, from_amount, from_currency, from_cadence_hours, from_cadence_months, from_anchor_at, from_due_at) = 0
        AND octet_length(from_source) BETWEEN 1 AND 512
        AND from_amount > 0
        AND from_currency ~ '^[A-Z0-9]{3,12}$'
        AND from_cadence_hours >= 0 AND from_cadence_hours % 24 = 0
        AND from_cadence_months BETWEEN 0 AND 1200
        AND (from_cadence_hours > 0) <> (from_cadence_months > 0)
        AND from_anchor_at <= from_due_at
        AND (from_cadence_months > 0 OR from_anchor_at = from_due_at)
    ))
);

ALTER TABLE billing.subscription_changes ADD CONSTRAINT subscription_changes_item_kind_check
    CHECK (kind NOT IN ('item_added', 'item_updated', 'item_removed') OR subscription_item_id IS NOT NULL);

-- ---------------------------------------------------------------------------
-- Item-scoped MRR level facts
-- ---------------------------------------------------------------------------

ALTER TABLE billing.mrr_log
    ADD COLUMN subscription_item_id uuid,
    ADD CONSTRAINT mrr_log_subscription_item_id_fkey
        FOREIGN KEY (merchant_id, subscription_id, subscription_item_id)
        REFERENCES billing.subscription_items (merchant_id, subscription_id, id) ON DELETE RESTRICT;

COMMENT ON COLUMN billing.mrr_log.subscription_item_id IS 'The subscription item whose MRR level changed (NOT NULL when kind = level; NULL for subscription-scoped cancel and risk facts).';

ALTER TABLE billing.mrr_log DISABLE TRIGGER immutable_mrr_log;
UPDATE billing.mrr_log l
SET subscription_item_id = i.id
FROM billing.subscription_items i
WHERE l.kind = 'level'
  AND l.subscription_item_id IS NULL
  AND i.merchant_id = l.merchant_id
  AND i.subscription_id = l.subscription_id
  AND i.is_primary
  AND i.removed_at IS NULL;
ALTER TABLE billing.mrr_log ENABLE TRIGGER immutable_mrr_log;

ALTER TABLE billing.mrr_log DROP CONSTRAINT mrr_log_cause_check;
ALTER TABLE billing.mrr_log ADD CONSTRAINT mrr_log_cause_check
    CHECK (cause IN ('subscribed', 'resumed', 'renewed', 'price_change', 'seat_change', 'prune', 'item_added', 'item_removed'));

ALTER TABLE billing.mrr_log ADD CONSTRAINT mrr_log_item_kind_check
    CHECK ((kind = 'level') = (subscription_item_id IS NOT NULL));

DROP INDEX billing.mrr_log_subscription_id_idx;
CREATE INDEX mrr_log_subscription_id_idx ON billing.mrr_log (merchant_id, subscription_id, occurred_at, id)
    INCLUDE (subscription_item_id, customer_id, kind, change_id, currency, product_id, price_id, mrr_before, mrr, cause, imported, returned, action, cancel_type, decided_at, ends_at, risk_reason);
