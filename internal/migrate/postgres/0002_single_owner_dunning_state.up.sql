-- Single owner for dunning state: billing.invoices (dunning_*,
-- next_collection_attempt_at) is the sole mutable owner; drop the mirrored
-- billing.subscriptions.dunning_state column and derive it via
-- billing.derive_dunning_state(...).

-- Pre-drop backfill guard: ensure any past_due subscription marked
-- awaiting_method whose open renewal invoice still has dunning_wait IS NULL
-- carries dunning_wait = 'payment_method' before dropping the column.
UPDATE billing.invoices i
SET dunning_wait = 'payment_method',
    next_collection_attempt_at = NULL,
    dunning_ends_at = COALESCE(
        i.dunning_ends_at,
        COALESCE(i.due_at, i.period_starts_at, s.current_period_ends_at, now()) + interval '15 days'
    ),
    updated_at = GREATEST(i.updated_at, now())
FROM billing.subscriptions s
WHERE i.merchant_id = s.merchant_id
  AND i.subscription_id = s.id
  AND i.origin = 'subscription'
  AND i.subscription_bill_kind = 'renewal'
  AND i.collection_owner = s.collection_policy
  AND i.collection_owner IN ('engine', 'nmi_schedule')
  AND i.period_starts_at = s.current_period_ends_at
  AND i.status = 'open'
  AND i.dunning_declines IS NOT NULL
  AND i.dunning_wait IS NULL
  AND s.deleted_at IS NULL
  AND s.status = 'past_due'
  AND s.dunning_state = 'awaiting_method';

-- Replace the engine due-renewal partial index without the dunning_state predicate.
DROP INDEX billing.subscriptions_current_period_ends_at_engine_due_global_idx;
CREATE INDEX subscriptions_current_period_ends_at_engine_due_global_idx
    ON billing.subscriptions (current_period_ends_at, merchant_id)
    WHERE collection_policy = 'engine'
      AND status IN ('active', 'past_due')
      AND deleted_at IS NULL;

-- Drop the mirrored dunning_state column and its check constraint.
-- billing.subscription_changes.{from_dunning_state, to_dunning_state} remain
-- intact as immutable audit history.
ALTER TABLE billing.subscriptions
    DROP CONSTRAINT subscriptions_dunning_state_check,
    DROP COLUMN dunning_state;

-- Pure derivation of a subscription's dunning_state from its status,
-- collection_policy, and open renewal invoice dunning fields.
CREATE FUNCTION billing.derive_dunning_state(
    sub_status text,
    sub_collection_policy text,
    has_open_case boolean,
    inv_dunning_wait text,
    inv_dunning_resumed_at timestamptz,
    inv_dunning_declines integer,
    inv_dunning_transient_declines integer
) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN sub_status <> 'past_due' THEN NULL
        WHEN inv_dunning_wait = 'payment_method' THEN 'awaiting_method'
        WHEN inv_dunning_wait = 'advice' THEN 'issuer_deferred'
        WHEN inv_dunning_wait IS NULL
             AND inv_dunning_resumed_at IS NOT NULL
             AND COALESCE(inv_dunning_declines, 0) + COALESCE(inv_dunning_transient_declines, 0) = 0
            THEN 'resumed_backlog'
        WHEN NOT COALESCE(has_open_case, false) AND sub_collection_policy = 'engine' THEN 'awaiting_method'
        ELSE 'retrying'
    END;
$$;
COMMENT ON FUNCTION billing.derive_dunning_state(
    sub_status text,
    sub_collection_policy text,
    has_open_case boolean,
    inv_dunning_wait text,
    inv_dunning_resumed_at timestamptz,
    inv_dunning_declines integer,
    inv_dunning_transient_declines integer
) IS 'Derives a subscription''s recovery phase while status = past_due from its collection policy and open renewal invoice dunning fields; NULL otherwise.';
