-- billing.disputes: every case a processor reports about a charge, fraud
-- warnings among them, and what the dispute monitor counts from the records.

-- name: InsertDispute :one
-- A case the PSP reports for the first time; a concurrent first report of the
-- same case inserts nothing and reads it with GetDisputeForUpdate.
INSERT INTO billing.disputes (
    merchant_id, psp_id, rail, provider_ref, customer_id, payment_id, kind, network, reason, reason_code, provider_reason,
    amount, currency, status, disputed_at, chargeback_at, closed_at, observed_via, sync_status, sync_checked_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(rail)::text, sqlc.arg(provider_ref)::text,
    sqlc.narg(customer_id)::uuid, sqlc.narg(payment_id)::uuid, sqlc.arg(kind)::text, sqlc.arg(network)::text, sqlc.arg(reason)::text,
    sqlc.narg(reason_code)::text, sqlc.narg(provider_reason)::text, sqlc.narg(amount)::bigint, sqlc.narg(currency)::text,
    sqlc.arg(status)::text, sqlc.arg(disputed_at)::timestamptz, sqlc.narg(chargeback_at)::timestamptz,
    sqlc.narg(closed_at)::timestamptz, sqlc.arg(observed_via)::text,
    COALESCE(NULLIF(sqlc.arg(sync_status)::text, ''), 'verified'), sqlc.narg(sync_checked_at)::timestamptz
)
ON CONFLICT (merchant_id, psp_id, provider_ref) DO NOTHING
RETURNING *;

-- name: GetDisputeForUpdate :one
SELECT * FROM billing.disputes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND provider_ref = sqlc.arg(provider_ref)::text
FOR UPDATE;

-- name: LinkDisputePayments :exec
-- Names the payments that took the case's money back and returned it,
-- leaving everything else as the latest report left it.
UPDATE billing.disputes SET
    reversal_payment_id = COALESCE(sqlc.narg(reversal_payment_id)::uuid, reversal_payment_id),
    recovery_payment_id = COALESCE(sqlc.narg(recovery_payment_id)::uuid, recovery_payment_id),
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: MarkDisputeResponded :exec
UPDATE billing.disputes SET responded_at = sqlc.arg(responded_at)::timestamptz, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND responded_at IS NULL;

-- name: MarkUnmatchedDisputeResponded :exec
UPDATE billing.disputes SET responded_at = sqlc.arg(responded_at)::timestamptz, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND responded_at IS NULL AND payment_id IS NULL;

-- name: PaymentDisputeDecides :one
-- Whether a dispute decides the charge: an open inquiry or chargeback, or a
-- chargeback whose reversal was not booked. A fraud warning is no dispute.
SELECT EXISTS (
    SELECT 1 FROM billing.disputes
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(payment_id)::uuid
      AND kind <> 'fraud_warning' AND (status = 'open' OR (kind = 'chargeback' AND reversal_payment_id IS NULL))
)::boolean;

-- name: PaymentUnbookedDisputeAmount :one
-- What the charge's disputes that still decide it (open, lost, or an
-- unreported chargeback, whose PSP never reports its outcome) claim and no
-- booked reversal of theirs returned yet; an amount a case does not state is
-- the whole charge. A fraud warning is no dispute.
SELECT COALESCE(SUM(COALESCE(amount, sqlc.arg(charge_amount)::bigint)), 0)::bigint
FROM billing.disputes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(payment_id)::uuid
  AND kind <> 'fraud_warning' AND status IN ('open', 'lost', 'unreported') AND reversal_payment_id IS NULL;

-- name: PSPHasOpenThresholdIncident :one
-- Whether a dispute threshold incident of the PSP is open for the month a sale
-- settled in: its sales re-evaluate it. An ended month's is settled already.
SELECT EXISTS (
    SELECT 1 FROM billing.incidents
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND type = 'disputes.review' AND psp_id = sqlc.arg(psp_id)::uuid
      AND left(subject, 10) = 'threshold:' AND state = 'open' AND subject LIKE '%:' || sqlc.arg(month)::text
)::boolean;

-- name: GetAbsorbingPrevention :one
-- The prevented case whose RDR refund a Stripe refund of the charge for the
-- same amount, made no earlier than the case, is: one that absorbed none yet.
SELECT d.* FROM billing.disputes d
JOIN billing.payments r ON r.merchant_id = d.merchant_id AND r.id = d.reversal_payment_id
WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid AND d.payment_id = sqlc.arg(payment_id)::uuid
  AND d.kind = 'prevented' AND d.absorbed_refund_ref IS NULL AND d.disputed_at <= sqlc.arg(refunded_at)::timestamptz
  AND r.refund_reason = 'dispute_prevention' AND r.amount = -sqlc.arg(amount)::bigint AND r.currency = sqlc.arg(currency)::text
ORDER BY d.disputed_at
LIMIT 1
FOR UPDATE OF d;

-- name: AbsorbDisputeRefund :execrows
-- The case takes a provider refund as its RDR refund, once.
UPDATE billing.disputes SET absorbed_refund_ref = sqlc.arg(refund_ref)::text,
    reversal_payment_id = COALESCE(reversal_payment_id, sqlc.narg(reversal_payment_id)::uuid), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND absorbed_refund_ref IS NULL;

-- name: DisputeRefundAbsorbed :one
-- Whether a case already took this provider refund as its own.
SELECT EXISTS (
    SELECT 1 FROM billing.disputes
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(payment_id)::uuid AND absorbed_refund_ref = sqlc.arg(refund_ref)::text
)::boolean;

-- name: ListWaitingDisputeResponses :many
-- Every response not yet finished, across merchants: a wake queues them. A
-- chargeback's, and an actionable fraud warning's still to be answered.
SELECT merchant_id, id FROM billing.disputes
WHERE responded_at IS NULL AND (kind = 'chargeback' OR response IN ('pending', 'refunded', 'nothing_to_refund'));

-- name: MerchantHasWaitingDisputeResponses :one
SELECT EXISTS (
    SELECT 1 FROM billing.disputes WHERE merchant_id = sqlc.arg(merchant_id)::uuid
      AND responded_at IS NULL AND (kind = 'chargeback' OR response IN ('pending', 'refunded', 'nothing_to_refund'))
)::boolean;

-- name: ListOpenThresholdIncidents :many
-- The PSP's open dispute threshold incidents' subjects, past "threshold:": a
-- past month's is finalized.
SELECT substr(subject, 11)::text AS subject FROM billing.incidents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND type = 'disputes.review' AND psp_id = sqlc.arg(psp_id)::uuid
  AND left(subject, 10) = 'threshold:' AND state = 'open'
ORDER BY subject;

-- name: UpdateDispute :one
-- What a later report of a case says; the recorder decides each transition.
UPDATE billing.disputes SET
    kind = sqlc.arg(kind)::text,
    network = sqlc.arg(network)::text,
    reason = sqlc.arg(reason)::text,
    reason_code = sqlc.narg(reason_code)::text,
    provider_reason = sqlc.narg(provider_reason)::text,
    amount = sqlc.narg(amount)::bigint,
    currency = sqlc.narg(currency)::text,
    status = sqlc.arg(status)::text,
    chargeback_at = sqlc.narg(chargeback_at)::timestamptz,
    closed_at = sqlc.narg(closed_at)::timestamptz,
    reversal_payment_id = sqlc.narg(reversal_payment_id)::uuid,
    recovery_payment_id = sqlc.narg(recovery_payment_id)::uuid,
    observed_via = sqlc.arg(observed_via)::text,
    sync_status = COALESCE(NULLIF(sqlc.arg(sync_status)::text, ''), sync_status),
    sync_checked_at = COALESCE(sqlc.narg(sync_checked_at)::timestamptz, sync_checked_at),
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
RETURNING *;

-- name: GetDispute :one
SELECT * FROM billing.disputes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: ListDisputes :many
-- One page of the merchant's disputes, newest first, after a (disputed_at, id)
-- cursor; every filter is optional and a text filter matches any of its values.
SELECT d.*
FROM billing.disputes d
WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(kinds)::text[] IS NULL OR d.kind = ANY(sqlc.narg(kinds)::text[]))
  AND (sqlc.narg(statuses)::text[] IS NULL OR d.status = ANY(sqlc.narg(statuses)::text[]))
  AND (sqlc.narg(reasons)::text[] IS NULL OR d.reason = ANY(sqlc.narg(reasons)::text[]))
  AND (sqlc.narg(networks)::text[] IS NULL OR d.network = ANY(sqlc.narg(networks)::text[]))
  AND (sqlc.narg(psp_id)::uuid IS NULL OR d.psp_id = sqlc.narg(psp_id)::uuid)
  AND (sqlc.narg(customer_id)::uuid IS NULL OR d.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(payment_id)::uuid IS NULL OR d.payment_id = sqlc.narg(payment_id)::uuid)
  AND (sqlc.narg(since)::timestamptz IS NULL OR d.disputed_at >= sqlc.narg(since)::timestamptz)
  AND (sqlc.narg(until)::timestamptz IS NULL OR d.disputed_at < sqlc.narg(until)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (d.disputed_at, d.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY d.disputed_at DESC, d.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: InsertFraudWarning :one
-- An issuer's fraud warning the rail reports for the first time; a later
-- report of it inserts nothing and reads it with GetDisputeForUpdate.
INSERT INTO billing.disputes (
    merchant_id, psp_id, rail, provider_ref, customer_id, payment_id, kind, network, reason, provider_reason,
    amount, currency, status, disputed_at, observed_via, actionable, response, sync_status, sync_checked_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(rail)::text, sqlc.arg(provider_ref)::text,
    sqlc.arg(customer_id)::uuid, sqlc.arg(payment_id)::uuid, 'fraud_warning', sqlc.arg(network)::text, 'fraud',
    sqlc.narg(provider_reason)::text, sqlc.arg(amount)::bigint, sqlc.arg(currency)::text, 'unreported',
    sqlc.arg(disputed_at)::timestamptz, 'notice', sqlc.arg(actionable)::boolean, sqlc.arg(response)::text,
    'verified', sqlc.narg(sync_checked_at)::timestamptz
)
ON CONFLICT (merchant_id, psp_id, provider_ref) DO NOTHING
RETURNING *;

-- name: NoteFraudWarningActionable :one
-- A warning stays actionable only while every report of it says so; one no
-- longer actionable before it was answered is recorded only.
UPDATE billing.disputes SET actionable = actionable AND sqlc.arg(actionable)::boolean,
    response = CASE WHEN response = 'pending' AND NOT sqlc.arg(actionable)::boolean THEN 'recorded' ELSE response END,
    sync_status = 'verified',
    sync_checked_at = COALESCE(sqlc.narg(sync_checked_at)::timestamptz, sync_checked_at),
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'fraud_warning'
RETURNING *;

-- name: DecideFraudWarning :execrows
-- What OpenRails does about a pending warning, decided once.
UPDATE billing.disputes SET response = sqlc.arg(response)::text, reversal_payment_id = sqlc.narg(reversal_payment_id)::uuid,
    responded_at = CASE WHEN sqlc.arg(response)::text = 'disputed' THEN sqlc.arg(now)::timestamptz END, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'fraud_warning' AND response = 'pending';

-- name: MarkFraudWarningEnded :exec
UPDATE billing.disputes SET ended_at = sqlc.arg(ended_at)::timestamptz, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'fraud_warning' AND ended_at IS NULL;

-- name: ListNetworkActivity :many
-- What the dispute monitor counts in [from_at, to_at), per card PSP, card
-- brand (a case's network), currency and UTC day, read from the records:
-- settled card sales, chargebacks when they became one (fraud ones apart)
-- and fraud warnings when reported. Each part reads its own time index.
SELECT x.psp_id::uuid AS psp_id, x.brand::text AS brand, x.currency::text AS currency,
       date_trunc('day', x.at, 'UTC')::timestamptz AS day_at,
       sum(x.sales)::bigint AS sales, sum(x.sales_amount)::bigint AS sales_amount, sum(x.chargebacks)::bigint AS chargebacks,
       sum(x.fraud_chargebacks)::bigint AS fraud_chargebacks, sum(x.fraud_chargeback_amount)::bigint AS fraud_chargeback_amount,
       sum(x.fraud_warnings)::bigint AS fraud_warnings
FROM (
    SELECT p.psp_id, COALESCE(p.card_brand, '') AS brand, p.currency, p.occurred_at AS at,
           1 AS sales, p.amount AS sales_amount, 0 AS chargebacks, 0 AS fraud_chargebacks, 0::bigint AS fraud_chargeback_amount, 0 AS fraud_warnings
    FROM billing.payments p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND p.occurred_at >= sqlc.arg(from_at)::timestamptz AND p.occurred_at < sqlc.arg(to_at)::timestamptz
      AND p.psp_id IS NOT NULL AND (sqlc.narg(psp_id)::uuid IS NULL OR p.psp_id = sqlc.narg(psp_id)::uuid)
      AND p.channel = 'rail' AND p.rail IN ('nmi', 'stripe', 'ccbill') AND p.deleted_at IS NULL
      AND p.reversal_kind IS NULL AND p.amount > 0
    UNION ALL
    SELECT d.psp_id, d.network, COALESCE(d.currency, ''), d.chargeback_at,
           0, 0::bigint, 1, CASE WHEN d.reason IN ('fraud', 'unrecognized') THEN 1 ELSE 0 END,
           CASE WHEN d.reason IN ('fraud', 'unrecognized') THEN COALESCE(d.amount, 0) ELSE 0 END, 0
    FROM billing.disputes d
    WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid
      AND d.chargeback_at >= sqlc.arg(from_at)::timestamptz AND d.chargeback_at < sqlc.arg(to_at)::timestamptz
      AND (sqlc.narg(psp_id)::uuid IS NULL OR d.psp_id = sqlc.narg(psp_id)::uuid)
    UNION ALL
    SELECT d.psp_id, d.network, COALESCE(d.currency, ''), d.disputed_at, 0, 0::bigint, 0, 0, 0::bigint, 1
    FROM billing.disputes d
    WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid AND d.kind = 'fraud_warning'
      AND d.disputed_at >= sqlc.arg(from_at)::timestamptz AND d.disputed_at < sqlc.arg(to_at)::timestamptz
      AND (sqlc.narg(psp_id)::uuid IS NULL OR d.psp_id = sqlc.narg(psp_id)::uuid)
) x
GROUP BY 1, 2, 3, 4
ORDER BY 1, 4, 2, 3;

-- name: ListPSPsWithDisputes :many
-- The PSPs whose rail has reported a dispute: a PSP whose processor never
-- reports chargebacks has none. A fraud warning is no dispute.
SELECT p.id FROM billing.psps p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND EXISTS (SELECT 1 FROM billing.disputes d WHERE d.merchant_id = p.merchant_id AND d.psp_id = p.id AND d.kind <> 'fraud_warning');

-- name: MarkPaymentMethodDisputed :execrows
-- A card charged back is never charged again.
UPDATE billing.payment_methods SET status = 'disputed', updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'active';

-- name: CountCustomerChargebacks :one
SELECT count(*)::bigint FROM billing.disputes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND kind = 'chargeback';

-- name: ListLiveSubscriptionsOnCard :many
-- The customer's live subscriptions that charge one card.
SELECT s.id, s.collection_policy FROM billing.subscriptions s
LEFT JOIN billing.customers cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.card_subscription
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid AND s.deleted_at IS NULL
  AND s.status IN ('active', 'past_due')
  AND COALESCE(s.payment_method_id, cu.default_payment_method_id) = sqlc.arg(payment_method_id)::uuid
ORDER BY s.id;

-- name: ListCustomerCardsByRailCustomerRef :many
-- The customer's saved cards a provider vault holds: an NMI schedule's sale
-- names its vault, and one card in it is the card charged.
SELECT id FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND rail_customer_ref = sqlc.arg(rail_customer_ref)::text
LIMIT 2;

-- name: AttachDisputePayment :one
-- An operator identifies the charge an unmatched case disputes, once.
UPDATE billing.disputes SET
    payment_id = sqlc.arg(payment_id)::uuid,
    customer_id = sqlc.arg(customer_id)::uuid,
    amount = sqlc.arg(amount)::bigint,
    currency = sqlc.arg(currency)::text,
    network = sqlc.arg(network)::text,
    reason = sqlc.arg(reason)::text,
    responded_at = NULL,
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND payment_id IS NULL
RETURNING *;

-- name: MarkDisputeUnverified :execrows
-- Flags a stored dispute as dirty so the next provider read re-pulls its
-- state from the PSP.
UPDATE billing.disputes
SET sync_status = 'unverified',
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND sync_status <> 'unverified';

-- name: MarkDisputeVerified :execrows
-- Records that a provider read confirmed this dispute at its PSP.
UPDATE billing.disputes
SET sync_status = 'verified',
    sync_checked_at = sqlc.arg(checked_at)::timestamptz,
    updated_at = sqlc.arg(checked_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: MarkDisputeUnconfirmed :execrows
-- Records that a provider read ran for this dispute but the provider record
-- was missing, ambiguous, or failed to confirm.
UPDATE billing.disputes
SET sync_status = 'unconfirmed',
    sync_checked_at = sqlc.arg(checked_at)::timestamptz,
    updated_at = sqlc.arg(checked_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: ListUnverifiedDisputes :many
-- Dirty disputes (unverified or unconfirmed) for a merchant's PSP, oldest
-- first, backed by disputes_unverified_idx.
SELECT * FROM billing.disputes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND sync_status <> 'verified'
ORDER BY id ASC
LIMIT sqlc.arg(row_limit)::int;
