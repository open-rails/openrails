-- Lazily minted and cached Solana on-chain Plan PDAs keyed by billing terms
-- and slot so recurring Solana checkouts support tax-exclusive totals and
-- catalog writes no longer publish on-chain plans eagerly.

CREATE TABLE billing.solana_plans (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT uuidv7(),
    psp_id uuid NOT NULL,
    rail text NOT NULL CHECK (rail = 'solana'),
    mint text NOT NULL CHECK (btrim(mint) <> ''),
    mint_symbol text NOT NULL CHECK (btrim(mint_symbol) <> ''),
    amount_base_units bigint NOT NULL CHECK (amount_base_units > 0),
    period_hours integer NOT NULL CHECK (period_hours > 0 AND period_hours <= 8760),
    treasury text NOT NULL CHECK (btrim(treasury) <> ''),
    slot integer NOT NULL CHECK (slot >= 0),
    plan_pda text NOT NULL CHECK (btrim(plan_pda) <> ''),
    plan_id text NOT NULL CHECK (btrim(plan_id) <> ''),
    plan_owner text NOT NULL CHECK (btrim(plan_owner) <> ''),
    plan_created_at bigint NOT NULL CHECK (plan_created_at >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT solana_plans_psp_id_rail_fkey FOREIGN KEY (merchant_id, psp_id, rail) REFERENCES billing.psps (merchant_id, id, rail) ON DELETE RESTRICT
);

CREATE UNIQUE INDEX solana_plans_terms_slot_key
    ON billing.solana_plans (merchant_id, psp_id, mint, amount_base_units, period_hours, treasury, slot);

CREATE UNIQUE INDEX solana_plans_psp_id_plan_pda_key
    ON billing.solana_plans (merchant_id, psp_id, plan_pda);

COMMENT ON TABLE billing.solana_plans IS 'Lazily minted and cached Solana on-chain subscription Plan PDAs keyed by (merchant, psp, mint, amount_base_units, period_hours, treasury, slot). Retention class: state.';
COMMENT ON COLUMN billing.solana_plans.slot IS 'Zero-based pool index disambiguating multiple Plan PDAs for identical billing terms when one subscriber wallet holds multiple subscriptions.';
COMMENT ON COLUMN billing.solana_plans.plan_pda IS 'Deterministic on-chain Plan PDA derived from (plan_owner, plan_id) on the Solana Subscriptions Delegation Program.';
COMMENT ON COLUMN billing.solana_plans.plan_id IS 'Unsigned 64-bit on-chain plan identifier formatted in base-10.';
COMMENT ON COLUMN billing.solana_plans.plan_owner IS 'Immutable on-chain Plan.Owner authority public key (base58).';
COMMENT ON COLUMN billing.solana_plans.plan_created_at IS 'On-chain Plan.terms.created_at Unix timestamp used as ghost-plan fingerprint.';

-- Backfill any existing per-price Solana plan bindings into billing.solana_plans
-- and attach their plan_pda directly onto live/historical Solana subscriptions.
WITH legacy AS (
    SELECT
        b.merchant_id,
        b.psp_id,
        b.plan_pda,
        COALESCE(NULLIF(btrim(b.plan_id), ''), NULLIF(btrim(b.configuration ->> 'plan_id'), '')) AS plan_id,
        NULLIF(btrim(b.configuration ->> 'mint'), '') AS mint,
        COALESCE(NULLIF(btrim(b.configuration ->> 'mint_symbol'), ''), 'USDC') AS mint_symbol,
        NULLIF(btrim(b.configuration ->> 'amount_base_units'), '')::bigint AS amount_base_units,
        NULLIF(btrim(b.configuration ->> 'period_hours'), '')::integer AS period_hours,
        COALESCE(NULLIF(btrim(b.configuration ->> 'treasury'), ''), p.account_id) AS treasury,
        NULLIF(btrim(b.configuration ->> 'merchant_address'), '') AS plan_owner,
        COALESCE(NULLIF(btrim(b.configuration ->> 'created_at'), '')::bigint, 0) AS plan_created_at,
        b.price_id
    FROM billing.price_psp_bindings b
    JOIN billing.psps p ON p.merchant_id = b.merchant_id AND p.id = b.psp_id
    WHERE b.rail = 'solana'
      AND b.plan_pda IS NOT NULL
),
slotted AS (
    SELECT
        l.*,
        (row_number() OVER (
            PARTITION BY l.merchant_id, l.psp_id, l.mint, l.amount_base_units, l.period_hours, l.treasury
            ORDER BY l.price_id, l.plan_pda
        ) - 1)::integer AS slot
    FROM legacy l
    WHERE l.plan_id IS NOT NULL
      AND l.mint IS NOT NULL
      AND l.amount_base_units IS NOT NULL AND l.amount_base_units > 0
      AND l.period_hours IS NOT NULL AND l.period_hours > 0 AND l.period_hours <= 8760
      AND l.treasury IS NOT NULL AND btrim(l.treasury) <> ''
      AND l.plan_owner IS NOT NULL
)
INSERT INTO billing.solana_plans (
    merchant_id, psp_id, rail, mint, mint_symbol, amount_base_units, period_hours, treasury, slot,
    plan_pda, plan_id, plan_owner, plan_created_at
)
SELECT
    merchant_id, psp_id, 'solana', mint, mint_symbol, amount_base_units, period_hours, treasury, slot,
    plan_pda, plan_id, plan_owner, plan_created_at
FROM slotted
ON CONFLICT (merchant_id, psp_id, plan_pda) DO NOTHING;

UPDATE billing.subscriptions s
SET rail_state = COALESCE(s.rail_state, '{}'::jsonb) || jsonb_build_object('plan_pda', b.plan_pda)
FROM billing.price_psp_bindings b
WHERE b.merchant_id = s.merchant_id
  AND b.price_id = s.price_id
  AND b.psp_id = s.psp_id
  AND b.rail = 'solana'
  AND b.plan_pda IS NOT NULL
  AND s.rail = 'solana'
  AND (s.rail_state IS NULL OR NOT (s.rail_state ? 'plan_pda'));

DELETE FROM billing.price_psp_bindings
WHERE rail = 'solana';
