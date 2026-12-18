-- Append-only subscription causal facts, provider schedule observations, and
-- batched primary-truth loaders for subscription derivation and reprojection.

-- name: AppendSubscriptionFact :exec
INSERT INTO billing.subscription_facts (
    merchant_id,
    subscription_id,
    fact_type,
    effective_at,
    observed_at,
    dedupe_key,
    source,
    actor,
    executor,
    operation_id,
    end_reason,
    immediate,
    certainty_leg,
    reason,
    price_id,
    product_id,
    subscription_item_id,
    payment_method_id,
    invoice_id,
    payment_id,
    action_id,
    import_id,
    payload
) VALUES (
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(subscription_id)::uuid,
    sqlc.arg(fact_type)::text,
    sqlc.arg(effective_at)::timestamptz,
    sqlc.arg(observed_at)::timestamptz,
    sqlc.arg(dedupe_key)::text,
    sqlc.arg(source)::text,
    sqlc.narg(actor)::text,
    sqlc.narg(executor)::text,
    sqlc.narg(operation_id)::uuid,
    sqlc.narg(end_reason)::text,
    sqlc.narg(immediate)::boolean,
    sqlc.narg(certainty_leg)::text,
    sqlc.narg(reason)::text,
    sqlc.narg(price_id)::uuid,
    sqlc.narg(product_id)::uuid,
    sqlc.narg(subscription_item_id)::uuid,
    sqlc.narg(payment_method_id)::uuid,
    sqlc.narg(invoice_id)::uuid,
    sqlc.narg(payment_id)::uuid,
    sqlc.narg(action_id)::uuid,
    sqlc.narg(import_id)::uuid,
    COALESCE(sqlc.narg(payload)::jsonb, '{}'::jsonb)
)
ON CONFLICT (merchant_id, subscription_id, fact_type, dedupe_key) DO NOTHING;

-- name: ListSubscriptionFactsBySubscriptionIDs :many
SELECT
    id,
    subscription_id,
    fact_type,
    effective_at,
    observed_at,
    tx_xid::text AS tx_xid,
    dedupe_key,
    source,
    actor,
    executor,
    operation_id,
    end_reason,
    immediate,
    certainty_leg,
    reason,
    price_id,
    product_id,
    subscription_item_id,
    payment_method_id,
    invoice_id,
    payment_id,
    action_id,
    import_id,
    payload
FROM billing.subscription_facts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
ORDER BY subscription_id, effective_at, id;

-- name: AppendProviderScheduleObservation :one
INSERT INTO billing.provider_schedule_observations (
    merchant_id,
    psp_id,
    rail,
    rail_subscription_id,
    status,
    raw_status,
    remote_customer_ref,
    remote_plan_id,
    remote_item_count,
    amount,
    raw_amount,
    currency,
    interval_days,
    interval_months,
    period_starts_at,
    next_billing_at,
    last_billed_at,
    started_at,
    canceled_at,
    end_reason,
    observed_at,
    observation_source,
    exhaustive_roster,
    state_digest
) VALUES (
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(psp_id)::uuid,
    sqlc.arg(rail)::text,
    sqlc.arg(rail_subscription_id)::text,
    sqlc.arg(status)::text,
    sqlc.narg(raw_status)::text,
    sqlc.narg(remote_customer_ref)::text,
    sqlc.narg(remote_plan_id)::text,
    sqlc.narg(remote_item_count)::integer,
    sqlc.narg(amount)::bigint,
    sqlc.narg(raw_amount)::text,
    sqlc.narg(currency)::text,
    sqlc.narg(interval_days)::integer,
    sqlc.narg(interval_months)::integer,
    sqlc.narg(period_starts_at)::timestamptz,
    sqlc.narg(next_billing_at)::timestamptz,
    sqlc.narg(last_billed_at)::timestamptz,
    sqlc.narg(started_at)::timestamptz,
    sqlc.narg(canceled_at)::timestamptz,
    sqlc.narg(end_reason)::text,
    sqlc.arg(observed_at)::timestamptz,
    sqlc.arg(observation_source)::text,
    sqlc.arg(exhaustive_roster)::boolean,
    sqlc.arg(state_digest)::bytea
)
ON CONFLICT (merchant_id, psp_id, rail_subscription_key, observation_source, observed_at, state_digest) DO NOTHING
RETURNING id;

-- name: GetLatestProviderScheduleObservationDigest :one
SELECT state_digest, observed_at, exhaustive_roster
FROM billing.provider_schedule_observations
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail_subscription_key = billing.rail_subscription_key(sqlc.arg(rail)::text, sqlc.arg(rail_subscription_id)::text)
ORDER BY observed_at DESC, id DESC
LIMIT 1;

-- name: ListProviderScheduleObservationsByKeys :many
SELECT
    id,
    psp_id,
    rail,
    rail_subscription_id,
    rail_subscription_key,
    status,
    raw_status,
    remote_customer_ref,
    remote_plan_id,
    remote_item_count,
    amount,
    raw_amount,
    currency,
    interval_days,
    interval_months,
    period_starts_at,
    next_billing_at,
    last_billed_at,
    started_at,
    canceled_at,
    end_reason,
    observed_at,
    observation_source,
    exhaustive_roster,
    state_digest,
    recorded_at
FROM billing.provider_schedule_observations
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail_subscription_key = ANY(sqlc.arg(rail_subscription_keys)::text[])
ORDER BY rail_subscription_key, observed_at, id;

-- name: ListSubscriptionDerivationPage :many
SELECT *
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(after_id)::uuid IS NULL OR id > sqlc.narg(after_id)::uuid)
ORDER BY id
LIMIT sqlc.arg(page_limit)::int;

-- name: ListSubscriptionInvoicesForDerivation :many
SELECT
    id,
    subscription_id,
    origin,
    source_kind,
    status,
    payment_status,
    collection_method,
    collection_owner,
    subscription_bill_kind,
    currency,
    total,
    amount_paid,
    credited_amount,
    period_starts_at,
    period_ends_at,
    due_at,
    completed_at,
    voided_at,
    uncollectible_at,
    next_collection_attempt_at,
    dunning_declines,
    dunning_transient_declines,
    dunning_declined_at,
    dunning_advised_at,
    dunning_wait,
    dunning_ends_at,
    dunning_resumed_at,
    dunning_retry_reason,
    dunning_scheduled_window,
    created_at,
    updated_at
FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
ORDER BY subscription_id, COALESCE(period_starts_at, created_at), id;

-- name: ListSubscriptionPaymentsForDerivation :many
SELECT
    id,
    subscription_id,
    invoice_id,
    checkout_session_id,
    psp_id,
    payment_method_id,
    channel,
    rail,
    transaction_id,
    amount,
    currency,
    status,
    reversal_kind,
    refunded_payment_id,
    chargeback_payment_id,
    refund_reason,
    occurred_at,
    created_at
FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND deleted_at IS NULL
ORDER BY subscription_id, occurred_at, id;

-- name: ListSubscriptionAttemptsForDerivation :many
-- A successor action makes its predecessor intermediate, even while the
-- successor is pending and has not recorded a processor attempt.
SELECT
    id,
    subscription_id,
    invoice_id,
    payment_id,
    payment_method_id,
    action_id,
    psp_id,
    rail,
    kind,
    owner,
    source,
    observed_via,
    outcome,
    decline_cause,
    reason,
    action,
    advice_code,
    network_advice_code,
    transaction_id,
    response_code,
    response_text,
    issuer_code,
    issuer_text,
    avs_result,
    cvv_result,
    amount,
    currency,
    renewal_due_at,
    attempted_at,
    provider_listed_at,
    COALESCE((SELECT (o.result_evidence ->> 'authorization_retry_at')::timestamptz
              FROM billing.actions o WHERE o.merchant_id = a.merchant_id AND o.id = a.action_id),
             '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS authorization_retry_at
FROM billing.payment_attempts a
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
  AND a.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND NOT EXISTS (
      SELECT 1 FROM billing.actions next
      WHERE next.merchant_id = a.merchant_id
        AND next.failover_group_id = a.failover_group_id
        AND next.failover_hop = a.attempt_index + 1
        AND next.failover_from_action_id = a.action_id
  )
ORDER BY subscription_id, attempted_at, id;

-- name: ListSubscriptionDisputesForDerivation :many
SELECT
    d.id,
    p.subscription_id::uuid AS subscription_id,
    d.payment_id,
    d.psp_id,
    d.rail,
    d.provider_ref,
    d.kind,
    d.reason,
    d.status,
    d.amount,
    d.currency,
    d.disputed_at,
    d.chargeback_at,
    d.closed_at,
    d.ended_at,
    d.sync_status
FROM billing.disputes d
JOIN billing.payments p
  ON p.merchant_id = d.merchant_id
 AND p.id = d.payment_id
WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND p.deleted_at IS NULL
ORDER BY p.subscription_id, d.disputed_at, d.id;

-- name: ListSubscriptionActionsForDerivation :many
SELECT
    id,
    subscription_id,
    invoice_id,
    payment_id,
    psp_id,
    rail,
    intent_type,
    status,
    origin,
    origin_reason,
    actor,
    idempotency_key,
    next_attempt_at,
    executed_at,
    created_at,
    COALESCE(CASE WHEN status = 'discarded' THEN canceled_at
         WHEN status = 'failed_terminal' AND result_evidence->>'not_executed_code' = 'renewal_elapsed' THEN updated_at
    END, '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS renewal_handoff_at,
    COALESCE((CASE WHEN origin = 'system' AND (status = 'discarded'
        OR (status = 'failed_terminal' AND result_evidence->>'not_executed_code' = 'renewal_elapsed')) THEN
        CASE intent_type
            WHEN 'subscription_collection' THEN payload->>'previous_period_end'
            WHEN 'manual_rebill' THEN payload->'renewal'->>'period_start'
        END
    END)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS renewal_handoff_due_at,
    COALESCE((result_evidence->>'authorization_deferred_at')::timestamptz, '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS authorization_deferred_at,
    COALESCE((result_evidence->>'authorization_retry_at')::timestamptz, '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS authorization_retry_at,
    COALESCE((CASE WHEN result_evidence ? 'authorization_deferred_at' THEN payload->>'previous_period_end' END)::timestamptz,
             '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS authorization_due_at
FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
ORDER BY subscription_id, created_at, id;

-- name: ListSubscriptionImportsForDerivation :many
SELECT
    ir.id,
    ir.import_id,
    ir.object_id::uuid AS subscription_id,
    ir.psp_id,
    ir.provider_ref,
    ir.state,
    ir.reason,
    ir.occurred_at,
    ir.applied_as_of,
    ir.first_active_as_of,
    ir.pending_end,
    ir.created_at,
    ir.updated_at,
    history.ends_at AS book_access_end
FROM billing.import_records ir
LEFT JOIN billing.product_access history ON history.merchant_id = ir.merchant_id AND history.id = (
    SELECT pa.id
    FROM billing.product_access pa
    WHERE pa.merchant_id = ir.merchant_id AND pa.customer_id = ir.customer_id
      AND pa.source_type = 'book_history' AND pa.source_id = ir.object_id::text
      AND pa.deleted_at IS NULL AND pa.revoked_at IS NULL
      AND pa.starts_at <= COALESCE(ir.first_active_as_of, ir.applied_as_of)
    ORDER BY pa.ends_at DESC NULLS FIRST
    LIMIT 1
)
WHERE ir.merchant_id = sqlc.arg(merchant_id)::uuid
  AND ir.kind = 'subscription'
  AND ir.object_id = ANY(sqlc.arg(subscription_ids)::uuid[])
ORDER BY ir.object_id, ir.created_at, ir.id;

-- name: ListCustomerLocationHints :many
-- Batch customer location hints (default payment method billing details,
-- customer tax address, and default saved address) for deterministic customer
-- timezone resolution.
SELECT
    c.id AS customer_id,
    c.tax_address AS customer_tax_address,
    ca.address AS customer_default_address,
    c.default_payment_method_id,
    pm.billing_details AS default_pm_billing_details
FROM billing.customers c
LEFT JOIN billing.customer_addresses ca
  ON ca.merchant_id = c.merchant_id AND ca.id = c.default_address_id
LEFT JOIN billing.payment_methods pm
  ON pm.merchant_id = c.merchant_id AND pm.id = c.default_payment_method_id
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
  AND c.id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: ListPaymentMethodBillingDetailsByIDs :many
-- Batch payment method billing_details for deterministic customer timezone
-- resolution.
SELECT id, billing_details
FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = ANY(sqlc.arg(ids)::uuid[]);
