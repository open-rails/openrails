-- The pull engine's incidents, its local-state reads, and the enforce
-- appliers' idempotent local writes. Statements that read
-- billing.current_merchant_id() need a merchant-pinned connection.

-- name: ListActionablePullIncidents :many
SELECT * FROM billing.incidents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND (type LIKE 'pull.%' OR type LIKE 'drift.%') AND state <> 'resolved'
ORDER BY type, subject;

-- pull.* incidents of the given state-roster types absent from the
-- just-completed run covering their PSP vanished on their own, a dismissed
-- one too, but for one holding an item a person approved whose work has not
-- all succeeded. Batched by row_limit; each with its state before.
-- name: ResolveVanishedPullIncidents :many
UPDATE billing.incidents n
SET state = 'resolved', resolved_at = now(), updated_at = now()
FROM (
    SELECT f.id, f.state FROM billing.incidents f
    WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid
      AND f.psp_id = sqlc.arg(psp_id)::uuid
      AND f.state <> 'resolved'
      AND f.last_seen_run IS DISTINCT FROM sqlc.arg(run_id)
      AND f.type = ANY (sqlc.arg(types)::text[])
      AND COALESCE(f.evidence->'local'->>'class', '') = ''
      AND NOT EXISTS (
          SELECT 1 FROM billing.incident_items i
          WHERE i.incident_id = f.id AND i.cleared_at IS NULL AND i.acted_by IS NOT NULL
            AND (i.intent_ids IS NULL OR EXISTS (
                SELECT 1 FROM billing.actions p
                WHERE p.merchant_id = i.merchant_id AND p.id = ANY(i.intent_ids) AND p.status <> 'succeeded')))
    ORDER BY f.id
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE
) o
WHERE n.id = o.id
RETURNING sqlc.embed(n), o.state AS previous_state;

-- Select stuck-operation items whose operation no longer meets the stuck
-- criteria (executed, superseded, re-scheduled or blocked on a cause, which
-- is that cause's incident). Cutoffs mirror the detection
-- (ListStuckActions) exactly: edit together.
-- name: ListRecoveredStuckIntentItems :many
SELECT s.* FROM billing.incident_items s
JOIN billing.incidents n ON n.id = s.incident_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.type = 'operation.unsettled' AND n.subject = 'stuck'
  AND s.cleared_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.actions pi
      WHERE pi.merchant_id = s.merchant_id
        AND pi.id::text = s.key AND pi.blocked_by IS NULL
        AND ((pi.status = 'pending' AND pi.last_failure_reason IS NULL AND pi.next_attempt_at <= sqlc.arg(action_cutoff)::timestamptz)
          OR ((pi.status = 'failed_retryable' OR pi.status = 'pending' AND pi.last_failure_reason IS NOT NULL) AND pi.created_at <= sqlc.arg(action_cutoff)::timestamptz)
          OR (pi.status IN ('in_flight', 'unknown_needs_verify') AND pi.created_at <= sqlc.arg(verify_cutoff)::timestamptz))
        AND NOT EXISTS (
            SELECT 1 FROM billing.incident_items ii
            JOIN billing.incidents i ON i.id = ii.incident_id
            WHERE ii.merchant_id = s.merchant_id AND ii.type = 'operation.unsettled'
              AND ii.key IN (s.key, 'provider_intent:' || s.key) AND ii.cleared_at IS NULL AND i.subject <> 'stuck'
        )
  );

-- A failed action: its error is appended to the reason; the incident stays
-- open.
-- name: AppendIncidentReason :execrows
UPDATE billing.incidents
SET reason = CASE WHEN reason IS NULL THEN sqlc.arg(note)::text ELSE reason || E'\n' || sqlc.arg(note)::text END,
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid AND state = 'open';

-- name: PSPForeignObjectCheck :one
-- Whether the PSP moves real money, and whether anything of the merchant names a
-- provider object: a subscription or plan by id, a vault or customer
-- reference, or an invoice or operation by uuid. Each probe is a key lookup.
SELECT p.live::boolean AS live,
    (EXISTS(SELECT 1 FROM billing.subscriptions s
            WHERE s.merchant_id=p.merchant_id AND s.psp_id=p.id AND sqlc.narg(subscription_ref)::text IS NOT NULL
              AND s.rail_subscription_key=billing.rail_subscription_key(p.rail, sqlc.narg(subscription_ref)::text) AND s.deleted_at IS NULL)
     OR EXISTS(SELECT 1 FROM billing.payment_methods pm
            WHERE pm.merchant_id=p.merchant_id AND pm.psp_id=p.id AND sqlc.narg(customer_ref)::text IS NOT NULL
              AND pm.rail_customer_ref=sqlc.narg(customer_ref)::text)
     OR EXISTS(SELECT 1 FROM billing.psp_customers pc
            WHERE pc.merchant_id=p.merchant_id AND pc.psp_id=p.id AND sqlc.narg(customer_ref)::text IS NOT NULL
              AND pc.remote_customer_ref=sqlc.narg(customer_ref)::text)
     OR EXISTS(SELECT 1 FROM billing.price_psp_bindings b
            WHERE b.merchant_id=p.merchant_id AND b.psp_id=p.id AND sqlc.narg(plan_id)::text IS NOT NULL
              AND b.plan_id=sqlc.narg(plan_id)::text)
     OR EXISTS(SELECT 1 FROM billing.payments pay
            WHERE pay.merchant_id=p.merchant_id AND pay.psp_id=p.id AND sqlc.narg(transaction_id)::text IS NOT NULL
              AND pay.transaction_id=sqlc.narg(transaction_id)::text AND pay.deleted_at IS NULL)
     OR EXISTS(SELECT 1 FROM billing.invoices o
            WHERE o.merchant_id=p.merchant_id AND sqlc.narg(reference_id)::uuid IS NOT NULL AND o.id=sqlc.narg(reference_id)::uuid)
     OR EXISTS(SELECT 1 FROM billing.actions i
            WHERE i.merchant_id=p.merchant_id AND sqlc.narg(reference_id)::uuid IS NOT NULL AND i.id=sqlc.narg(reference_id)::uuid)
     OR EXISTS(SELECT 1 FROM billing.payment_collections c
            WHERE c.merchant_id=p.merchant_id AND sqlc.narg(reference_id)::uuid IS NOT NULL AND c.id=sqlc.narg(reference_id)::uuid)
     OR EXISTS(SELECT 1 FROM billing.subscriptions s
            WHERE s.merchant_id=p.merchant_id AND sqlc.narg(reference_id)::uuid IS NOT NULL AND s.id=sqlc.narg(reference_id)::uuid)
    )::boolean AS named
FROM billing.psps p
WHERE p.merchant_id=sqlc.arg(merchant_id)::uuid AND p.id=sqlc.arg(psp_id)::uuid;

-- name: ReconcileListSubscriptionsByRails :many
SELECT subscriptions.id, subscriptions.customer_id, subscriptions.price_id, subscriptions.product_id,
       subscriptions.row_version, subscriptions.status,
       COALESCE(billing.derive_dunning_state(
           subscriptions.status, subscriptions.collection_policy, dc.id IS NOT NULL,
           dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
       ), '')::text AS dunning_state,
       subscriptions.cancel_at_period_end, subscriptions.rail, subscriptions.collection_policy, subscriptions.rail_subscription_id,
       charged.id AS payment_method_id,
       subscriptions.current_period_starts_at, subscriptions.current_period_ends_at,
       subscriptions.started_at, subscriptions.ended_at, subscriptions.canceled_at, subscriptions.end_reason,
       paid.period_ends_at AS paid_period_ends_at,
       subscriptions.deletion_scheduled_at, subscriptions.tier_group, subscriptions.provider_read_at,
       dc.next_collection_attempt_at AS next_retry_at,
       subscriptions.access_duration_hours_snapshot, subscriptions.provider_access_default_snapshot,
       subscriptions.pending_price_id AS scheduled_price_id,
       price.currency AS price_currency,
       price.billing_interval_hours AS price_billing_interval_hours,
       price.billing_interval_months AS price_billing_interval_months,
       COALESCE(subscriptions.terms_source, '')::text AS accepted_schedule_source,
       EXISTS (SELECT 1 FROM billing.actions ri
               WHERE ri.merchant_id = subscriptions.merchant_id AND ri.subscription_id = subscriptions.id
                 AND ri.intent_type = 'tier_change' AND ri.rail = 'nmi'
                 AND ri.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))::boolean AS tier_change_pending
FROM billing.subscriptions subscriptions
LEFT JOIN LATERAL (
    SELECT i.id, i.next_collection_attempt_at, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
      FROM billing.invoices i
     WHERE i.merchant_id = subscriptions.merchant_id
       AND i.subscription_id = subscriptions.id
       AND i.origin = 'subscription'
       AND i.subscription_bill_kind = 'renewal'
       AND i.collection_owner = subscriptions.collection_policy
       AND i.period_starts_at = subscriptions.current_period_ends_at
       AND i.status = 'open'
     ORDER BY i.created_at, i.id
     LIMIT 1
) dc ON true
LEFT JOIN LATERAL (
    SELECT i.period_ends_at
      FROM billing.invoices i
     WHERE subscriptions.rail = 'ccbill' AND subscriptions.status = 'ended'
       AND i.merchant_id = subscriptions.merchant_id
       AND i.subscription_id = subscriptions.id
       AND i.origin = 'subscription' AND i.status = 'paid'
       AND i.subscription_bill_kind IS DISTINCT FROM 'adjustment'
       AND i.period_starts_at <= subscriptions.ended_at
     ORDER BY i.period_ends_at DESC NULLS LAST
     LIMIT 1
) paid ON true
LEFT JOIN billing.prices price ON price.merchant_id = subscriptions.merchant_id AND price.id = subscriptions.price_id
LEFT JOIN billing.customers cu ON cu.merchant_id = subscriptions.merchant_id AND cu.id = subscriptions.customer_id AND subscriptions.payment_method_id IS NULL AND subscriptions.price_id IS NOT NULL AND subscriptions.card_subscription
LEFT JOIN billing.payment_methods charged ON charged.merchant_id = subscriptions.merchant_id
  AND charged.id = COALESCE(subscriptions.payment_method_id, cu.default_payment_method_id)
WHERE subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid AND subscriptions.rail = ANY (sqlc.arg(rails)::text[])
  AND subscriptions.deleted_at IS NULL
  AND subscriptions.psp_id = sqlc.arg(psp_id)::uuid
  AND (sqlc.narg(customer_ids)::uuid[] IS NULL OR subscriptions.customer_id = ANY(sqlc.narg(customer_ids)::uuid[]));

-- name: ReconcileListPaymentsByTransactionIDs :many
SELECT id, customer_id, rail, transaction_id, amount, currency, status,
       subscription_id, refunded_payment_id, occurred_at, invoice_id, reversal_kind,
       EXISTS (SELECT 1 FROM billing.invoices i
           WHERE i.merchant_id = payments.merchant_id AND i.id = payments.invoice_id AND i.origin = 'usage')::boolean AS pays_usage
FROM billing.payments
WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND rail::text = ANY (sqlc.arg(rails)::text[])
  AND deleted_at IS NULL
  AND transaction_id = ANY (sqlc.arg(transaction_ids)::text[])
  AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: StampListedRebills :exec
-- The PSP's CCBill callback rebills a read listed under their subscription;
-- the first listing stands. keys are the listed transaction ids without
-- leading zeros, and listings each key with its subscription's key.
UPDATE billing.payment_attempts a SET provider_listed_at = sqlc.arg(listed_at)::timestamptz
FROM billing.subscriptions s
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.psp_id = sqlc.arg(psp_id)::uuid
  AND a.rail = 'ccbill' AND a.observed_via = 'webhook' AND a.renewal_due_at IS NOT NULL AND a.provider_listed_at IS NULL
  AND ltrim(a.transaction_id, '0') = ANY(sqlc.arg(keys)::text[])
  AND s.merchant_id = a.merchant_id AND s.id = a.subscription_id
  AND (ltrim(a.transaction_id, '0') || ':' || s.rail_subscription_key) = ANY(sqlc.arg(listings)::text[]);

-- name: ReconcileListUnconfirmedCallbackRebills :many
-- The PSP's CCBill rebills recorded from its callbacks, received (created_at,
-- the server's clock) in [received_from, received_before), that no read has
-- listed under their subscription: positive rail charges, no reversals.
SELECT p.id, p.customer_id, p.subscription_id, p.transaction_id, p.amount, p.currency, p.occurred_at, p.created_at,
       s.rail_subscription_id
FROM billing.payments p
LEFT JOIN billing.subscriptions s ON s.merchant_id = p.merchant_id AND s.id = p.subscription_id
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.psp_id = sqlc.arg(psp_id)::uuid AND p.rail = 'ccbill'
  AND p.created_at >= sqlc.arg(received_from)::timestamptz AND p.created_at < sqlc.arg(received_before)::timestamptz
  AND p.deleted_at IS NULL AND p.amount > 0 AND p.channel = 'rail'
  AND p.reversal_kind IS NULL
  AND EXISTS (SELECT 1 FROM billing.payment_attempts a
              WHERE a.merchant_id = p.merchant_id AND a.psp_id = p.psp_id AND a.transaction_id = p.transaction_id
                AND a.observed_via = 'webhook' AND a.renewal_due_at IS NOT NULL AND a.provider_listed_at IS NULL)
ORDER BY p.created_at, p.id;

-- name: ReconcileListConfirmedUnconfirmedCharges :many
-- Open pull.charge.unconfirmed incidents of the PSP whose payment a read has
-- since listed under its subscription.
SELECT f.id FROM billing.incidents f
JOIN billing.payments p ON p.merchant_id = f.merchant_id AND p.psp_id = f.psp_id AND p.transaction_id = f.subject AND p.deleted_at IS NULL
JOIN billing.subscriptions s ON s.merchant_id = p.merchant_id AND s.id = p.subscription_id
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.psp_id = sqlc.arg(psp_id)::uuid
  AND f.type = 'pull.charge.unconfirmed' AND f.state = 'open'
  AND EXISTS (SELECT 1 FROM billing.payment_attempts a
              WHERE a.merchant_id = p.merchant_id AND a.psp_id = p.psp_id AND a.transaction_id = p.transaction_id
                AND a.provider_listed_at IS NOT NULL);

-- name: ReconcilePSPHasExecutingOperations :one
-- Whether one of the PSP's provider operations is executing: claimed, its
-- lease live on the database's clock.
SELECT EXISTS(SELECT 1 FROM billing.actions
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
   AND status = 'in_flight' AND lease_expires_at > now())::boolean;

-- name: ReconcileExecutingOperations :many
-- Of ids, the PSP's provider operations executing, their leases live on the
-- database's clock.
SELECT id FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND id = ANY (sqlc.arg(ids)::uuid[])
  AND status = 'in_flight' AND lease_expires_at > now();

-- name: ReconcileListPaymentMethodsByRails :many
-- rail_customer_ref is the rail's handle on the stored instrument (on NMI the
-- customer_vault_id). Erased and fenced-for-erasure rows are excluded so
-- reconcile never flags expected absences.
SELECT id, customer_id, rail, rail_customer_ref, rail_method_ref, card_brand, card_last4,
       card_exp_month, card_exp_year, version
FROM billing.payment_methods
WHERE payment_methods.merchant_id = sqlc.arg(merchant_id)::uuid AND rail = ANY (sqlc.arg(rails)::text[])
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND payment_methods.erased_at IS NULL
  AND payment_methods.erasure_operation_id IS NULL
  AND (sqlc.narg(customer_ids)::uuid[] IS NULL OR payment_methods.customer_id = ANY(sqlc.narg(customer_ids)::uuid[]));

-- Prices bound to this PSP (price_psp_bindings), archived included:
-- grandfathered subscriptions still bill them.
-- name: ReconcileListPricesWithPSPLinks :many
SELECT id, product_id, amount, currency, access_duration_hours, billing_interval_hours, billing_interval_months, provider_access_default, archived
FROM billing.prices
WHERE prices.merchant_id = sqlc.arg(merchant_id)::uuid AND EXISTS (SELECT 1 FROM billing.price_psp_bindings b WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.price_id = billing.prices.id AND b.merchant_id = billing.prices.merchant_id AND b.psp_id = sqlc.arg(psp_id)::uuid);

-- Enforce appliers: idempotent local writes only, never a provider call.
-- Subscription state transitions go through reconcile.Decide and
-- reconcile.ApplyDecision instead.

-- Materialization (--materialize): creates the local subscription for a rail
-- subscription resolved unambiguously to an identity and a price; access
-- follows the product as on signup. Zero rows = already materialized.
-- name: ReconcileMaterializeSubscription :many
INSERT INTO billing.subscriptions (
    merchant_id, price_id, product_id, status, rail, rail_subscription_id,
    current_period_starts_at, current_period_ends_at, started_at,
    access_duration_hours_snapshot, provider_access_default_snapshot, customer_id, psp_id, collection_policy, card_subscription,
    tier_group, provider_read_at, created_at, updated_at
)
SELECT sqlc.arg(merchant_id)::uuid, pr.id, pr.product_id, sqlc.arg(status)::text,
       sqlc.arg(rail), NULLIF(sqlc.arg(rail_subscription_id)::text, ''),
       sqlc.narg(period_starts_at)::timestamptz,
       sqlc.narg(period_ends_at)::timestamptz,
       sqlc.arg(started_at)::timestamptz,
       pr.access_duration_hours, pr.provider_access_default, sqlc.arg(customer_id), sqlc.arg(psp_id)::uuid, COALESCE(NULLIF(sqlc.arg(collection_policy)::text,''),'provider'), sqlc.arg(card_subscription)::boolean,
       (SELECT tp.tier_group FROM billing.products tp WHERE tp.merchant_id = sqlc.arg(merchant_id)::uuid AND tp.id = pr.product_id FOR SHARE),
       CASE WHEN COALESCE(NULLIF(sqlc.arg(collection_policy)::text,''),'provider') <> 'engine' THEN sqlc.arg(now)::timestamptz END,
       sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
FROM billing.prices pr
JOIN billing.products p ON p.id = pr.product_id
WHERE pr.merchant_id = sqlc.arg(merchant_id)::uuid AND p.merchant_id = sqlc.arg(merchant_id)::uuid AND pr.id = sqlc.arg(price_id)
  AND NOT EXISTS (
      SELECT 1 FROM billing.subscriptions s
      WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
        AND s.rail_subscription_key = billing.rail_subscription_key(sqlc.arg(rail)::text, sqlc.arg(rail_subscription_id)::text)
        AND s.deleted_at IS NULL
        AND s.rail = ANY (sqlc.arg(rails)::text[])
        -- A provider subscription id is unique only within a gateway account,
        -- so the dedupe is PSP-scoped.
        AND s.psp_id = sqlc.arg(psp_id)::uuid
  )
ON CONFLICT DO NOTHING
RETURNING *;

-- Adopts the rail's vault metadata for a stored payment method.
-- name: ReconcileAdoptPaymentMethod :execrows
UPDATE billing.payment_methods
SET card_last4 = COALESCE(sqlc.narg(card_last4)::text, card_last4),
    card_exp_month = COALESCE(sqlc.narg(card_exp_month)::smallint, card_exp_month),
    card_exp_year = COALESCE(sqlc.narg(card_exp_year)::smallint, card_exp_year),
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND merchant_id = sqlc.arg(merchant_id)
  AND ((sqlc.narg(card_last4)::text IS NOT NULL AND card_last4 IS DISTINCT FROM sqlc.narg(card_last4)::text)
       OR (sqlc.narg(card_exp_month)::smallint IS NOT NULL AND card_exp_month IS DISTINCT FROM sqlc.narg(card_exp_month)::smallint)
       OR (sqlc.narg(card_exp_year)::smallint IS NOT NULL AND card_exp_year IS DISTINCT FROM sqlc.narg(card_exp_year)::smallint));

-- CROSS-MERCHANT: merchants holding a provider-billed renewal to ask about
-- (ListOverdueRenewals's rows: an active one past its rail's deadline, a
-- provider-run past_due one unread since its provider's grace), ids in order
-- after a cursor. Each branch on its own partial index.
-- name: ListOverdueRenewalMerchants :many
SELECT DISTINCT d.merchant_id
FROM (
    SELECT s.merchant_id, s.psp_id
      FROM billing.subscriptions s
     WHERE s.status = 'active' AND NOT s.cancel_at_period_end
       AND ((s.rail = 'nmi' AND s.current_period_ends_at < sqlc.arg(nmi_overdue_before)::timestamptz)
            OR (s.rail <> 'nmi' AND s.current_period_ends_at < sqlc.arg(overdue_before)::timestamptz))
       AND s.collection_policy <> 'engine'
       AND s.deleted_at IS NULL
       AND NOT EXISTS (SELECT 1 FROM billing.psp_reads r
                       WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id AND 'unverified' = ANY(r.reasons))
    UNION ALL
    SELECT s.merchant_id, s.psp_id
      FROM billing.subscriptions s
     WHERE s.status = 'past_due' AND s.collection_policy = 'provider' AND s.deleted_at IS NULL
       AND s.current_period_ends_at < sqlc.arg(overdue_before)::timestamptz
       AND (s.provider_read_at IS NULL OR s.provider_read_at < sqlc.arg(overdue_before)::timestamptz)
       AND NOT EXISTS (SELECT 1 FROM billing.psp_reads r
                       WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id AND 'unverified' = ANY(r.reasons))
) d
WHERE d.merchant_id > sqlc.arg(after_merchant_id)::uuid
  AND NOT EXISTS (SELECT 1 FROM billing.psp_sync_state f
                  WHERE f.merchant_id = d.merchant_id AND f.psp_id = d.psp_id AND f.stale_since IS NOT NULL)
ORDER BY d.merchant_id
LIMIT sqlc.arg(merchant_limit)::int;

-- An active provider-billed subscription whose paid period ended before its
-- rail's cutoff: nmi_overdue_before for an NMI schedule, overdue_before for
-- the rest. Only a renewal advances the period; a payment recorded since its
-- end is no renewal. A clock reading only: the due pass asks the provider
-- (RenewalOverdue -> unverified). A stale PSP's renewals are not overdue:
-- its record ends before them. Oldest lapse first, a page after the (period
-- end, id) cursor.
-- name: ListOverdueRenewals :many
-- Provider-billed renewals to ask about: an active row past its rail's
-- deadline, and a provider-run past_due row (its provider retries) with no
-- read since the provider grace before overdue_before. OpenRails keeps no
-- schedule for a provider-run row: each read that finds it past_due stamps
-- provider_read_at, so it is asked once a grace after its period's end or its
-- last read, whichever is later.
SELECT s.id, s.psp_id, s.rail, s.status, s.current_period_ends_at
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.deleted_at IS NULL
  AND ((s.status = 'active' AND NOT s.cancel_at_period_end AND s.collection_policy <> 'engine')
       OR (s.status = 'past_due' AND s.collection_policy = 'provider'
           AND (s.provider_read_at IS NULL OR s.provider_read_at < sqlc.arg(overdue_before)::timestamptz)))
  AND NOT EXISTS (SELECT 1 FROM billing.psp_reads r
                  WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id AND 'unverified' = ANY(r.reasons))
  AND NOT EXISTS (SELECT 1 FROM billing.psp_sync_state f
                  WHERE f.merchant_id = s.merchant_id AND f.psp_id = s.psp_id AND f.stale_since IS NOT NULL)
  AND ((s.rail = 'nmi' AND s.current_period_ends_at < sqlc.arg(nmi_overdue_before)::timestamptz)
       OR (s.rail <> 'nmi' AND s.current_period_ends_at < sqlc.arg(overdue_before)::timestamptz))
  AND (s.current_period_ends_at, s.id) > (sqlc.arg(after_due_at)::timestamptz, sqlc.arg(after_id)::uuid)
ORDER BY s.current_period_ends_at, s.id
LIMIT sqlc.arg(row_limit)::int;

-- life.provider_intent.abandoned: provider actions that will not auto-retry:
-- ended failed or expired since since, or past their deadline while live.
-- A provider's decline is no abandoned action: nothing moved, and the invoice
-- or dunning that asked for it owns what follows.
-- name: ListAbandonedActions :many
SELECT id, intent_type, status, rail FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (
        (status IN ('failed_terminal', 'expired') AND updated_at > sqlc.arg(since)::timestamptz
         AND NOT (status = 'failed_terminal' AND result_evidence->>'declined' IS NOT DISTINCT FROM 'true'))
        OR (status IN ('pending', 'failed_retryable', 'unknown_needs_verify')
            AND expires_at IS NOT NULL AND expires_at < sqlc.arg(now)::timestamptz)
      )
ORDER BY created_at, id
LIMIT sqlc.arg(row_limit)::int;

-- Select abandoned-operation items whose operation is no longer abandoned
-- (it ran after all, or is gone).
-- name: ListRecoveredAbandonedIntentItems :many
SELECT s.* FROM billing.incident_items s
JOIN billing.incidents n ON n.id = s.incident_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.type = 'operation.unsettled' AND n.subject = 'abandoned'
  AND s.cleared_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.actions pi
      WHERE pi.merchant_id = s.merchant_id AND 'provider_intent:' || pi.id::text = s.key
        AND ((pi.status IN ('failed_terminal', 'expired')
              AND NOT (pi.status = 'failed_terminal' AND pi.result_evidence->>'declined' IS NOT DISTINCT FROM 'true'))
             OR (pi.status IN ('pending', 'failed_retryable', 'unknown_needs_verify')
                 AND pi.expires_at IS NOT NULL AND pi.expires_at < sqlc.arg(now)::timestamptz))
  );

-- CROSS-MERCHANT: the active merchants.
-- name: ListActiveMerchantIDs :many
SELECT id FROM billing.merchants
WHERE status = 'active' AND deleted_at IS NULL
ORDER BY id;

-- notify.access_ended: customers whose last window of a product closed in
-- (closed_after, now] with no other live window of it. Unions closed
-- independent product_access rows with ended subscriptions, lapsed held-renewal
-- bounded grace windows, past_due suspend-during-dunning closes, and unfinalized
-- period-end cancels. One row per customer and product (latest close); none of
-- an erased customer. NULL customer_id = merchant-wide.
-- name: ListRecentlyClosedLastAccessWindows :many
WITH candidates AS (
    -- 1. Independent grants/purchases closed in (closed_after, now].
    SELECT e.id, e.customer_id, e.product_id,
           LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz))::timestamptz AS closed_at,
           e.source_type::text AS source_type, e.source_id::text AS source_id,
           e.payment_id, e.revoked_at, e.revoke_reason
    FROM billing.product_access e
    WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
      AND (sqlc.narg(customer_id)::uuid IS NULL OR e.customer_id = sqlc.narg(customer_id)::uuid)
      AND e.deleted_at IS NULL
      AND (e.ends_at IS NOT NULL OR e.revoked_at IS NOT NULL)
      AND e.source_type <> 'book_history'
      AND (e.revoked_at IS NOT NULL OR e.ends_at > e.created_at)
      AND LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) > sqlc.arg(closed_after)::timestamptz
      AND LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) <= sqlc.arg(now)::timestamptz
    UNION ALL
    -- 2. Ended subscriptions (excluding upgrades) closing in (closed_after, now].
    SELECT si.id, s.customer_id, si.product_id,
           (CASE WHEN s.end_reason = 'chargeback' THEN COALESCE(s.canceled_at, s.ended_at) ELSE s.ended_at END)::timestamptz AS closed_at,
           'subscription'::text AS source_type, s.id::text AS source_id,
           NULL::uuid AS payment_id,
           CASE WHEN s.end_reason IN ('chargeback', 'refund', 'merchant', 'admin', 'dunning_exhausted', 'unpaid_cutoff') THEN COALESCE(s.canceled_at, s.ended_at) END::timestamptz AS revoked_at,
           CASE
               WHEN s.end_reason = 'chargeback' THEN 'chargeback'
               WHEN s.end_reason = 'refund' THEN 'refund'
               WHEN s.end_reason IN ('dunning_exhausted', 'unpaid_cutoff') THEN 'dunning'
               WHEN s.end_reason IN ('merchant', 'admin') THEN 'admin'
           END::text AS revoke_reason
    FROM billing.subscriptions s
    JOIN billing.subscription_items si
      ON si.merchant_id = s.merchant_id AND si.subscription_id = s.id AND si.removed_at IS NULL
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
      AND s.deleted_at IS NULL
      AND s.status = 'ended'
      AND s.end_reason IS DISTINCT FROM 'upgrade'
      AND s.ended_at IS NOT NULL
      AND (CASE WHEN s.end_reason = 'chargeback' THEN COALESCE(s.canceled_at, s.ended_at) ELSE s.ended_at END) > sqlc.arg(closed_after)::timestamptz
      AND (CASE WHEN s.end_reason = 'chargeback' THEN COALESCE(s.canceled_at, s.ended_at) ELSE s.ended_at END) <= sqlc.arg(now)::timestamptz
    UNION ALL
    -- 3. Active cancel_at_period_end subscriptions whose paid period closed in (closed_after, now].
    SELECT si.id, s.customer_id, si.product_id,
           p_end.val::timestamptz AS closed_at,
           'subscription'::text AS source_type, s.id::text AS source_id,
           NULL::uuid AS payment_id, NULL::timestamptz AS revoked_at, NULL::text AS revoke_reason
    FROM billing.subscriptions s
    JOIN billing.subscription_items si
      ON si.merchant_id = s.merchant_id AND si.subscription_id = s.id AND si.removed_at IS NULL
    CROSS JOIN LATERAL (
        SELECT billing.derive_sub_period_end(
            si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
            s.calendar_anchor_at, s.current_period_starts_at, s.current_period_ends_at
        ) AS val
    ) p_end
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
      AND s.deleted_at IS NULL
      AND s.status = 'active'
      AND s.cancel_at_period_end
      AND s.current_period_ends_at IS NOT NULL
      AND p_end.val > sqlc.arg(closed_after)::timestamptz
      AND p_end.val <= sqlc.arg(now)::timestamptz
    UNION ALL
    -- 4. Engine held-renewal bounded grace lapsed under suspend_when_held = true.
    SELECT si.id, s.customer_id, si.product_id,
           g.grace_end::timestamptz AS closed_at,
           'grace'::text AS source_type, s.id::text AS source_id,
           NULL::uuid AS payment_id, NULL::timestamptz AS revoked_at, NULL::text AS revoke_reason
    FROM billing.subscriptions s
    JOIN billing.subscription_items si
      ON si.merchant_id = s.merchant_id AND si.subscription_id = s.id AND si.removed_at IS NULL
    LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
    CROSS JOIN LATERAL (
        SELECT billing.derive_sub_period_end(
            si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
            s.calendar_anchor_at, s.current_period_starts_at, s.current_period_ends_at
        ) + billing.derive_renewal_grace(billing.derive_sub_period_span(
            si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
            s.current_period_starts_at, s.current_period_ends_at,
            pr.billing_interval_months, pr.billing_interval_hours
        )) AS grace_end
    ) g
    WHERE sqlc.arg(suspend_when_held)::boolean
      AND s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
      AND s.deleted_at IS NULL
      AND s.status = 'active'
      AND NOT s.cancel_at_period_end AND s.canceled_at IS NULL
      AND s.collection_policy = 'engine'
      AND s.current_period_ends_at IS NOT NULL
      AND s.current_period_ends_at >= sqlc.arg(closed_after)::timestamptz - interval '24 hours'
      AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz
      AND billing.derive_sub_matches_period(
          si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
          s.calendar_anchor_at, si.is_primary, s.collection_policy, pr.billing_interval_hours,
          s.current_period_starts_at, s.current_period_ends_at
      )
      AND g.grace_end > sqlc.arg(closed_after)::timestamptz
      AND g.grace_end <= sqlc.arg(now)::timestamptz
      AND NOT EXISTS (
          SELECT 1 FROM billing.actions a
          WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
            AND a.intent_type = 'subscription_collection'
            AND a.status IN ('in_flight', 'unknown_needs_verify')
            AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
      )
    UNION ALL
    -- 5. past_due subscriptions whose access closed under suspend_during_dunning = true.
    SELECT si.id, s.customer_id, si.product_id,
           GREATEST(
               p_end.val,
               COALESCE((SELECT max(sc.occurred_at) FROM billing.subscription_changes sc
                         WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id
                           AND sc.kind = 'status' AND sc.to_status = 'past_due'), p_end.val)
           )::timestamptz AS closed_at,
           'grace'::text AS source_type, s.id::text AS source_id,
           NULL::uuid AS payment_id,
           GREATEST(
               p_end.val,
               COALESCE((SELECT max(sc.occurred_at) FROM billing.subscription_changes sc
                         WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id
                           AND sc.kind = 'status' AND sc.to_status = 'past_due'), p_end.val)
           )::timestamptz AS revoked_at,
           'dunning'::text AS revoke_reason
    FROM billing.subscriptions s
    JOIN billing.subscription_items si
      ON si.merchant_id = s.merchant_id AND si.subscription_id = s.id AND si.removed_at IS NULL
    CROSS JOIN LATERAL (
        SELECT billing.derive_sub_period_end(
            si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
            s.calendar_anchor_at, s.current_period_starts_at, s.current_period_ends_at
        ) AS val
    ) p_end
    WHERE sqlc.arg(suspend_during_dunning)::boolean
      AND s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
      AND s.deleted_at IS NULL
      AND s.status = 'past_due'
      AND p_end.val IS NOT NULL
      AND GREATEST(
          p_end.val,
          COALESCE((SELECT max(sc.occurred_at) FROM billing.subscription_changes sc
                    WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id
                      AND sc.kind = 'status' AND sc.to_status = 'past_due'), p_end.val)
      ) > sqlc.arg(closed_after)::timestamptz
      AND GREATEST(
          p_end.val,
          COALESCE((SELECT max(sc.occurred_at) FROM billing.subscription_changes sc
                    WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id
                      AND sc.kind = 'status' AND sc.to_status = 'past_due'), p_end.val)
      ) <= sqlc.arg(now)::timestamptz
    UNION ALL
    -- 6. Active/past_due subscription paid invoice lines revoked by a payment
    -- refund in (closed_after, now] (a refund never cancels the subscription).
    SELECT l.id, s.customer_id, l.product_id,
           l.service_ended_at::timestamptz AS closed_at,
           'subscription'::text AS source_type, s.id::text AS source_id,
           o.payment_id,
           l.service_ended_at::timestamptz AS revoked_at,
           'refund'::text AS revoke_reason
    FROM billing.invoice_lines l
    JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id AND o.status = 'paid'
    JOIN billing.subscriptions s
      ON s.merchant_id = l.merchant_id AND s.id = COALESCE(o.subscription_id, l.subscription_id) AND s.deleted_at IS NULL
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
      AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
      AND l.product_id IS NOT NULL AND l.source IS NULL AND l.amount >= 0
      AND l.service_ended_at IS NOT NULL
      AND l.service_ended_at > sqlc.arg(closed_after)::timestamptz
      AND l.service_ended_at <= sqlc.arg(now)::timestamptz
      AND EXISTS (
          SELECT 1 FROM billing.payments rp
          WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
            AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
            AND rp.deleted_at IS NULL AND rp.access_revoked_at IS NOT NULL
      )
)
SELECT DISTINCT ON (e.customer_id, e.product_id)
       e.id, e.customer_id, e.product_id,
       e.closed_at, e.source_type, e.source_id, e.payment_id, e.revoked_at, e.revoke_reason
FROM candidates e
WHERE NOT EXISTS (
      SELECT 1 FROM billing.product_access live
      WHERE live.merchant_id = sqlc.arg(merchant_id)::uuid
        AND live.customer_id = e.customer_id
        AND live.product_id = e.product_id
        AND live.deleted_at IS NULL AND live.revoked_at IS NULL
        AND live.starts_at <= sqlc.arg(now)::timestamptz
        AND (live.ends_at IS NULL OR live.ends_at > sqlc.arg(now)::timestamptz)
  )
  AND NOT EXISTS (
      SELECT 1
      FROM billing.subscription_items si
      JOIN billing.subscriptions s
        ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
       AND s.deleted_at IS NULL
       AND (s.status IN ('active', 'past_due') OR (s.status = 'ended' AND s.ended_at > sqlc.arg(now)::timestamptz))
      LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
      -- fragment:begin sub_item_windows as_of=sqlc.arg(now)::timestamptz
      CROSS JOIN LATERAL (
          SELECT s.collection_policy = 'engine' AND s.status = 'ended'
                 AND s.current_period_ends_at IS NOT NULL AND s.current_period_ends_at < s.ended_at
                 AND EXISTS (
                     SELECT 1 FROM billing.subscription_changes sc
                     WHERE sc.merchant_id = s.merchant_id AND sc.subscription_id = s.id AND sc.kind = 'status'
                       AND sc.from_status = 'past_due' AND sc.to_status = 'ended'
                       AND sc.from_current_period_ends_at = s.current_period_ends_at
                       AND sc.occurred_at >= s.current_period_ends_at
                 ) AS was_past_due
          OFFSET 0
      ) closed_case
      CROSS JOIN LATERAL billing.project_sub_item_windows(
          CASE WHEN closed_case.was_past_due THEN 'past_due' ELSE s.status END,
          s.collection_policy, s.cancel_at_period_end,
          CASE WHEN NOT closed_case.was_past_due THEN s.canceled_at END,
          s.end_reason, s.ended_at, s.provider_read_at, NULL::timestamptz,
          si.provider_access_default_snapshot, si.access_duration_hours_snapshot,
          s.calendar_anchor_at, si.is_primary,
          s.current_period_starts_at, s.current_period_ends_at, s.started_at, s.created_at,
          pr.billing_interval_months, pr.billing_interval_hours,
          s.book_access_as_of, s.book_access_keeps_grace,
          NULL::timestamptz, NULL::timestamptz,
          (s.collection_policy = 'engine' AND s.status = 'active' AND sqlc.arg(suspend_when_held)::boolean AND EXISTS (
              SELECT 1 FROM billing.actions a
              WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
                AND a.intent_type = 'subscription_collection'
                AND a.status IN ('in_flight', 'unknown_needs_verify')
                AND a.result_evidence->>'unresolved_renewal_grace_at' IS NOT NULL
          )),
          COALESCE((
              SELECT EXISTS (
                  SELECT 1 FROM billing.payments rp
                  WHERE rp.merchant_id = o.merchant_id AND rp.customer_id = o.customer_id
                    AND (rp.id = o.payment_id OR rp.invoice_id = o.id)
                    AND rp.deleted_at IS NULL AND rp.access_revoked_at <= sqlc.arg(now)::timestamptz
              )
              FROM billing.invoices o
              JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
              WHERE o.merchant_id = s.merchant_id AND o.customer_id = s.customer_id
                AND o.status = 'paid' AND l.source IS NULL AND l.product_id = si.product_id AND l.amount >= 0
                AND COALESCE(o.subscription_id, l.subscription_id) = s.id
              ORDER BY COALESCE(l.service_ends_at, o.period_ends_at, o.completed_at, o.created_at) DESC, o.created_at DESC, o.id DESC
              LIMIT 1
          ), false),
          (s.collection_policy <> 'engine' AND sqlc.arg(suspend_during_dunning)::boolean),
          sqlc.arg(suspend_when_held)::boolean,
          sqlc.arg(now)::timestamptz
      ) raw
      CROSS JOIN LATERAL (
          -- Engine grace is split at recorded policy changes.
          SELECT raw.w_start,
                 LEAST(raw.w_end, s.grace_cutoff_at,
                       CASE WHEN s.collection_policy = 'engine' AND s.status = 'past_due'
                                  AND raw.w_end = 'infinity'::timestamptz THEN s.current_period_ends_at END) AS w_end
          WHERE raw.w_end IS NOT NULL AND NOT closed_case.was_past_due
          UNION ALL
          SELECT GREATEST(raw.w_start, s.current_period_ends_at, span.starts_at),
                 LEAST(raw.w_end, s.grace_cutoff_at, s.canceled_at, s.ended_at, span.ends_at)
          FROM (
              SELECT starts_at, lead(starts_at) OVER (ORDER BY starts_at, id) AS ends_at, suspend
              FROM (
                  SELECT id, occurred_at AS starts_at,
                         COALESCE(changes->'fields'->'dunning_policy'->'after'->>'access_during_dunning' = 'suspend', false) AS suspend
                  FROM billing.merchant_config_changes
                  WHERE merchant_id = s.merchant_id AND object_type = 'merchant' AND object_id = s.merchant_id::text
                    AND (action IN ('create', 'delete') OR changes->'fields' ? 'dunning_policy')
                  UNION ALL
                  -- Use the caller's policy before the first recorded document.
                  SELECT NULL::uuid, '-infinity'::timestamptz, sqlc.arg(suspend_during_dunning)::boolean
              ) policy
          ) span
          WHERE s.collection_policy = 'engine' AND (s.status = 'past_due' OR closed_case.was_past_due)
            AND raw.w_start IS NOT NULL AND raw.w_end = 'infinity'::timestamptz AND NOT span.suspend
            AND (span.ends_at IS NULL OR span.ends_at > sqlc.arg(now)::timestamptz)
      ) d
      -- fragment:end sub_item_windows
      WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid
        AND si.customer_id = e.customer_id
        AND si.product_id = e.product_id
        AND si.removed_at IS NULL
        AND d.w_start IS NOT NULL AND d.w_end IS NOT NULL
        AND d.w_start <= sqlc.arg(now)::timestamptz AND d.w_end > sqlc.arg(now)::timestamptz AND d.w_start < d.w_end
  )
  AND NOT (e.revoke_reason IS NOT DISTINCT FROM 'superseded' AND (
      EXISTS (
          SELECT 1 FROM billing.product_access nw
          WHERE nw.merchant_id = sqlc.arg(merchant_id)::uuid
            AND nw.customer_id = e.customer_id
            AND nw.deleted_at IS NULL AND nw.revoked_at IS NULL
            AND (nw.ends_at IS NULL OR nw.ends_at > sqlc.arg(now)::timestamptz)
      )
      OR EXISTS (
          SELECT 1 FROM billing.subscriptions ns
          WHERE ns.merchant_id = sqlc.arg(merchant_id)::uuid
            AND ns.customer_id = e.customer_id
            AND ns.deleted_at IS NULL AND ns.status = 'active'
      )
  ))
  AND NOT EXISTS (
      SELECT 1 FROM billing.customers erased
      WHERE erased.merchant_id = sqlc.arg(merchant_id)::uuid AND erased.id = e.customer_id
        AND erased.erased_at IS NOT NULL
  )
ORDER BY e.customer_id, e.product_id, e.closed_at DESC;

-- name: ConvergeObservedFrom :one
-- When a merchant-wide converge begins to look, on the clock that stamps
-- incident items' last_seen_at.
SELECT clock_timestamp()::timestamptz AS observed_from;

-- name: ListClearedItems :many
-- Select open items a merchant-wide converge no longer reports (keep = type
-- || chr(31) || subject || chr(31) || key) of the standing it reports in full:
-- patterns of type || chr(31) || its incidents' subject (LIKE). Including the
-- incident's subject ensures that when a finding moves to a different incident
-- subject while keeping the same item key (e.g. a duplicate-billing winner
-- flip), the prior incident's item is cleared rather than kept open alongside
-- the new one. One another pass saw after this one began to look stays: an
-- overlapping pass that scanned earlier never clears what a later one found.
-- customer_id, given, narrows them to one customer's.
SELECT i.* FROM billing.incident_items i
JOIN billing.incidents n ON n.id = i.incident_id
 WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
   AND (i.type || chr(31) || n.subject) LIKE ANY(sqlc.arg(standing)::text[])
   AND i.cleared_at IS NULL
   AND (sqlc.narg(customer_id)::text IS NULL OR i.body->'local'->>'customer_id' = sqlc.narg(customer_id)::text)
   AND i.last_seen_at < sqlc.arg(observed_from)::timestamptz
   AND NOT ((i.type || chr(31) || n.subject || chr(31) || i.key) = ANY(sqlc.arg(keep)::text[]));

-- CROSS-MERCHANT: the merchants whose health incidents may have changed since
-- the last hourly pass: health incidents still open, engine renewals past
-- their earliest allowance, provider operations that changed or aged past the
-- stuck threshold, and timed access windows that lapsed. Index probes per
-- merchant; ids in order after a cursor.
-- name: ListHealthMerchants :many
SELECT m.id FROM billing.merchants m
WHERE m.status = 'active' AND m.deleted_at IS NULL AND m.id > sqlc.arg(after_merchant_id)::uuid
  AND (EXISTS (SELECT 1 FROM billing.incidents f WHERE f.merchant_id = m.id AND f.type = ANY(sqlc.arg(types)::text[])
               AND f.state = 'open')
    OR EXISTS (SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id = m.id AND s.collection_policy = 'engine'
               AND s.status IN ('active', 'past_due') AND s.deleted_at IS NULL AND s.current_period_ends_at <= sqlc.arg(held_before)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.actions i WHERE i.merchant_id = m.id AND i.updated_at > sqlc.arg(active_since)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.payment_collections c WHERE c.merchant_id = m.id AND c.updated_at > sqlc.arg(active_since)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.actions i WHERE i.merchant_id = m.id
               AND i.status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify')
               AND CASE WHEN i.status = 'pending' AND i.last_failure_reason IS NULL THEN i.next_attempt_at ELSE i.created_at END <= sqlc.arg(stuck_before)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.product_access e WHERE e.merchant_id = m.id AND e.deleted_at IS NULL
               AND (e.ends_at IS NOT NULL OR e.revoked_at IS NOT NULL)
               AND LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) > sqlc.arg(lapsed_since)::timestamptz
               AND LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) <= sqlc.arg(now)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.product_access e WHERE e.merchant_id = m.id AND e.deleted_at IS NULL
               AND (e.ends_at IS NOT NULL OR e.revoked_at IS NOT NULL)
               AND LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) > sqlc.arg(now)::timestamptz
               AND LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) <= sqlc.arg(renewal_reminder_before)::timestamptz
               AND e.source_type = 'grant' AND e.revoked_at IS NULL AND COALESCE(e.grant_reason, '') <> 'staff'
               AND EXISTS (SELECT 1 FROM billing.eventlog_events ev
                           WHERE ev.merchant_id = e.merchant_id
                             AND ev.subject_id = e.customer_id::text
                             AND ev.event_type = 'access_renewal_required'
                             AND ev.source = 'notification'
                             AND ev.subject_type = 'customer'
                             AND ev.erased_at IS NULL))
    OR EXISTS (SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id = m.id AND s.deleted_at IS NULL
               AND ((s.status = 'ended' AND s.ended_at > sqlc.arg(lapsed_since)::timestamptz AND s.ended_at <= sqlc.arg(now)::timestamptz)
                 OR (s.status = 'active' AND s.cancel_at_period_end AND s.current_period_ends_at > sqlc.arg(lapsed_since)::timestamptz AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz)
                 OR (s.status = 'past_due' AND s.current_period_ends_at IS NOT NULL AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz))))
ORDER BY m.id
LIMIT sqlc.arg(merchant_limit)::int;

-- name: ListUpcomingAccessRenewalReminders :many
-- Customers with a live non-staff grant ending within (now, reminder_before]
-- whose overall live grant access for that product ends at that finite
-- deadline (no indefinite, staff, purchased, or later-ending live grant), who have an
-- unresolved access_renewal_required fact created on or before created_before,
-- have not already been sent access_renewal_reminder for that deadline in the
-- current open cycle, and are not erased. Callers re-verify open notice state,
-- paid ownership, and staff grants under customer lock before emitting
-- access_renewal_reminder.
WITH expiring_grants AS (
    SELECT DISTINCT pa.customer_id, pa.product_id
    FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND (sqlc.narg(customer_id)::uuid IS NULL OR pa.customer_id = sqlc.narg(customer_id)::uuid)
      AND pa.deleted_at IS NULL
      AND (pa.ends_at IS NOT NULL OR pa.revoked_at IS NOT NULL)
      AND LEAST(COALESCE(pa.ends_at, 'infinity'::timestamptz), COALESCE(pa.revoked_at, 'infinity'::timestamptz)) > sqlc.arg(now)::timestamptz
      AND LEAST(COALESCE(pa.ends_at, 'infinity'::timestamptz), COALESCE(pa.revoked_at, 'infinity'::timestamptz)) <= sqlc.arg(reminder_before)::timestamptz
      AND pa.source_type = 'grant'
      AND pa.revoked_at IS NULL
      AND COALESCE(pa.grant_reason, '') <> 'staff'
      AND pa.starts_at <= sqlc.arg(now)::timestamptz
),
live_tail AS (
    SELECT eg.customer_id,
           eg.product_id,
           bool_and(pa.ends_at IS NOT NULL) AS all_finite,
           bool_or(COALESCE(pa.grant_reason, '') = 'staff') AS has_staff,
           bool_or(pa.source_type = 'purchase' OR
             -- fragment:begin imported_purchase
             (pa.source_type = 'grant' AND pa.grant_reason = 'import' AND EXISTS (
                 WITH RECURSIVE origin(source_id) AS (
                     SELECT pa.source_id
                     UNION
                     SELECT earlier.source_id
                     FROM origin
                     JOIN billing.product_access earlier
                       ON earlier.merchant_id = pa.merchant_id AND earlier.customer_id = pa.customer_id
                      AND origin.source_id = 'moved:eg_' || earlier.id::text
                 )
                 SELECT 1 FROM origin WHERE starts_with(origin.source_id, 'import:purchase:')
             ))
             -- fragment:end imported_purchase
           ) AS has_purchase,
           max(pa.ends_at)::timestamptz AS ends_at
    FROM expiring_grants eg
    JOIN billing.product_access pa
      ON pa.merchant_id = sqlc.arg(merchant_id)::uuid
     AND pa.customer_id = eg.customer_id
     AND pa.product_id = eg.product_id
     AND pa.deleted_at IS NULL
     AND pa.revoked_at IS NULL
     AND pa.starts_at <= sqlc.arg(now)::timestamptz
     AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(now)::timestamptz)
    GROUP BY eg.customer_id, eg.product_id
)
SELECT lt.customer_id, lt.product_id, lt.ends_at
FROM live_tail lt
JOIN billing.customers c
  ON c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = lt.customer_id
WHERE lt.all_finite
  AND NOT lt.has_staff
  AND NOT lt.has_purchase
  AND lt.ends_at > sqlc.arg(now)::timestamptz
  AND lt.ends_at <= sqlc.arg(reminder_before)::timestamptz
  AND c.erased_at IS NULL
  AND EXISTS (
      SELECT 1
      FROM billing.eventlog_events ev
      WHERE ev.merchant_id = sqlc.arg(merchant_id)::uuid
        AND ev.subject_id = lt.customer_id::text
        AND ev.event_type = 'access_renewal_required'
        AND ev.source = 'notification'
        AND ev.subject_type = 'customer'
        AND ev.erased_at IS NULL
        AND ev.data->>'product_id' = 'prod_' || lt.product_id::text
        AND ev.occurred_at <= sqlc.arg(created_before)::timestamptz
        AND NOT EXISTS (
            SELECT 1
            FROM billing.eventlog_events res
            WHERE res.merchant_id = ev.merchant_id
              AND res.subject_id = ev.subject_id
              AND res.event_type = 'notice_resolved'
              AND res.source = 'notification'
              AND res.subject_type = 'customer'
              AND res.erased_at IS NULL
              AND res.data->>'notice_kind' = 'access_renewal_required'
              AND res.data->>'product_id' = 'prod_' || lt.product_id::text
              AND res.position > ev.position
        )
        AND NOT EXISTS (
            SELECT 1
            FROM billing.eventlog_events rem
            WHERE rem.merchant_id = ev.merchant_id
              AND rem.subject_id = ev.subject_id
              AND rem.event_type = 'access_renewal_reminder'
              AND rem.source = 'notification'
              AND rem.subject_type = 'customer'
              AND rem.erased_at IS NULL
              AND rem.data->>'product_id' = 'prod_' || lt.product_id::text
              AND rem.position > ev.position
              AND CASE WHEN rem.data->>'ended_at' IS NOT NULL
                  THEN (rem.data->>'ended_at')::timestamptz = lt.ends_at
                  ELSE false END
        )
  )
ORDER BY lt.customer_id, lt.product_id
LIMIT sqlc.arg(row_limit)::int;

-- name: SummarizeHeldEngineRenewals :one
-- LIFE life.renewal.held: engine renewals with no outcome past their allowance
-- or a past_due retry more than a day overdue with no live collection.
SELECT count(*)::int AS held,
       COALESCE(min(due.paid_through), sqlc.arg(now)::timestamptz)::timestamptz AS oldest_due_at
FROM (
    SELECT s.current_period_ends_at AS paid_through
    FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.deleted_at IS NULL AND s.canceled_at IS NULL
      AND s.status = 'active' AND s.collection_policy = 'engine'
      AND s.current_period_ends_at > s.current_period_starts_at
      AND s.current_period_ends_at + LEAST(interval '24 hours', GREATEST(interval '2 hours',
          (s.current_period_ends_at - s.current_period_starts_at) / 10)) <= sqlc.arg(now)::timestamptz
      AND NOT EXISTS (
          SELECT 1 FROM billing.actions a
          WHERE a.merchant_id = s.merchant_id AND a.subscription_id = s.id
            AND a.intent_type = 'subscription_collection' AND a.status = 'discarded' AND a.origin = 'system'
            AND (a.payload->>'previous_period_end')::timestamptz = s.current_period_ends_at
      )
    UNION ALL
    SELECT s.current_period_ends_at AS paid_through
    FROM billing.invoices i
    JOIN billing.subscriptions s ON s.merchant_id = i.merchant_id AND s.id = i.subscription_id
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.deleted_at IS NULL AND s.canceled_at IS NULL AND NOT s.cancel_at_period_end
      AND s.status = 'past_due' AND s.collection_policy = 'engine'
      AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = 'engine'
      AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open' AND i.payment_status <> 'processing'
      AND i.next_collection_attempt_at < sqlc.arg(now)::timestamptz - interval '24 hours'
      AND NOT EXISTS (
          SELECT 1 FROM billing.actions a
          WHERE a.merchant_id = i.merchant_id
            AND a.category = 'charge'
            AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
            AND (a.invoice_id = i.id
                 OR (a.subscription_id = s.id AND a.intent_type IN ('subscription_collection', 'manual_rebill', 'solana_pull')))
      )
      AND NOT EXISTS (
          SELECT 1 FROM billing.payment_collections c
          WHERE c.merchant_id = i.merchant_id AND c.invoice_id = i.id
            AND c.status = 'requires_action'
      )
) due;

-- name: ListSubscriptionVaultRefs :many
SELECT s.id,
       COALESCE(
           NULLIF(btrim(pm.rail_customer_ref), ''),
           NULLIF(btrim(pc.remote_customer_ref), ''),
           sole_pm.rail_customer_ref
       )::text AS rail_customer_ref
FROM billing.subscriptions s
LEFT JOIN billing.customers cu
  ON cu.merchant_id = s.merchant_id
 AND cu.id = s.customer_id
 AND s.payment_method_id IS NULL
 AND s.price_id IS NOT NULL
 AND s.card_subscription
LEFT JOIN billing.payment_methods pm
  ON pm.merchant_id = s.merchant_id
 AND pm.id = COALESCE(s.payment_method_id, cu.default_payment_method_id)
 AND (s.payment_method_id IS NOT NULL OR pm.psp_id = s.psp_id)
LEFT JOIN billing.psp_customers pc
  ON pc.merchant_id = s.merchant_id
 AND pc.customer_id = s.customer_id
 AND pc.psp_id = s.psp_id
 AND s.payment_method_id IS NULL
 AND NULLIF(btrim(pm.rail_customer_ref), '') IS NULL
LEFT JOIN LATERAL (
    SELECT COALESCE(
        CASE WHEN count(DISTINCT btrim(m.rail_customer_ref)) FILTER (WHERE m.status <> 'removed') = 1
             THEN min(btrim(m.rail_customer_ref)) FILTER (WHERE m.status <> 'removed') END,
        CASE WHEN count(DISTINCT btrim(m.rail_customer_ref)) = 1
             THEN min(btrim(m.rail_customer_ref)) END
    ) AS rail_customer_ref
    FROM billing.payment_methods m
    WHERE m.merchant_id = s.merchant_id
      AND m.customer_id = s.customer_id
      AND m.psp_id = s.psp_id
      AND m.rail_customer_ref IS NOT NULL
      AND btrim(m.rail_customer_ref) <> ''
) sole_pm ON s.payment_method_id IS NULL
         AND NULLIF(btrim(pm.rail_customer_ref), '') IS NULL
         AND NULLIF(btrim(pc.remote_customer_ref), '') IS NULL
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.id = ANY(sqlc.arg(ids)::uuid[])
  AND s.deleted_at IS NULL
  AND COALESCE(
      NULLIF(btrim(pm.rail_customer_ref), ''),
      NULLIF(btrim(pc.remote_customer_ref), ''),
      sole_pm.rail_customer_ref
  ) IS NOT NULL;

-- The PSP's live provider schedules with no accepted terms: each landed
-- without them (an import, an adoption) or whose terms a read did not prove
-- (its incident while the subscription is an open item of an unproven
-- subscription.terms incident, else the nil id); keyset paged by id.
-- name: ListUnresolvedScheduleSubscriptions :many
SELECT COALESCE(f.incident_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS incident_id, s.id AS subscription_id
FROM billing.subscriptions s
LEFT JOIN LATERAL (SELECT i.incident_id FROM billing.incident_items i JOIN billing.incidents n ON n.id = i.incident_id
    WHERE i.merchant_id = s.merchant_id AND i.type = 'subscription.terms' AND i.key = 'subscription:' || s.id::text
      AND i.cleared_at IS NULL AND left(n.subject, 9) = 'unproven:' LIMIT 1) f ON true
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid AND s.deleted_at IS NULL
  AND s.rail IN ('nmi', 'ccbill') AND s.collection_policy <> 'engine' AND s.price_id IS NOT NULL AND s.rail_subscription_id IS NOT NULL
  AND s.status IN ('active', 'past_due')
  AND s.terms_source IS NULL
  AND s.id > sqlc.arg(after_id)::uuid
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;

-- Open unresolved receipts of the named subscriptions on one PSP.
-- name: ListUnresolvedReceipts :many
SELECT id, substr(subject, 9)::text AS transaction_id, (evidence->>'subscription_id')::text AS subscription_id
FROM billing.incidents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND type = 'pull.bill.unresolved' AND psp_id = sqlc.arg(psp_id)::uuid
  AND state = 'open'
  AND evidence->>'subscription_id' = ANY(sqlc.arg(subscription_ids)::text[])
ORDER BY subject
LIMIT sqlc.arg(row_limit)::int;

-- name: ListRecordedSubscriptionCharges :many
SELECT subscription_id, transaction_id::text AS transaction_id, 'succeeded'::text AS status,
       occurred_at::timestamptz AS occurred_at, amount::bigint AS amount, currency::text AS currency,
       ''::text AS response_code
FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND occurred_at >= sqlc.arg(since)::timestamptz AND reversal_kind IS NULL AND deleted_at IS NULL
UNION ALL
SELECT subscription_id, transaction_id::text, 'failed'::text, attempted_at::timestamptz, amount::bigint,
       COALESCE(currency, '')::text, COALESCE(response_code, '')::text
FROM billing.payment_attempts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND attempted_at >= sqlc.arg(since)::timestamptz AND outcome <> 'approved' AND transaction_id IS NOT NULL;
