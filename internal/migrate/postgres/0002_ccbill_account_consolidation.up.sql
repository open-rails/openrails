-- Consolidate CCBill PSPs from one-PSP-per-subaccount (<client_accnum>-<client_subacc>)
-- to one CCBill PSP per client_accnum, preserving per-subscription subaccount identity
-- in billing.subscriptions.rail_state["client_subacc"] and per-binding subaccount overrides
-- in billing.price_psp_bindings.configuration["client_subacc"].

-- 1. Refuse cross-merchant collisions on (live, client_accnum) before mutating anything.
DO $$
DECLARE
    collision record;
BEGIN
    SELECT live, split_part(account_id, '-', 1) AS accnum, count(DISTINCT merchant_id) AS merchants
    INTO collision
    FROM billing.psps
    WHERE rail = 'ccbill'
    GROUP BY live, split_part(account_id, '-', 1)
    HAVING count(DISTINCT merchant_id) > 1
    LIMIT 1;

    IF FOUND THEN
        RAISE EXCEPTION 'CCBill account % (live=%) is declared by % distinct merchants; resolve cross-merchant collision before consolidating',
            collision.accnum, collision.live, collision.merchants;
    END IF;
END
$$;

-- 2. Backfill billing.subscriptions.rail_state["client_subacc"] from legacy account-subaccount PSP rows.
UPDATE billing.subscriptions s
SET rail_state = COALESCE(s.rail_state, '{}'::jsonb) || jsonb_build_object('client_subacc', split_part(p.account_id, '-', 2))
FROM billing.psps p
WHERE p.merchant_id = s.merchant_id
  AND p.id = s.psp_id
  AND p.rail = 'ccbill'
  AND p.account_id LIKE '%-%'
  AND split_part(p.account_id, '-', 2) <> ''
  AND COALESCE(s.rail_state ->> 'client_subacc', '') = '';

-- 3. Consolidate merchants that already have multiple CCBill PSP rows sharing (merchant_id, live, client_accnum).
DO $$
BEGIN
    CREATE TEMP TABLE _ccbill_psp_merge ON COMMIT DROP AS
    WITH ranked AS (
        SELECT
            id,
            merchant_id,
            live,
            split_part(account_id, '-', 1) AS accnum,
            split_part(account_id, '-', 2) AS subacc,
            ROW_NUMBER() OVER (
                PARTITION BY merchant_id, live, split_part(account_id, '-', 1)
                ORDER BY (superseded_at IS NOT NULL), split_part(account_id, '-', 2), created_at, id
            ) AS rn,
            COUNT(*) OVER (
                PARTITION BY merchant_id, live, split_part(account_id, '-', 1)
            ) AS cnt
        FROM billing.psps
        WHERE rail = 'ccbill'
    ),
    winners AS (
        SELECT merchant_id, live, accnum, id AS winner_id, subacc AS winner_subacc
        FROM ranked
        WHERE cnt > 1 AND rn = 1
    )
    SELECT
        r.merchant_id,
        r.id AS loser_id,
        w.winner_id,
        r.subacc AS loser_subacc,
        w.winner_subacc
    FROM ranked r
    JOIN winners w
      ON w.merchant_id = r.merchant_id
     AND w.live = r.live
     AND w.accnum = r.accnum
    WHERE r.cnt > 1 AND r.rn > 1;

    IF EXISTS (SELECT 1 FROM _ccbill_psp_merge) THEN
        -- Preserve original subaccount on all price bindings belonging to consolidated CCBill accounts.
        UPDATE billing.price_psp_bindings b
        SET configuration = b.configuration || jsonb_build_object('client_subacc', split_part(p.account_id, '-', 2))
        FROM billing.psps p
        WHERE p.merchant_id = b.merchant_id
          AND p.id = b.psp_id
          AND p.rail = 'ccbill'
          AND p.account_id LIKE '%-%'
          AND split_part(p.account_id, '-', 2) <> ''
          AND COALESCE(b.configuration ->> 'client_subacc', '') = ''
          AND (
              EXISTS (SELECT 1 FROM _ccbill_psp_merge m WHERE m.merchant_id = p.merchant_id AND m.winner_id = p.id)
              OR EXISTS (SELECT 1 FROM _ccbill_psp_merge m WHERE m.merchant_id = p.merchant_id AND m.loser_id = p.id)
          );

        ALTER TABLE billing.prices DISABLE TRIGGER immutable_price_terms;
        ALTER TABLE billing.maintenance_runs DISABLE TRIGGER immutable_maintenance_run_facts;
        ALTER TABLE billing.webhook_events DISABLE TRIGGER immutable_webhook_event_content;
        ALTER TABLE billing.mandates DISABLE TRIGGER guard_mandate_update;

        -- Reparent provider-owned prices and keep provider_snapshot.psp_id in agreement with provider_psp_id.
        UPDATE billing.prices pr
        SET provider_psp_id = m.winner_id,
            provider_snapshot = CASE
                WHEN pr.provider_snapshot IS NOT NULL THEN jsonb_set(pr.provider_snapshot, '{psp_id}', to_jsonb(m.winner_id::text))
                ELSE NULL
            END
        FROM _ccbill_psp_merge m
        WHERE pr.merchant_id = m.merchant_id
          AND pr.provider_psp_id = m.loser_id;

        -- Deduplicate and reparent price_psp_bindings.
        DELETE FROM billing.price_psp_bindings b
        USING _ccbill_psp_merge m
        WHERE b.merchant_id = m.merchant_id
          AND b.psp_id = m.loser_id
          AND EXISTS (
              SELECT 1 FROM billing.price_psp_bindings w
              WHERE w.merchant_id = m.merchant_id
                AND w.psp_id = m.winner_id
                AND (
                    w.price_id = b.price_id
                    OR (
                        b.recurring_billing_option_id IS NOT NULL
                        AND w.recurring_billing_option_id = b.recurring_billing_option_id
                    )
                )
          );
        WITH loser_by_price AS (
            SELECT b.merchant_id, b.price_id, b.psp_id,
                   ROW_NUMBER() OVER (
                       PARTITION BY b.merchant_id, m.winner_id, b.price_id
                       ORDER BY m.loser_subacc, b.psp_id
                   ) AS rn
            FROM billing.price_psp_bindings b
            JOIN _ccbill_psp_merge m ON m.merchant_id = b.merchant_id AND m.loser_id = b.psp_id
        )
        DELETE FROM billing.price_psp_bindings b
        USING loser_by_price r
        WHERE b.merchant_id = r.merchant_id
          AND b.price_id = r.price_id
          AND b.psp_id = r.psp_id
          AND r.rn > 1;
        WITH loser_by_rbo AS (
            SELECT b.merchant_id, b.price_id, b.psp_id,
                   ROW_NUMBER() OVER (
                       PARTITION BY b.merchant_id, m.winner_id, b.recurring_billing_option_id
                       ORDER BY m.loser_subacc, b.psp_id, b.price_id
                   ) AS rn
            FROM billing.price_psp_bindings b
            JOIN _ccbill_psp_merge m ON m.merchant_id = b.merchant_id AND m.loser_id = b.psp_id
            WHERE b.recurring_billing_option_id IS NOT NULL
        )
        DELETE FROM billing.price_psp_bindings b
        USING loser_by_rbo r
        WHERE b.merchant_id = r.merchant_id
          AND b.price_id = r.price_id
          AND b.psp_id = r.psp_id
          AND r.rn > 1;
        UPDATE billing.price_psp_bindings b
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE b.merchant_id = m.merchant_id
          AND b.psp_id = m.loser_id;

        -- Deduplicate and reparent psp_customers.
        DELETE FROM billing.psp_customers pc
        USING _ccbill_psp_merge m
        WHERE pc.merchant_id = m.merchant_id
          AND pc.psp_id = m.loser_id
          AND (
              EXISTS (
                  SELECT 1 FROM billing.psp_customers w
                  WHERE w.merchant_id = m.merchant_id
                    AND w.psp_id = m.winner_id
                    AND (w.customer_id = pc.customer_id OR w.remote_customer_ref = pc.remote_customer_ref)
              )
          );
        WITH loser_ranked AS (
            SELECT pc.merchant_id, pc.id,
                   ROW_NUMBER() OVER (PARTITION BY pc.merchant_id, m.winner_id, pc.customer_id ORDER BY pc.created_at, pc.id) AS rn_cust,
                   ROW_NUMBER() OVER (PARTITION BY pc.merchant_id, m.winner_id, pc.remote_customer_ref ORDER BY pc.created_at, pc.id) AS rn_ref
            FROM billing.psp_customers pc
            JOIN _ccbill_psp_merge m ON m.merchant_id = pc.merchant_id AND m.loser_id = pc.psp_id
        )
        DELETE FROM billing.psp_customers pc
        USING loser_ranked r
        WHERE pc.merchant_id = r.merchant_id AND pc.id = r.id
          AND (r.rn_cust > 1 OR r.rn_ref > 1);
        UPDATE billing.psp_customers pc
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE pc.merchant_id = m.merchant_id
          AND pc.psp_id = m.loser_id;

        -- Reparent subscriptions and queued PSP reads.
        UPDATE billing.subscriptions s
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE s.merchant_id = m.merchant_id
          AND s.psp_id = m.loser_id;

        UPDATE billing.psp_reads r
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE r.merchant_id = m.merchant_id
          AND r.psp_id = m.loser_id;

        -- Reparent billing ledger and operational rows.
        UPDATE billing.checkout_sessions cs
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE cs.merchant_id = m.merchant_id
          AND cs.psp_id = m.loser_id;

        UPDATE billing.invoices inv
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE inv.merchant_id = m.merchant_id
          AND inv.psp_id = m.loser_id;

        UPDATE billing.payments pay
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE pay.merchant_id = m.merchant_id
          AND pay.psp_id = m.loser_id;

        UPDATE billing.actions a
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE a.merchant_id = m.merchant_id
          AND a.psp_id = m.loser_id;

        UPDATE billing.payment_collections pc
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE pc.merchant_id = m.merchant_id
          AND pc.psp_id = m.loser_id;

        UPDATE billing.mandates md
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE md.merchant_id = m.merchant_id
          AND md.psp_id = m.loser_id;

        UPDATE billing.payment_attempts pa
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE pa.merchant_id = m.merchant_id
          AND pa.psp_id = m.loser_id;

        UPDATE billing.disputes d
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE d.merchant_id = m.merchant_id
          AND d.psp_id = m.loser_id;

        -- Ensure at most one in-flight import survives per winner before reparenting imports.
        WITH inflight AS (
            SELECT i.merchant_id, i.id,
                   ROW_NUMBER() OVER (
                       PARTITION BY i.merchant_id, COALESCE(m.winner_id, i.psp_id)
                       ORDER BY (m.loser_id IS NOT NULL), i.created_at DESC, i.id DESC
                   ) AS rn
            FROM billing.imports i
            LEFT JOIN _ccbill_psp_merge m ON m.merchant_id = i.merchant_id AND m.loser_id = i.psp_id
            WHERE i.status IN ('pulling', 'applying')
              AND (
                  m.loser_id IS NOT NULL
                  OR EXISTS (SELECT 1 FROM _ccbill_psp_merge mw WHERE mw.merchant_id = i.merchant_id AND mw.winner_id = i.psp_id)
              )
        )
        UPDATE billing.imports i
        SET status = 'failed',
            error = 'superseded by CCBill account consolidation',
            updated_at = now()
        FROM inflight f
        WHERE i.merchant_id = f.merchant_id
          AND i.id = f.id
          AND f.rn > 1;

        UPDATE billing.imports i
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE i.merchant_id = m.merchant_id
          AND i.psp_id = m.loser_id;

        UPDATE billing.import_records ir
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE ir.merchant_id = m.merchant_id
          AND ir.psp_id = m.loser_id;

        UPDATE billing.maintenance_runs mr
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE mr.merchant_id = m.merchant_id
          AND mr.psp_id = m.loser_id;

        -- Deduplicate and reparent webhook_events.
        DELETE FROM billing.webhook_events w
        USING _ccbill_psp_merge m
        WHERE w.merchant_id = m.merchant_id
          AND w.psp_id = m.loser_id
          AND EXISTS (
              SELECT 1 FROM billing.webhook_events e
              WHERE e.merchant_id = m.merchant_id
                AND e.psp_id = m.winner_id
                AND e.card_vault_id IS NOT DISTINCT FROM w.card_vault_id
                AND e.op = w.op
                AND e.event_id = w.event_id
          );
        WITH loser_we AS (
            SELECT w.ctid,
                   ROW_NUMBER() OVER (
                       PARTITION BY w.merchant_id, m.winner_id, w.card_vault_id, w.op, w.event_id
                       ORDER BY w.completed_at, w.ctid
                   ) AS rn
            FROM billing.webhook_events w
            JOIN _ccbill_psp_merge m ON m.merchant_id = w.merchant_id AND m.loser_id = w.psp_id
        )
        DELETE FROM billing.webhook_events w
        USING loser_we r
        WHERE w.ctid = r.ctid AND r.rn > 1;
        UPDATE billing.webhook_events w
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE w.merchant_id = m.merchant_id
          AND w.psp_id = m.loser_id;

        -- Deduplicate and reparent provider_schedules (keep latest observation per rail_subscription_key).
        WITH ranked_ps AS (
            SELECT ps.merchant_id, ps.psp_id, ps.rail_subscription_key,
                   ROW_NUMBER() OVER (
                       PARTITION BY ps.merchant_id, COALESCE(m.winner_id, ps.psp_id), ps.rail_subscription_key
                       ORDER BY ps.observed_at DESC, ps.updated_at DESC, (m.loser_id IS NOT NULL), ps.psp_id
                   ) AS rn
            FROM billing.provider_schedules ps
            LEFT JOIN _ccbill_psp_merge m ON m.merchant_id = ps.merchant_id AND m.loser_id = ps.psp_id
            WHERE m.loser_id IS NOT NULL
               OR EXISTS (
                   SELECT 1 FROM _ccbill_psp_merge mw
                   WHERE mw.merchant_id = ps.merchant_id AND mw.winner_id = ps.psp_id
               )
        )
        DELETE FROM billing.provider_schedules ps
        USING ranked_ps r
        WHERE ps.merchant_id = r.merchant_id
          AND ps.psp_id = r.psp_id
          AND ps.rail_subscription_key = r.rail_subscription_key
          AND r.rn > 1;
        UPDATE billing.provider_schedules ps
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE ps.merchant_id = m.merchant_id
          AND ps.psp_id = m.loser_id;

        -- Merge psp_refresh_watermarks keeping the conservative earliest watermark per event_domain.
        INSERT INTO billing.psp_refresh_watermarks (merchant_id, psp_id, event_domain, watermark_at, rows_read, created_at, updated_at)
        SELECT
            w.merchant_id,
            m.winner_id,
            w.event_domain,
            MIN(w.watermark_at),
            CASE WHEN w.event_domain = 'transactions' THEN MAX(w.rows_read) ELSE NULL END,
            MIN(w.created_at),
            now()
        FROM billing.psp_refresh_watermarks w
        JOIN _ccbill_psp_merge m ON m.merchant_id = w.merchant_id AND m.loser_id = w.psp_id
        GROUP BY w.merchant_id, m.winner_id, w.event_domain
        ON CONFLICT (merchant_id, psp_id, event_domain) DO UPDATE SET
            watermark_at = LEAST(billing.psp_refresh_watermarks.watermark_at, EXCLUDED.watermark_at),
            updated_at = now();
        DELETE FROM billing.psp_refresh_watermarks w
        USING _ccbill_psp_merge m
        WHERE w.merchant_id = m.merchant_id
          AND w.psp_id = m.loser_id;

        -- Merge psp_sync_state: fold webhook/pull recency into winner if present, else adopt newest loser row.
        UPDATE billing.psp_sync_state ws
        SET last_webhook_at = GREATEST(ws.last_webhook_at, agg.max_webhook_at),
            last_pull_at = GREATEST(ws.last_pull_at, agg.max_pull_at),
            updated_at = now()
        FROM (
            SELECT ls.merchant_id, m.winner_id,
                   MAX(ls.last_webhook_at) AS max_webhook_at,
                   MAX(ls.last_pull_at) AS max_pull_at
            FROM billing.psp_sync_state ls
            JOIN _ccbill_psp_merge m ON m.merchant_id = ls.merchant_id AND m.loser_id = ls.psp_id
            GROUP BY ls.merchant_id, m.winner_id
        ) agg
        WHERE ws.merchant_id = agg.merchant_id
          AND ws.psp_id = agg.winner_id;

        WITH adopt AS (
            SELECT ls.ctid, m.winner_id,
                   ROW_NUMBER() OVER (PARTITION BY ls.merchant_id, m.winner_id ORDER BY ls.updated_at DESC, ls.created_at DESC) AS rn
            FROM billing.psp_sync_state ls
            JOIN _ccbill_psp_merge m ON m.merchant_id = ls.merchant_id AND m.loser_id = ls.psp_id
            WHERE NOT EXISTS (
                SELECT 1 FROM billing.psp_sync_state ws
                WHERE ws.merchant_id = m.merchant_id AND ws.psp_id = m.winner_id
            )
        )
        UPDATE billing.psp_sync_state ls
        SET psp_id = a.winner_id,
            updated_at = now()
        FROM adopt a
        WHERE ls.ctid = a.ctid AND a.rn = 1;

        DELETE FROM billing.psp_sync_state ls
        USING _ccbill_psp_merge m
        WHERE ls.merchant_id = m.merchant_id
          AND ls.psp_id = m.loser_id;

        -- Merge incidents and their items without violating incidents_identity_key.
        -- First move non-colliding items from loser incidents onto matching winner incidents.
        UPDATE billing.incident_items ii
        SET incident_id = win.id
        FROM billing.incidents los
        JOIN _ccbill_psp_merge m ON m.merchant_id = los.merchant_id AND m.loser_id = los.psp_id
        JOIN billing.incidents win
          ON win.merchant_id = m.merchant_id
         AND win.psp_id = m.winner_id
         AND win.type = los.type
         AND win.subject = los.subject
        WHERE ii.incident_id = los.id
          AND NOT EXISTS (
              SELECT 1 FROM billing.incident_items existing
              WHERE existing.incident_id = win.id AND existing.key = ii.key
          );

        DELETE FROM billing.incidents los
        USING _ccbill_psp_merge m
        WHERE los.merchant_id = m.merchant_id
          AND los.psp_id = m.loser_id
          AND EXISTS (
              SELECT 1 FROM billing.incidents win
              WHERE win.merchant_id = m.merchant_id
                AND win.psp_id = m.winner_id
                AND win.type = los.type
                AND win.subject = los.subject
          );

        -- Deduplicate incidents colliding across multiple losers for the same winner.
        WITH loser_inc AS (
            SELECT i.id, i.merchant_id, m.winner_id, i.type, i.subject,
                   FIRST_VALUE(i.id) OVER (
                       PARTITION BY i.merchant_id, m.winner_id, i.type, i.subject
                       ORDER BY (i.state <> 'open'), i.opened_at, i.id
                   ) AS keep_id,
                   ROW_NUMBER() OVER (
                       PARTITION BY i.merchant_id, m.winner_id, i.type, i.subject
                       ORDER BY (i.state <> 'open'), i.opened_at, i.id
                   ) AS rn
            FROM billing.incidents i
            JOIN _ccbill_psp_merge m ON m.merchant_id = i.merchant_id AND m.loser_id = i.psp_id
        )
        UPDATE billing.incident_items ii
        SET incident_id = r.keep_id
        FROM loser_inc r
        WHERE ii.incident_id = r.id
          AND r.rn > 1
          AND NOT EXISTS (
              SELECT 1 FROM billing.incident_items existing
              WHERE existing.incident_id = r.keep_id AND existing.key = ii.key
          );

        WITH loser_inc AS (
            SELECT i.id,
                   ROW_NUMBER() OVER (
                       PARTITION BY i.merchant_id, m.winner_id, i.type, i.subject
                       ORDER BY (i.state <> 'open'), i.opened_at, i.id
                   ) AS rn
            FROM billing.incidents i
            JOIN _ccbill_psp_merge m ON m.merchant_id = i.merchant_id AND m.loser_id = i.psp_id
        )
        DELETE FROM billing.incidents i
        USING loser_inc r
        WHERE i.id = r.id AND r.rn > 1;

        UPDATE billing.incidents i
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE i.merchant_id = m.merchant_id
          AND i.psp_id = m.loser_id;

        -- Reparent MRR movement lines and aggregate MRR rollups/checkpoints.
        UPDATE billing.mrr_movement_lines ml
        SET psp_id = m.winner_id
        FROM _ccbill_psp_merge m
        WHERE ml.merchant_id = m.merchant_id
          AND ml.psp_id = m.loser_id;

        INSERT INTO billing.mrr_rollup_hourly (
            merchant_id, currency, product_id, psp_id, bucket_at,
            mrr_delta, logo_delta, customer_logo_delta,
            new_mrr, expansion_mrr, contraction_mrr, churn_mrr, reactivation_mrr, correction_mrr,
            new_logos, reactivation_logos, churn_logos, correction_logos
        )
        SELECT
            r.merchant_id, r.currency, r.product_id, m.winner_id, r.bucket_at,
            SUM(r.mrr_delta), SUM(r.logo_delta), SUM(r.customer_logo_delta),
            SUM(r.new_mrr), SUM(r.expansion_mrr), SUM(r.contraction_mrr), SUM(r.churn_mrr), SUM(r.reactivation_mrr), SUM(r.correction_mrr),
            SUM(r.new_logos), SUM(r.reactivation_logos), SUM(r.churn_logos), SUM(r.correction_logos)
        FROM billing.mrr_rollup_hourly r
        JOIN _ccbill_psp_merge m ON m.merchant_id = r.merchant_id AND m.loser_id = r.psp_id
        GROUP BY r.merchant_id, r.currency, r.product_id, m.winner_id, r.bucket_at
        ON CONFLICT (merchant_id, currency, product_id, psp_id, bucket_at) DO UPDATE SET
            mrr_delta = billing.mrr_rollup_hourly.mrr_delta + EXCLUDED.mrr_delta,
            logo_delta = billing.mrr_rollup_hourly.logo_delta + EXCLUDED.logo_delta,
            customer_logo_delta = billing.mrr_rollup_hourly.customer_logo_delta + EXCLUDED.customer_logo_delta,
            new_mrr = billing.mrr_rollup_hourly.new_mrr + EXCLUDED.new_mrr,
            expansion_mrr = billing.mrr_rollup_hourly.expansion_mrr + EXCLUDED.expansion_mrr,
            contraction_mrr = billing.mrr_rollup_hourly.contraction_mrr + EXCLUDED.contraction_mrr,
            churn_mrr = billing.mrr_rollup_hourly.churn_mrr + EXCLUDED.churn_mrr,
            reactivation_mrr = billing.mrr_rollup_hourly.reactivation_mrr + EXCLUDED.reactivation_mrr,
            correction_mrr = billing.mrr_rollup_hourly.correction_mrr + EXCLUDED.correction_mrr,
            new_logos = billing.mrr_rollup_hourly.new_logos + EXCLUDED.new_logos,
            reactivation_logos = billing.mrr_rollup_hourly.reactivation_logos + EXCLUDED.reactivation_logos,
            churn_logos = billing.mrr_rollup_hourly.churn_logos + EXCLUDED.churn_logos,
            correction_logos = billing.mrr_rollup_hourly.correction_logos + EXCLUDED.correction_logos;
        DELETE FROM billing.mrr_rollup_hourly r
        USING _ccbill_psp_merge m
        WHERE r.merchant_id = m.merchant_id
          AND r.psp_id = m.loser_id;

        INSERT INTO billing.mrr_checkpoint_daily (
            merchant_id, currency, product_id, psp_id, day_utc,
            mrr, logos, customer_logos
        )
        SELECT
            c.merchant_id, c.currency, c.product_id, m.winner_id, c.day_utc,
            SUM(c.mrr), SUM(c.logos), SUM(c.customer_logos)
        FROM billing.mrr_checkpoint_daily c
        JOIN _ccbill_psp_merge m ON m.merchant_id = c.merchant_id AND m.loser_id = c.psp_id
        GROUP BY c.merchant_id, c.currency, c.product_id, m.winner_id, c.day_utc
        ON CONFLICT (merchant_id, currency, product_id, psp_id, day_utc) DO UPDATE SET
            mrr = billing.mrr_checkpoint_daily.mrr + EXCLUDED.mrr,
            logos = billing.mrr_checkpoint_daily.logos + EXCLUDED.logos,
            customer_logos = billing.mrr_checkpoint_daily.customer_logos + EXCLUDED.customer_logos;
        DELETE FROM billing.mrr_checkpoint_daily c
        USING _ccbill_psp_merge m
        WHERE c.merchant_id = m.merchant_id
          AND c.psp_id = m.loser_id;

        DELETE FROM billing.card_vaults cv
        USING _ccbill_psp_merge m
        WHERE cv.merchant_id = m.merchant_id
          AND cv.psp_id = m.loser_id;

        DELETE FROM billing.psps p
        USING _ccbill_psp_merge m
        WHERE p.merchant_id = m.merchant_id
          AND p.id = m.loser_id;

        ALTER TABLE billing.mandates ENABLE TRIGGER guard_mandate_update;
        ALTER TABLE billing.webhook_events ENABLE TRIGGER immutable_webhook_event_content;
        ALTER TABLE billing.maintenance_runs ENABLE TRIGGER immutable_maintenance_run_facts;
        ALTER TABLE billing.prices ENABLE TRIGGER immutable_price_terms;
    END IF;
END
$$;

-- 4. Strip -<subacc> in place so every CCBill PSP row is keyed by client_accnum alone.
UPDATE billing.psps
SET account_id = split_part(account_id, '-', 1),
    updated_at = now()
WHERE rail = 'ccbill'
  AND account_id LIKE '%-%';

-- 5. Enforce digits-only client_accnum for CCBill PSP rows and update column comments.
ALTER TABLE billing.psps
    ADD CONSTRAINT psps_ccbill_account_id_check CHECK (rail <> 'ccbill' OR account_id ~ '^[0-9]+$');

COMMENT ON COLUMN billing.psps.account_id IS 'Declared account on the rail (Stripe acct_, NMI gateway id, CCBill client account number, Solana signer address).';
COMMENT ON COLUMN billing.subscriptions.rail_state IS 'What its rail needs beyond rail_subscription_id: a CCBill subscription''s subaccount (client_subacc); a Solana subscription''s subscriber wallet (subscriber_wallet) and its plan''s creation time when it subscribed (plan_created_at, which a plan recreated at the same address no longer matches). Its plan, owner, treasury and mint are its price''s Solana binding; its rail_subscription_id is the subscription''s program account.';
