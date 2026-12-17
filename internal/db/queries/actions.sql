-- Durable action outbox, always merchant-scoped. Production dispatch is one
-- typed River job per accepted action; batch claims remain only for
-- regression fixtures.

-- Idempotent on (merchant_id, idempotency_key); returns the canonical row. On
-- conflict a pending action with attempts=0 refreshes its schedule and payload;
-- a superseded or expired one revives with attempts reset; anything else
-- (including discarded, succeeded, in_flight, failed_retryable,
-- unknown_needs_verify) is untouched. Frozen operations (tier changes,
-- collections, manual rebills, sales, initial membership) are never refreshed
-- or revived: a same-key race must not replace a frozen commercial decision.
-- An approval approves the terms it saw: a revive, or a refresh that changes
-- the origin, PSP or payload, clears it; a person's cancel (canceled_*) is
-- kept.
-- name: EnqueueAction :one
INSERT INTO billing.actions (
    id, merchant_id, rail, intent_type, subscription_id, payment_id, price_id,
    payment_method_id, customer_id, invoice_id, amount, currency,
    payload, idempotency_key, status, next_attempt_at, origin, origin_reason,
    actor, last_failure_reason, subject, credential, expires_at, psp_id, card_vault_id, destructive_action_id,
    blocked_by, lease_expires_at, created_at,
    failover_group_id, failover_hop, failover_from_action_id
) VALUES (
    COALESCE(sqlc.narg(id)::uuid, uuidv7()), sqlc.arg(merchant_id), sqlc.arg(rail), sqlc.arg(intent_type),
    sqlc.narg(subscription_id), sqlc.narg(payment_id), sqlc.narg(price_id),
    sqlc.narg(payment_method_id)::uuid, sqlc.narg(customer_id)::uuid, sqlc.narg(invoice_id)::uuid,
    sqlc.narg(amount)::bigint, sqlc.narg(currency)::text,
    sqlc.narg(payload), sqlc.arg(idempotency_key), 'pending',
    sqlc.arg(next_attempt_at)::timestamptz, sqlc.arg(origin),
    sqlc.narg(origin_reason), sqlc.narg(actor), sqlc.narg(last_failure_reason), sqlc.narg(subject), sqlc.narg(credential), sqlc.narg(expires_at),
    sqlc.narg(psp_id)::uuid, sqlc.narg(card_vault_id)::uuid, sqlc.narg(destructive_action_id)::uuid,
    sqlc.narg(blocked_by)::uuid,
    clock_timestamp() + make_interval(secs => sqlc.narg(hold_seconds)::float8), clock_timestamp(),
    sqlc.narg(failover_group_id)::uuid, sqlc.arg(failover_hop)::smallint, sqlc.narg(failover_from_action_id)::uuid
)
ON CONFLICT (merchant_id, idempotency_key) DO UPDATE SET
    status = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN 'pending'
        ELSE billing.actions.status
    END,
    next_attempt_at = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN EXCLUDED.next_attempt_at
        ELSE billing.actions.next_attempt_at
    END,
    payload = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN EXCLUDED.payload
        ELSE billing.actions.payload
    END,
    psp_id = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN EXCLUDED.psp_id
        ELSE billing.actions.psp_id
    END,
    origin = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN EXCLUDED.origin
        ELSE billing.actions.origin
    END,
    origin_reason = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN EXCLUDED.origin_reason
        ELSE billing.actions.origin_reason
    END,
    destructive_action_id = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND billing.actions.status IN ('superseded', 'expired') THEN EXCLUDED.destructive_action_id
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND billing.actions.status = 'pending' AND billing.actions.attempts = 0 THEN
            CASE WHEN (EXCLUDED.origin, EXCLUDED.psp_id, EXCLUDED.payload) IS DISTINCT FROM (billing.actions.origin, billing.actions.psp_id, billing.actions.payload)
                 THEN EXCLUDED.destructive_action_id
                 ELSE COALESCE(EXCLUDED.destructive_action_id, billing.actions.destructive_action_id)
            END
        ELSE billing.actions.destructive_action_id
    END,
    actor = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN EXCLUDED.actor
        ELSE billing.actions.actor
    END,
    subject = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN EXCLUDED.subject
        ELSE billing.actions.subject
    END,
    credential = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN EXCLUDED.credential
        ELSE billing.actions.credential
    END,
    expires_at = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN EXCLUDED.expires_at
        ELSE billing.actions.expires_at
    END,
    blocked_by = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0 AND (EXCLUDED.origin, EXCLUDED.psp_id, EXCLUDED.payload) IS DISTINCT FROM (billing.actions.origin, billing.actions.psp_id, billing.actions.payload))) THEN EXCLUDED.blocked_by
        ELSE billing.actions.blocked_by
    END,
    lease_expires_at = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN COALESCE(EXCLUDED.lease_expires_at, billing.actions.lease_expires_at)
        ELSE billing.actions.lease_expires_at
    END,
    attempts = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND billing.actions.status IN ('superseded', 'expired') THEN 0
        ELSE billing.actions.attempts
    END,
    -- A revived action's attempts restart, and with them the sent mark.
    sent_attempt = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND billing.actions.status IN ('superseded', 'expired') THEN NULL
        ELSE billing.actions.sent_attempt
    END,
    last_failure_reason = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0 AND (EXCLUDED.origin, EXCLUDED.psp_id, EXCLUDED.payload) IS DISTINCT FROM (billing.actions.origin, billing.actions.psp_id, billing.actions.payload))) THEN EXCLUDED.last_failure_reason
        ELSE billing.actions.last_failure_reason
    END,
    approved_at = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0 AND (EXCLUDED.origin, EXCLUDED.psp_id, EXCLUDED.payload) IS DISTINCT FROM (billing.actions.origin, billing.actions.psp_id, billing.actions.payload))) THEN NULL
        ELSE billing.actions.approved_at
    END,
    approved_by = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0 AND (EXCLUDED.origin, EXCLUDED.psp_id, EXCLUDED.payload) IS DISTINCT FROM (billing.actions.origin, billing.actions.psp_id, billing.actions.payload))) THEN NULL
        ELSE billing.actions.approved_by
    END,
    approval_reason = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0 AND (EXCLUDED.origin, EXCLUDED.psp_id, EXCLUDED.payload) IS DISTINCT FROM (billing.actions.origin, billing.actions.psp_id, billing.actions.payload))) THEN NULL
        ELSE billing.actions.approval_reason
    END,
    updated_at = CASE
        WHEN billing.actions.intent_type NOT IN ('tier_change', 'invoice_collection', 'manual_rebill', 'card_sale', 'initial_membership', 'subscription_collection') AND (billing.actions.status IN ('superseded', 'expired') OR (billing.actions.status = 'pending' AND billing.actions.attempts = 0)) THEN now()
        ELSE billing.actions.updated_at
    END
RETURNING *;

-- Claims one intent by id. claim names who asks: 'first' is the producer that
-- just enqueued it and takes only its first attempt; 'due' is its scheduled
-- wake, once the next attempt and any producer hold are due, so a second wake
-- never retries early; 'now' is an explicit retry by the operation's owner or
-- an operator, whatever its backoff. All honor the relevance window, however
-- often the operation was tried before; anything not claimable is left to the
-- scheduled executor, which expires it past its window. An in_flight row is
-- never claimed again: a lapsed claim is recovered to unknown_needs_verify and
-- read back first. A wake never claims an operation blocked on a cause: its
-- release does; an explicit retry clears the block and the gates decide again.
-- name: ClaimActionByID :one
UPDATE billing.actions pi
SET status = 'in_flight',
    lease_expires_at = now() + make_interval(secs => sqlc.arg(lease_seconds)::float8),
    attempts = pi.attempts + 1,
    claim_token = pi.claim_token + 1,
    blocked_by = NULL,
    updated_at = now()
WHERE pi.merchant_id = sqlc.arg(merchant_id)::uuid AND pi.id = sqlc.arg(id)
  AND pi.status IN ('pending', 'failed_retryable')
  AND (pi.expires_at IS NULL OR pi.expires_at > sqlc.arg(now)::timestamptz)
  AND (pi.dispatch_at IS NULL OR pi.dispatch_at <= now())
  AND CASE sqlc.arg(claim)::text
        WHEN 'first' THEN pi.status = 'pending' AND pi.attempts = 0
        WHEN 'due' THEN pi.next_attempt_at <= sqlc.arg(now)::timestamptz AND pi.blocked_by IS NULL
             AND (pi.lease_expires_at IS NULL OR pi.lease_expires_at <= now())
        WHEN 'now' THEN true
        ELSE false
      END
RETURNING pi.*;

-- Claims ONE unknown operation for its verifier or an operator's
-- resolution. Status and attempts are unchanged; the lease excludes a
-- concurrent verifier or resolver, and the new claim token fences out an
-- earlier one.
-- name: ClaimUnknownActionByID :one
UPDATE billing.actions
SET lease_expires_at = now() + make_interval(secs => sqlc.arg(lease_seconds)::float8),
    claim_token = claim_token + 1,
    updated_at = now()
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)
  AND status = 'unknown_needs_verify'
  AND (dispatch_at IS NULL OR dispatch_at <= now())
  AND (lease_expires_at IS NULL OR lease_expires_at <= now())
RETURNING *;

-- Releases a resolver lease after rejected evidence, leaving the operation
-- exactly as it was.
-- name: ReleaseUnknownActionClaim :one
UPDATE billing.actions
SET lease_expires_at = NULL,
    updated_at = now()
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id) AND status = 'unknown_needs_verify'
  AND claim_token = sqlc.arg(claim_token)::int
  AND lease_expires_at IS NOT NULL
RETURNING next_attempt_at;

-- Renews a live claim while its handler runs: the executor beats every lease/4,
-- so lease_expires_at measures silence from a dead executor, not provider
-- latency. A lapsed lease is never renewed (another executor may hold the row);
-- only the claim's own token renews. 0 rows = lost.
-- name: RenewActionClaim :execrows
UPDATE billing.actions
SET lease_expires_at = now() + make_interval(secs => sqlc.arg(lease_seconds)::float8),
    updated_at = now()
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)
  AND status = sqlc.arg(status)::text
  AND claim_token = sqlc.arg(claim_token)::int
  AND lease_expires_at IS NOT NULL
  AND lease_expires_at > now();

-- Outcome transitions; each releases the lease. Only the claim whose token
-- the row still carries writes one: a lapsed claim's answer is kept beside
-- the row instead (RecordActionFencedOutcome).
-- name: MarkActionSucceeded :execrows
UPDATE billing.actions
SET status = 'succeeded',
    executed_at = sqlc.arg(now)::timestamptz,
    result_evidence = CASE
        WHEN result_evidence ?| ARRAY['qualified_receipt', 'account_requalifications']
        THEN COALESCE(sqlc.narg(result_evidence)::jsonb, '{}'::jsonb)
          || CASE WHEN result_evidence ? 'qualified_receipt'
                  THEN jsonb_build_object('qualified_receipt', result_evidence->'qualified_receipt') ELSE '{}'::jsonb END
          || CASE WHEN result_evidence ? 'account_requalifications'
                  THEN jsonb_build_object('account_requalifications', result_evidence->'account_requalifications') ELSE '{}'::jsonb END
        ELSE sqlc.narg(result_evidence)::jsonb
    END,
    last_failure_reason = NULL,
    lease_expires_at = NULL,
    updated_at = now()
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id) AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int
  AND intent_type NOT IN ('invoice_collection','manual_rebill','card_sale','initial_membership','method_delete','subscription_collection')
  AND NOT (intent_type = 'tier_change' AND rail <> 'solana');

-- name: MarkActionFailedRetryable :execrows
UPDATE billing.actions
SET status = 'failed_retryable',
    next_attempt_at = sqlc.arg(next_attempt_at)::timestamptz,
    last_failure_reason = sqlc.arg(reason),
    lease_expires_at = NULL,
    updated_at = now()
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id) AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int
  AND NOT (intent_type IN ('invoice_collection','subscription_collection') AND rail <> 'stripe' AND coalesce(result_evidence, '{}'::jsonb) ? 'submitted_at'
           AND NOT (intent_type = 'subscription_collection' AND coalesce(result_evidence, '{}'::jsonb) ? 'resend_armed'))
  AND NOT (intent_type = 'card_sale' AND rail <> 'stripe' AND coalesce(result_evidence, '{}'::jsonb) ? 'sale_submitted')
  AND NOT (intent_type = 'initial_membership' AND rail <> 'stripe' AND coalesce(result_evidence, '{}'::jsonb) ? 'initial_submitted');

-- Ambiguous outcome (or a verify that stayed inconclusive): park for the
-- verifier, scheduled at next_attempt_at.
-- name: MarkActionUnknown :execrows
UPDATE billing.actions
SET status = 'unknown_needs_verify',
    result_evidence = COALESCE(result_evidence, '{}'::jsonb) || COALESCE(sqlc.narg(result_evidence)::jsonb, '{}'::jsonb)
      || CASE WHEN result_evidence ? 'initial_submitted' THEN jsonb_build_object('initial_submitted',result_evidence->'initial_submitted') ELSE '{}'::jsonb END,
    next_attempt_at = sqlc.arg(next_attempt_at)::timestamptz,
    last_failure_reason = sqlc.arg(reason),
    lease_expires_at = NULL,
    updated_at = now()
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id) AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int;

-- name: MarkActionFailedTerminal :execrows
UPDATE billing.actions
SET status = 'failed_terminal',
    last_failure_reason = sqlc.arg(reason),
    result_evidence = CASE
        WHEN result_evidence ?| ARRAY['qualified_receipt', 'account_requalifications']
        THEN COALESCE(sqlc.narg(result_evidence)::jsonb, '{}'::jsonb)
          || CASE WHEN result_evidence ? 'qualified_receipt'
                  THEN jsonb_build_object('qualified_receipt', result_evidence->'qualified_receipt') ELSE '{}'::jsonb END
          || CASE WHEN result_evidence ? 'account_requalifications'
                  THEN jsonb_build_object('account_requalifications', result_evidence->'account_requalifications') ELSE '{}'::jsonb END
        ELSE sqlc.narg(result_evidence)::jsonb
    END,
    lease_expires_at = NULL,
    updated_at = now()
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id) AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int
  AND intent_type NOT IN ('invoice_collection','manual_rebill','card_sale','initial_membership','method_delete','subscription_collection')
  AND NOT (intent_type = 'tier_change' AND rail <> 'solana');

-- Park: the attempt was deliberately NOT made (mode gate, kill switch,
-- unconfigured client). The intent goes back to pending with the reason
-- recorded and the claim's attempts bump undone — a park is not a failure and
-- must not escalate backoff — and the breaker's sent mark cleared, or the
-- next claim of the same attempt would count as sent.
-- name: ParkAction :execrows
UPDATE billing.actions
SET status = 'pending',
    sent_attempt = NULL,
	result_evidence = CASE WHEN sqlc.narg(recovery_evidence)::jsonb IS NULL THEN result_evidence
	  ELSE COALESCE(result_evidence, '{}'::jsonb) || sqlc.narg(recovery_evidence)::jsonb END,
    attempts = GREATEST(attempts - 1, 0),
    next_attempt_at = sqlc.arg(next_attempt_at)::timestamptz,
    last_failure_reason = sqlc.arg(reason),
    lease_expires_at = NULL,
    updated_at = now()
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id) AND status = 'in_flight'
  AND claim_token = sqlc.arg(claim_token)::int
  AND NOT (intent_type IN ('invoice_collection','subscription_collection') AND coalesce(result_evidence, '{}'::jsonb) ? 'submitted_at')
  -- A stale no-send result must not undo another executor's payment fence.
  AND (intent_type <> 'card_sale' OR NOT (COALESCE(result_evidence, '{}'::jsonb) ? 'sale_submitted'))
  AND (intent_type <> 'initial_membership' OR NOT (COALESCE(result_evidence, '{}'::jsonb) ? 'initial_submitted'));

-- Block: a holding incident holds the operation (internal/holds). It waits
-- pending with the incident named and no next attempt of its own until the
-- incident closes. From in_flight with no attempt made it is a park (the
-- claim's attempt undone, the sent mark cleared); attempted, a failure whose
-- cause outlasts a retry (its attempt counts); from unknown_needs_verify, a
-- readback that proved nothing was sent. A submitted payment never blocks:
-- it stays where it is.
-- name: BlockAction :execrows
UPDATE billing.actions
SET status = 'pending',
    blocked_by = sqlc.arg(incident_id)::uuid,
    sent_attempt = NULL,
    result_evidence = CASE WHEN sqlc.narg(recovery_evidence)::jsonb IS NULL THEN result_evidence
      ELSE COALESCE(result_evidence, '{}'::jsonb) || sqlc.narg(recovery_evidence)::jsonb END,
    attempts = CASE WHEN status = 'in_flight' AND NOT sqlc.arg(attempted)::boolean THEN GREATEST(attempts - 1, 0) ELSE attempts END,
    last_failure_reason = sqlc.arg(reason)::text,
    lease_expires_at = NULL,
    updated_at = now()
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id) AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int
  AND NOT (intent_type IN ('invoice_collection','subscription_collection') AND coalesce(result_evidence, '{}'::jsonb) ? 'submitted_at')
  AND (intent_type <> 'card_sale' OR NOT (COALESCE(result_evidence, '{}'::jsonb) ? 'sale_submitted'))
  AND (intent_type <> 'initial_membership' OR NOT (COALESCE(result_evidence, '{}'::jsonb) ? 'initial_submitted'));

-- name: MarkActionSuperseded :execrows
UPDATE billing.actions
SET status = 'superseded',
    last_failure_reason = sqlc.arg(reason),
    blocked_by = NULL,
    lease_expires_at = NULL,
    updated_at = now()
WHERE billing.actions.merchant_id = sqlc.arg(merchant_id)::uuid
  AND billing.actions.id = sqlc.arg(id)::uuid
  AND billing.actions.status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify')
  AND billing.actions.claim_token = sqlc.arg(claim_token)::int
  AND NOT (billing.actions.intent_type = 'initial_membership' AND coalesce(billing.actions.result_evidence, '{}'::jsonb) ? 'initial_submitted')
  AND (billing.actions.intent_type <> 'subscription_collection'
       OR (billing.actions.sent_attempt IS NULL
           AND billing.actions.collection_bound_at IS NULL
           AND NOT (coalesce(billing.actions.result_evidence, '{}'::jsonb) ? 'submitted_at')));

-- Keeps the answer of a claim the row no longer carries beside the row's own
-- outcome, never in place of it. No row: the claim still holds.
-- name: RecordActionFencedOutcome :one
UPDATE billing.actions
SET result_evidence = COALESCE(result_evidence, '{}'::jsonb) || jsonb_build_object('fenced_outcomes',
        COALESCE(result_evidence->'fenced_outcomes', '[]'::jsonb) || jsonb_build_array(sqlc.arg(outcome)::jsonb)),
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND claim_token <> sqlc.arg(claim_token)::int
RETURNING status;

-- An operator's cancel: a page of the merchant's live intents its filter
-- names, after the id cursor. The filters combine; a null one is any.
-- name: ListActionsForCancel :many
SELECT * FROM billing.actions
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid
  AND status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify')
  AND (sqlc.narg(ids)::uuid[] IS NULL OR id = ANY(sqlc.narg(ids)::uuid[]))
  AND (sqlc.narg(intent_type)::text IS NULL OR intent_type = sqlc.narg(intent_type)::text)
  AND (sqlc.narg(origin_reason)::text IS NULL OR origin_reason = sqlc.narg(origin_reason)::text)
  AND (sqlc.narg(rail)::text IS NULL OR rail = sqlc.narg(rail)::text)
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- An operator's cancel of intents that are not executing and never reached
-- their provider: pending or failed_retryable, past none of fences (the marks
-- a type writes before its provider call), never a collection: a renewal's,
-- or one bound to an invoice or checkout session. A Solana plan change's
-- transaction is in the wallet from its start: only one proven never to land.
-- name: CancelActions :many
-- canceled_* is the person's cancel, which a revive keeps.
UPDATE billing.actions
SET status = 'superseded',
    last_failure_reason = sqlc.arg(reason)::text,
    canceled_at = now(),
    canceled_by = sqlc.arg(canceled_by)::text,
    cancel_reason = sqlc.arg(cancel_reason)::text,
    blocked_by = NULL,
    lease_expires_at = NULL,
    updated_at = now()
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
  AND status IN ('pending', 'failed_retryable')
  AND NOT (coalesce(result_evidence, '{}'::jsonb) ?| sqlc.arg(fences)::text[])
  AND intent_type NOT IN ('subscription_collection', 'invoice_collection', 'card_sale', 'initial_membership')
  AND billing.actions.collection_bound_at IS NULL
  AND (intent_type <> 'solana_pull' OR NOT (coalesce(result_evidence, '{}'::jsonb) ? 'transaction_id'))
  AND (intent_type <> 'tier_change' OR rail <> 'solana' OR coalesce(result_evidence, '{}'::jsonb) ? 'never_landed')
RETURNING *;

-- name: LockActionCustomers :many
-- Lock renewal customers and both owners of any conversion refunds in id order.
SELECT c.id
FROM billing.customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (c.id IN (
    SELECT s.customer_id FROM billing.subscriptions s
    WHERE s.merchant_id = c.merchant_id AND s.id = ANY(sqlc.narg(renewal_ids)::uuid[])
  ) OR c.id IN (
    SELECT unnest(ARRAY[d.customer_id, r.customer_id])
    FROM billing.actions i
    JOIN billing.payments r ON r.merchant_id = i.merchant_id AND r.refunded_payment_id = i.payment_id
      AND r.id::text = i.payload->>'reservation_id'
    JOIN billing.duplicate_resolutions d ON d.merchant_id = r.merchant_id
      AND d.id = (r.metadata->>'duplicate_resolution_id')::uuid
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.id = ANY(sqlc.arg(ids)::uuid[])
      AND i.intent_type = 'refund' AND r.status = 'pending' AND r.deleted_at IS NULL
  ))
ORDER BY c.id
FOR NO KEY UPDATE;

-- The pending reservations of the refunds a cancel superseded: never sent,
-- what they held is refundable again. It returns those it released.
-- name: ReleaseCanceledRefundReservations :many
UPDATE billing.payments r SET status = 'failed'
FROM billing.actions i
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.id = ANY(sqlc.arg(ids)::uuid[]) AND i.status IN ('superseded', 'discarded')
  AND r.merchant_id = i.merchant_id AND r.refunded_payment_id = i.payment_id
  AND r.id::text = i.payload->>'reservation_id'
  AND r.reversal_kind = 'refund' AND r.status = 'pending' AND r.deleted_at IS NULL
RETURNING r.*;

-- Supersedes every live intent of one type for one subscription (e.g. a
-- resume superseding the pending deferred delete). in_flight rows are left to
-- their executor: its per-type relevance check re-verifies before acting, so
-- a racing supersede is advisory there.
-- name: SupersedeActionsBySubject :execrows
UPDATE billing.actions
SET status = 'superseded',
    last_failure_reason = sqlc.arg(reason),
    blocked_by = NULL,
    updated_at = now()
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND intent_type = sqlc.arg(intent_type)
  AND subscription_id = sqlc.arg(subscription_id)
  AND (status = 'failed_retryable' OR (status = 'pending' AND attempts = 0))
  AND NOT (intent_type='initial_membership' AND coalesce(result_evidence,'{}'::jsonb) ? 'initial_submitted')
  AND intent_type <> 'subscription_collection';

-- Non-terminal intents past the converge engine's stuck thresholds: pending
-- with no failure due before action_cutoff (scheduled ahead or deferred, it
-- waits for its instant), pending parked or failed_retryable created before
-- action_cutoff (each re-park or backoff keeps the next attempt near),
-- in_flight/unknown_needs_verify created before verify_cutoff (a healthy
-- verifier resolves unknowns in minutes). One blocked on a cause is that
-- cause's finding, not stuck.
-- name: ListStuckActions :many
SELECT * FROM billing.actions
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND blocked_by IS NULL AND ( (status = 'pending' AND last_failure_reason IS NULL AND next_attempt_at <= sqlc.arg(action_cutoff)::timestamptz)
   OR ((status = 'failed_retryable' OR status = 'pending' AND last_failure_reason IS NOT NULL) AND created_at <= sqlc.arg(action_cutoff)::timestamptz)
   OR (status IN ('in_flight', 'unknown_needs_verify') AND created_at <= sqlc.arg(verify_cutoff)::timestamptz)
)
  AND NOT EXISTS (
      SELECT 1 FROM billing.incident_items ii
      JOIN billing.incidents i ON i.id = ii.incident_id
      WHERE ii.merchant_id = actions.merchant_id AND ii.type = 'operation.unsettled'
        AND ii.key IN (actions.id::text, 'provider_intent:' || actions.id::text) AND ii.cleared_at IS NULL AND i.subject <> 'stuck'
  )
ORDER BY created_at, id
LIMIT sqlc.arg(row_limit)::int;

-- name: GetAction :one
SELECT * FROM billing.actions WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1;

-- name: CountActions :one
SELECT count(*) FROM billing.actions
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(rail)::text IS NULL OR rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(intent_type)::text IS NULL OR intent_type = sqlc.narg(intent_type)::text)
  AND (sqlc.narg(subscription_id)::uuid IS NULL OR subscription_id = sqlc.narg(subscription_id)::uuid);

-- name: ListActions :many
SELECT * FROM billing.actions
WHERE actions.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(rail)::text IS NULL OR rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(intent_type)::text IS NULL OR intent_type = sqlc.narg(intent_type)::text)
  AND (sqlc.narg(subscription_id)::uuid IS NULL OR subscription_id = sqlc.narg(subscription_id)::uuid)
ORDER BY created_at DESC, id
LIMIT sqlc.arg(page_limit)::bigint OFFSET sqlc.arg(page_offset)::bigint;

-- name: MarkActionSent :execrows
-- The breaker admits the in-flight intent's current attempt to the provider
-- once: only the claim that holds it, never a stale executor's, and never a
-- second executor holding the same attempt.
UPDATE billing.actions SET sent_attempt = attempts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'in_flight'
  AND attempts = sqlc.arg(attempt)::int AND claim_token = sqlc.arg(claim_token)::int
  AND lease_expires_at > now() AND sent_attempt IS DISTINCT FROM attempts;


-- name: GetActionByIdempotencyKey :one
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND idempotency_key = sqlc.arg(idempotency_key)::text;

-- The refund operation of a payment that reserved reservation_id.
-- name: GetRefundIntentByReservation :one
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(payment_id)::uuid
  AND intent_type = sqlc.arg(intent_type)::text AND payload->>'reservation_id' = sqlc.arg(reservation_id)::text;

-- The one unresolved tier change or Stripe subscription item mutation that
-- owns a subscription (actions_subscription_id_tier_change_subscription_key).
-- name: GetLiveTierChangeAction :one
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND ((intent_type = 'tier_change' AND rail <> 'solana') OR intent_type IN ('initial_membership', 'stripe_subscription_item'))
  AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: LockActionForCollectionCompletion :one
-- Call after acquiring the domain's customer/invoice locks, matching admission's
-- invoice-before-operation order.
SELECT * FROM billing.actions
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND intent_type IN ('invoice_collection', 'manual_rebill', 'subscription_collection')
FOR UPDATE;

-- name: CompleteActionCollection :execrows
-- The caller owns the row lock and commits this transition with local effects.
UPDATE billing.actions
SET status = sqlc.arg(status)::text,
    result_evidence = sqlc.arg(evidence)::jsonb,
    last_failure_reason = NULLIF(sqlc.arg(reason)::text, ''),
    executed_at = CASE WHEN sqlc.arg(status)::text = 'succeeded' THEN sqlc.arg(now)::timestamptz ELSE executed_at END,
    lease_expires_at = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND intent_type IN ('invoice_collection', 'manual_rebill', 'subscription_collection')
  AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int;

-- name: RetainActionQualifiedEvidence :execrows
-- Custody binds immutable provider facts to the accepted operation. A repeated
-- identical receipt succeeds; a conflicting receipt or terminal row never changes.
UPDATE billing.actions
SET result_evidence = COALESCE(result_evidence, '{}'::jsonb)
        || jsonb_build_object(sqlc.arg(evidence_key)::text, sqlc.arg(receipt)::jsonb),
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid
  AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND intent_type = sqlc.arg(intent_type)::text
  AND payload = sqlc.arg(payload)::jsonb
  AND ((sqlc.arg(evidence_key)::text = 'qualified_receipt' AND (intent_type IN ('invoice_collection','manual_rebill','card_sale','initial_membership', 'subscription_collection') OR (intent_type = 'tier_change' AND rail = 'nmi'))
           AND NOT (COALESCE(result_evidence, '{}'::jsonb) ?| ARRAY['rebill_decline','stripe_recurring_decline','qualified_collection_nonexecution','qualified_initial_refusal']))
       OR (sqlc.arg(evidence_key)::text='qualified_initial_refusal' AND intent_type='initial_membership'
           AND NOT (coalesce(result_evidence,'{}'::jsonb) ? 'qualified_receipt')
           AND ((sqlc.arg(receipt)::jsonb->>'kind'='not_submitted' AND NOT (coalesce(result_evidence,'{}'::jsonb) ? 'initial_submitted'))
             OR (sqlc.arg(receipt)::jsonb->>'kind' IN ('provider_declined','stripe_canceled','not_dispatched') AND result_evidence->>'initial_submitted'='true')
             OR (sqlc.arg(receipt)::jsonb->>'kind'='stripe_unconfirmed' AND rail='stripe' AND result_evidence->>'initial_submitted'='true' AND NOT (coalesce(result_evidence,'{}'::jsonb) ? 'stripe_payment_intent_id'))))
       OR (sqlc.arg(evidence_key)::text='stripe_recurring_decline' AND intent_type IN ('subscription_collection','invoice_collection') AND rail='stripe'
           AND COALESCE(result_evidence->>'submitted_at','') <> ''
           AND sqlc.arg(receipt)::jsonb->>'failure_code'='canceled'
           AND NOT (COALESCE(result_evidence,'{}'::jsonb) ?| ARRAY['qualified_receipt','rebill_decline','qualified_collection_nonexecution']))
       OR (sqlc.arg(evidence_key)::text = 'qualified_collection_nonexecution' AND intent_type IN ('invoice_collection','subscription_collection')
           AND COALESCE(result_evidence->>'submitted_at', '') = sqlc.arg(receipt)::jsonb->>'submitted_at'
           AND NOT (COALESCE(result_evidence, '{}'::jsonb) ? 'qualified_receipt')))
  AND status IN ('in_flight', 'unknown_needs_verify')
  -- A proof of nonexecution seals only while the claim that made it holds.
  AND (sqlc.narg(claim_token)::int IS NULL OR claim_token = sqlc.narg(claim_token)::int)
  AND (NOT (COALESCE(result_evidence, '{}'::jsonb) ? sqlc.arg(evidence_key)::text)
       OR result_evidence->sqlc.arg(evidence_key)::text = sqlc.arg(receipt)::jsonb);

-- name: RetainActionCollectionCandidate :execrows
-- A possible provider reference is a candidate only; it never proves payment.
UPDATE billing.actions
SET result_evidence = COALESCE(result_evidence, '{}'::jsonb)
        || jsonb_build_object('collection_candidate', sqlc.arg(candidate)::jsonb),
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid
  AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND intent_type = sqlc.arg(intent_type)::text
  AND payload = sqlc.arg(payload)::jsonb
  AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int
  AND (NOT (COALESCE(result_evidence, '{}'::jsonb) ? 'collection_candidate')
       OR result_evidence->'collection_candidate' = sqlc.arg(candidate)::jsonb);

-- name: GetUnresolvedManualRebill :one
-- Admission already owns the subscription lock. An unresolved charge retains
-- ownership even when another lifecycle observer has moved its period/status.
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND intent_type = 'manual_rebill'
  AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
ORDER BY created_at, id
LIMIT 1;

-- name: GetLatestManualRebillForPeriod :one
-- Accepted operation ordinals and counted financial declines are distinct: a
-- superseded pre-send attempt must not burn a dunning failure or reuse its key.
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND intent_type = 'manual_rebill'
  AND (payload->'renewal'->>'period_start')::timestamptz = sqlc.arg(period_start)::timestamptz
ORDER BY (payload->>'attempt')::integer DESC, id DESC
LIMIT 1;

-- name: RetainActionRebillPreparation :execrows
UPDATE billing.actions
SET result_evidence = COALESCE(result_evidence, '{}'::jsonb) || jsonb_build_object('rebill_preparation', sqlc.arg(preparation)::jsonb),
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid AND intent_type = 'manual_rebill'
  AND payload = sqlc.arg(payload)::jsonb
  AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int
  AND (NOT (COALESCE(result_evidence, '{}'::jsonb) ? 'rebill_preparation')
       OR result_evidence->'rebill_preparation' = sqlc.arg(preparation)::jsonb);

-- name: ArmActionResend :execrows
-- A submitted Stripe engine payment whose provider read shows no transaction
-- after the settle delay is armed for one gated resend of the same operation,
-- bounded on the database's clock inside Stripe's idempotency retention window.
UPDATE billing.actions
SET result_evidence = COALESCE(result_evidence, '{}'::jsonb) || jsonb_build_object('resend_armed', sqlc.arg(attempt)::int),
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND intent_type IN ('subscription_collection', 'card_sale', 'initial_membership', 'invoice_collection')
  AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int
  AND COALESCE(result_evidence, '{}'::jsonb) ? 'submitted_at'
  AND NULLIF(result_evidence->>'submitted_db_at', '')::timestamptz <= now()
  AND now() < NULLIF(result_evidence->>'submitted_db_at', '')::timestamptz + make_interval(secs => sqlc.arg(window_seconds)::float8)
  AND NOT (COALESCE(result_evidence, '{}'::jsonb) ?| ARRAY[
      'qualified_receipt',
      'rebill_decline',
      'stripe_recurring_decline',
      'qualified_collection_nonexecution',
      'qualified_initial_refusal',
      'stripe_payment_intent_id',
      'declined',
      'not_executed',
      'request_refused',
      'released_unconfirmed'
  ])
  AND COALESCE((result_evidence->>'resend_armed')::int, 0) < sqlc.arg(attempt)::int;

-- Evaluates Stripe's idempotency retention window on the database's clock
-- against the DB-stamped submission fence so replica application clock skew
-- cannot extend replay past key expiry.
-- name: IsActionStripeReplaySafe :one
SELECT COALESCE(
    NULLIF(result_evidence->>'submitted_db_at', '')::timestamptz <= now()
    AND now() < NULLIF(result_evidence->>'submitted_db_at', '')::timestamptz + make_interval(secs => sqlc.arg(window_seconds)::float8),
    false
)::boolean AS replay_safe
FROM billing.actions
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid;

-- name: RetainActionRebillDecline :execrows
UPDATE billing.actions
SET result_evidence = COALESCE(result_evidence, '{}'::jsonb) || jsonb_build_object('rebill_decline', sqlc.arg(decline)::jsonb),
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid AND intent_type IN ('manual_rebill','subscription_collection')
  AND payload = sqlc.arg(payload)::jsonb
  AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int
  AND NOT (COALESCE(result_evidence, '{}'::jsonb) ? 'qualified_receipt')
  AND (NOT (COALESCE(result_evidence, '{}'::jsonb) ? 'rebill_decline')
       OR result_evidence->'rebill_decline' = sqlc.arg(decline)::jsonb);

-- name: ListCompletedManualRebillPaymentCoverage :many
-- Exact accepted operation provenance is decoded in Go. Do not infer an older
-- charge's billing interval from the time its local payment row was recovered.
SELECT sqlc.embed(i), p.id AS covered_payment_id, p.customer_id AS paid_customer_id,
       p.psp_id AS paid_psp_id, p.subscription_id AS paid_subscription_id,
       p.rail AS paid_rail, p.transaction_id AS paid_transaction_id, (SELECT l.price_id FROM billing.invoice_lines l WHERE l.merchant_id=p.merchant_id AND l.invoice_id=p.invoice_id AND l.price_id=i.price_id LIMIT 1) AS paid_price_id,
       p.amount AS paid_amount, p.currency AS paid_currency
FROM billing.payments p
JOIN billing.actions i ON i.merchant_id=p.merchant_id AND i.psp_id=p.psp_id
  AND i.subscription_id=p.subscription_id AND i.intent_type='manual_rebill'
  AND (i.result_evidence->>'transaction_id'=p.transaction_id
       OR i.result_evidence->'qualified_receipt'->'nmi'->>'transaction_id'=p.transaction_id)
WHERE p.merchant_id=sqlc.arg(merchant_id)::uuid
  AND p.subscription_id=sqlc.arg(subscription_id)::uuid
  AND p.psp_id=sqlc.arg(psp_id)::uuid
  AND p.reversal_kind IS NULL AND p.deleted_at IS NULL;

-- name: HasUnattributedPaymentAfterRebillBoundary :one
-- Existing provider-observed payments have no immutable accepted interval.
-- Retain their conservative timestamp refusal separately, widened by 24h to
-- catch same-day NMI batch timestamps earlier than period_start while
-- excluding payments already settled on an earlier period.
SELECT EXISTS (
 SELECT 1 FROM billing.payments p
 JOIN billing.subscriptions s ON s.merchant_id=p.merchant_id AND s.id=p.subscription_id
 WHERE p.merchant_id=sqlc.arg(merchant_id)::uuid
   AND p.subscription_id=sqlc.arg(subscription_id)::uuid
   AND p.psp_id=sqlc.arg(psp_id)::uuid
   AND p.reversal_kind IS NULL AND p.deleted_at IS NULL
   AND p.occurred_at>=sqlc.arg(period_start)::timestamptz - interval '24 hours'
   AND (s.current_period_starts_at IS NULL OR p.occurred_at > s.current_period_starts_at)
   AND NOT EXISTS (
     SELECT 1 FROM billing.invoices inv
     WHERE inv.merchant_id=p.merchant_id AND inv.id=p.invoice_id
       AND inv.period_starts_at < sqlc.arg(period_start)::timestamptz
   )
   AND NOT EXISTS (
     SELECT 1 FROM billing.actions i
     WHERE i.merchant_id=p.merchant_id AND i.psp_id=p.psp_id
       AND i.subscription_id=p.subscription_id AND i.intent_type='manual_rebill'
       AND (i.result_evidence->>'transaction_id'=p.transaction_id
            OR i.result_evidence->'qualified_receipt'->'nmi'->>'transaction_id'=p.transaction_id)
   )
)::bool;

-- Resume undoes only the current provider target's unsent cancellation. A
-- previous binding may retain an independent historical deletion obligation.
-- name: SupersedePendingNMIDelete :execrows
UPDATE billing.actions
SET status='superseded', last_failure_reason=sqlc.arg(reason), blocked_by=NULL, updated_at=now()
WHERE merchant_id=sqlc.arg(merchant_id)::uuid
  AND (idempotency_key=sqlc.arg(idempotency_key)::text
       OR idempotency_key=sqlc.arg(idempotency_key)::text || ':action:' || destructive_action_id::text)
  AND intent_type='provider_cancel' AND rail='nmi'
  AND (status='failed_retryable' OR (status='pending' AND attempts=0));

-- A pending quote remains owned after a charge decline: provider preparation
-- may already have changed its recurring amount. A quote of a pending change
-- owns it while it is pending; applied or canceled changes do not lock later
-- ones. Call under the subscription lock.
-- name: ListRebillTermOwners :many
SELECT i.*
FROM billing.actions i
JOIN billing.subscriptions s ON s.id=i.subscription_id AND s.merchant_id=i.merchant_id
WHERE i.merchant_id=sqlc.arg(merchant_id)::uuid
  AND i.subscription_id=sqlc.arg(subscription_id)::uuid
  AND s.deleted_at IS NULL
  AND i.intent_type='manual_rebill'
  AND (
    i.status IN ('pending','in_flight','unknown_needs_verify','failed_retryable')
    OR (i.payload->'renewal'->>'scheduled_change_at')::timestamptz = s.pending_at
  );

-- The subscription/domain lock precedes the operation lock, as at admission.
-- name: LockActionForTierCompletion :one
SELECT * FROM billing.actions
WHERE id=sqlc.arg(id)::uuid AND merchant_id=sqlc.arg(merchant_id)::uuid
  AND intent_type = 'tier_change' AND rail <> 'solana'
FOR UPDATE;

-- name: CompleteTierChangeOutcome :execrows
UPDATE billing.actions
SET status=sqlc.arg(status)::text,
    result_evidence=sqlc.arg(evidence)::jsonb,
    last_failure_reason=CASE WHEN sqlc.arg(status)::text='succeeded' THEN NULL ELSE sqlc.narg(reason)::text END,
    executed_at=CASE WHEN sqlc.arg(status)::text='succeeded' THEN sqlc.arg(now)::timestamptz ELSE executed_at END,
    lease_expires_at=NULL, updated_at=sqlc.arg(now)::timestamptz
WHERE id=sqlc.arg(id)::uuid AND merchant_id=sqlc.arg(merchant_id)::uuid
  AND intent_type = 'tier_change' AND rail <> 'solana'
  AND status IN ('in_flight','unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int;

-- name: LockActionForSaleCompletion :one
SELECT * FROM billing.actions
WHERE id=sqlc.arg(id)::uuid AND merchant_id=sqlc.arg(merchant_id)::uuid AND intent_type='card_sale'
FOR UPDATE;

-- name: CompleteSaleOutcome :execrows
UPDATE billing.actions
SET status=sqlc.arg(status)::text, result_evidence=sqlc.arg(evidence)::jsonb,
    last_failure_reason=sqlc.narg(reason)::text, executed_at=sqlc.arg(now)::timestamptz,
    lease_expires_at=NULL, updated_at=sqlc.arg(now)::timestamptz
WHERE id=sqlc.arg(id)::uuid AND merchant_id=sqlc.arg(merchant_id)::uuid
  AND intent_type='card_sale' AND status IN ('in_flight','unknown_needs_verify')
  AND claim_token=sqlc.arg(claim_token)::int;

-- name: ListRetainedSalesForArchive :many
SELECT * FROM billing.actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND intent_type='card_sale'
  AND (sqlc.narg(after_id)::uuid IS NULL OR id>sqlc.narg(after_id)::uuid)
ORDER BY id LIMIT sqlc.arg(page_size)::int;

-- name: LockActionForInitialEnrollmentCompletion :one
SELECT * FROM billing.actions
WHERE id=sqlc.arg(id)::uuid AND merchant_id=sqlc.arg(merchant_id)::uuid AND intent_type='initial_membership'
FOR UPDATE;

-- name: CompleteInitialEnrollmentOutcome :execrows
UPDATE billing.actions
SET status=sqlc.arg(status)::text, result_evidence=sqlc.arg(evidence)::jsonb,
    last_failure_reason=sqlc.narg(reason)::text, executed_at=sqlc.arg(now)::timestamptz,
    lease_expires_at=NULL, updated_at=sqlc.arg(now)::timestamptz
WHERE id=sqlc.arg(id)::uuid AND merchant_id=sqlc.arg(merchant_id)::uuid
  AND intent_type='initial_membership' AND status IN ('in_flight','unknown_needs_verify')
  AND claim_token=sqlc.arg(claim_token)::int;
-- name: GetUnresolvedSubscriptionCollection :one
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND intent_type = 'subscription_collection'
  AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
ORDER BY created_at, id LIMIT 1;

-- name: GetLatestSubscriptionCollectionForPeriod :one
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND intent_type = 'subscription_collection'
  AND (payload->>'previous_period_end')::timestamptz = sqlc.arg(previous_period_end)::timestamptz
ORDER BY (payload->>'attempt')::integer DESC, id DESC LIMIT 1;

-- name: ListRetainedInitialEnrollmentsForArchive :many
SELECT * FROM billing.actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND intent_type='initial_membership'
  AND (sqlc.narg(after_id)::uuid IS NULL OR id>sqlc.narg(after_id)::uuid)
ORDER BY id LIMIT sqlc.arg(page_size)::int;

-- name: ListRetainedSubscriptionCollectionsForArchive :many
SELECT * FROM billing.actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND intent_type='subscription_collection'
  AND (sqlc.narg(after_id)::uuid IS NULL OR id>sqlc.narg(after_id)::uuid)
ORDER BY id LIMIT sqlc.arg(page_size)::int;

-- name: ListRetainedOperationsForArchive :many
SELECT * FROM billing.actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND intent_type=ANY(sqlc.arg(intent_types)::text[])
  AND (sqlc.narg(after_id)::uuid IS NULL OR id>sqlc.narg(after_id)::uuid)
ORDER BY id LIMIT sqlc.arg(page_size)::int;

-- Past its relevance window a pending or retrying operation expires, however
-- often a park, a block or a failure put it back; the submission marks below
-- keep one that may have reached its provider.
-- name: ExpireActionByID :execrows
UPDATE billing.actions pi
SET status = 'expired',
    last_failure_reason = 'relevance window elapsed before execution',
    blocked_by = NULL,
    lease_expires_at = NULL,
    updated_at = now()
WHERE pi.id = sqlc.arg(id)::uuid AND pi.merchant_id = sqlc.arg(merchant_id)::uuid AND pi.status IN ('pending', 'failed_retryable')
  AND NOT (pi.intent_type IN ('invoice_collection','subscription_collection') AND coalesce(pi.result_evidence, '{}'::jsonb) ? 'submitted_at')
  AND NOT (pi.intent_type = 'card_sale' AND coalesce(pi.result_evidence, '{}'::jsonb) ? 'sale_submitted')
  AND NOT (pi.intent_type='initial_membership' AND coalesce(pi.result_evidence,'{}'::jsonb) ? 'initial_submitted')
  AND pi.expires_at IS NOT NULL
  AND pi.expires_at <= sqlc.arg(now)::timestamptz;

-- A lapsed claim's token retires with it: its executor writes nothing more.
-- name: RecoverAbandonedActionByID :execrows
UPDATE billing.actions
SET status = 'unknown_needs_verify', lease_expires_at = NULL, next_attempt_at = sqlc.arg(now)::timestamptz,
    claim_token = claim_token + 1,
    last_failure_reason = 'executor lease expired; verify before retry', updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'in_flight' AND (lease_expires_at IS NULL OR lease_expires_at <= now());

-- A qualified provider notification may advance a readback, never a write or
-- another executor's live lease. Admission and retry authorization are untouched.
-- name: AdvanceActionVerification :execrows
UPDATE billing.actions
SET next_attempt_at = LEAST(next_attempt_at, sqlc.arg(now)::timestamptz), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'unknown_needs_verify';

-- Succeeded-intent slimming (PruneSucceeded). Qualified receipts and
-- collections keep their payload and evidence.
-- name: PruneSucceededActionPayload :exec
UPDATE billing.actions
SET payload = CASE WHEN result_evidence ? 'qualified_receipt' THEN payload ELSE NULL END, updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'succeeded'
  AND intent_type <> 'subscription_collection';

-- name: PruneSucceededActionEvidence :exec
UPDATE billing.actions
SET result_evidence = CASE WHEN result_evidence ? 'qualified_receipt'
        THEN COALESCE(sqlc.narg(evidence)::jsonb, '{}'::jsonb) || jsonb_build_object('qualified_receipt', result_evidence -> 'qualified_receipt')
        ELSE sqlc.narg(evidence)::jsonb END,
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'succeeded'
  AND intent_type <> 'subscription_collection';

-- name: PruneSucceededAction :exec
UPDATE billing.actions
SET payload = CASE WHEN result_evidence ? 'qualified_receipt' THEN payload ELSE NULL END,
    result_evidence = CASE WHEN result_evidence ? 'qualified_receipt'
        THEN COALESCE(sqlc.narg(evidence)::jsonb, '{}'::jsonb) || jsonb_build_object('qualified_receipt', result_evidence -> 'qualified_receipt')
        ELSE sqlc.narg(evidence)::jsonb END,
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'succeeded'
  AND intent_type <> 'subscription_collection';

-- name: PruneTerminalActionPayload :exec
UPDATE billing.actions
SET payload = CASE WHEN result_evidence ? 'qualified_receipt' THEN payload ELSE NULL END, updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'failed_terminal'
  AND intent_type <> 'subscription_collection';

-- Only the claim holding the operation writes progress; 0 rows = claim lost.
-- name: RecordActionProgress :execrows
UPDATE billing.actions
SET result_evidence = COALESCE(result_evidence, '{}'::jsonb) || sqlc.arg(progress)::jsonb, updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND status = sqlc.arg(status)::text
  AND status IN ('in_flight', 'unknown_needs_verify')
  AND claim_token = sqlc.arg(claim_token)::int;

-- Write-once under the holding live claim: a present key is never overwritten,
-- and a lapsed or expired claim never writes a pre-send fence. Returns
-- (written, claim_matches) atomically in one statement so callers distinguish
-- idempotent key presence (false, true) from a lost claim (false, false)
-- without an extra round-trip race.
-- name: RecordActionProgressIfAbsent :one
WITH target AS (
    SELECT id, status, claim_token, lease_expires_at, result_evidence
    FROM billing.actions
    WHERE id = sqlc.arg(id)::uuid
      AND merchant_id = sqlc.arg(merchant_id)::uuid
    FOR NO KEY UPDATE
),
updated AS (
    UPDATE billing.actions a
    SET result_evidence = COALESCE(a.result_evidence, '{}'::jsonb)
            || jsonb_build_object(sqlc.arg(key)::text, sqlc.arg(value)::jsonb)
            || CASE
                WHEN sqlc.arg(key)::text = 'submitted_at'
                THEN jsonb_build_object('submitted_db_at', to_jsonb(to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')))
                ELSE '{}'::jsonb
               END,
        updated_at = now()
    FROM target t
    WHERE a.id = t.id
      AND a.merchant_id = sqlc.arg(merchant_id)::uuid
      AND a.status = sqlc.arg(status)::text
      AND a.status IN ('in_flight', 'unknown_needs_verify')
      AND a.claim_token = sqlc.arg(claim_token)::int
      AND a.lease_expires_at > now()
      AND NOT (COALESCE(t.result_evidence, '{}'::jsonb) ? sqlc.arg(key)::text)
      AND (sqlc.arg(key)::text <> 'initial_submitted'
           OR NOT (COALESCE(t.result_evidence, '{}'::jsonb) ? 'qualified_initial_refusal'))
      AND (sqlc.arg(key)::text <> 'sale_submitted'
           OR NOT (COALESCE(t.result_evidence, '{}'::jsonb) ?| ARRAY['not_executed', 'declined', 'request_refused', 'released_unconfirmed']))
    RETURNING a.id
)
SELECT
    EXISTS (SELECT 1 FROM updated)::boolean AS written,
    EXISTS (
        SELECT 1 FROM target t
        WHERE t.status = sqlc.arg(status)::text
          AND t.status IN ('in_flight', 'unknown_needs_verify')
          AND t.claim_token = sqlc.arg(claim_token)::int
          AND t.lease_expires_at > now()
    )::boolean AS claim_matches;

-- Records when a subscription cancellation revoked access while an engine
-- collection was still unresolved; a late charge then refunds instead of keeping.
-- name: MarkSubscriptionCollectionCancelRevoked :execrows
UPDATE billing.actions
SET result_evidence = COALESCE(result_evidence, '{}'::jsonb) || jsonb_build_object('cancel_revoked_access_at', sqlc.arg(revoked_at)::jsonb),
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND intent_type = 'subscription_collection'
  AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
  AND NOT (COALESCE(result_evidence, '{}'::jsonb) ? 'cancel_revoked_access_at');

-- Records that an invoice closed while its card sale awaited customer
-- authentication, so the next verify abandons the challenge immediately.
-- name: MarkActionInvoiceClosed :exec
UPDATE billing.actions
SET result_evidence = COALESCE(result_evidence, '{}'::jsonb) || '{"invoice_closed":"true"}'::jsonb,
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND intent_type IN ('card_sale', 'invoice_collection')
  AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');

-- Takes back a progress marker the claim holding the operation wrote: its
-- send was refused before the wire.
-- name: TakeBackActionProgress :execrows
UPDATE billing.actions
SET result_evidence = result_evidence - sqlc.arg(keys)::text[], updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND status = 'in_flight' AND claim_token = sqlc.arg(claim_token)::int
  AND lease_expires_at > now();

-- The CCBill refunds of a subscription, leading zeros ignored
-- (actions_ccbill_refund_target_idx).
-- name: ListCCBillRefundsOfSubscription :many
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND intent_type = 'refund' AND rail = 'ccbill'
  AND ltrim(payload ->> 'provider_target', '0') = ltrim(sqlc.arg(subscription)::text, '0');

-- The references among refs that name an unresolved operation of the
-- merchant: its own id (a sale, an enrollment, an upgrade) or a renewal's
-- obligation order reference. Its completion books the charge, never a read.
-- name: ListUnresolvedOperationOrders :many
SELECT r.ref::uuid AS ref FROM unnest(sqlc.arg(refs)::uuid[]) AS r(ref)
WHERE EXISTS (
    SELECT 1 FROM billing.actions i
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.id = r.ref
      AND i.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))
   OR EXISTS (
    SELECT 1 FROM billing.payment_collections c
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = r.ref
      AND c.status = 'requires_action')
   OR EXISTS (
    SELECT 1 FROM billing.actions i
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
      AND i.intent_type IN ('subscription_collection', 'manual_rebill')
      AND i.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
      AND i.payload->>'order_reference' = r.ref::text);

-- A price migration push of the subscription ordered before before_id that
-- may be writing its NMI schedule now: claimed, or lapsed and not yet read
-- back. Call under the subscription lock.
-- name: SubscriptionSchedulePushInFlight :one
SELECT EXISTS (
    SELECT 1 FROM billing.actions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
      AND intent_type = 'price_migration_push' AND status IN ('in_flight', 'unknown_needs_verify')
      AND id < sqlc.arg(before_id)::uuid
)::boolean;

-- An NMI delete of the subscription's schedule rail_subscription_id that may
-- have reached NMI: claimed, or lapsed and not yet read back. A resume
-- waits for it. Call under the subscription lock.
-- name: SubscriptionNMIDeleteUnderway :one
SELECT EXISTS (
    SELECT 1 FROM billing.actions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
      AND intent_type = 'provider_cancel' AND rail = 'nmi' AND status IN ('in_flight', 'unknown_needs_verify')
      AND payload->>'rail_subscription_id' = sqlc.arg(rail_subscription_id)::text
)::boolean;

-- A pause or resume of the subscription's NMI schedule ordered before
-- before_id that may be writing its flag now: claimed, or lapsed and not yet
-- read back. A later one waits for it.
-- name: SubscriptionSchedulePauseUnderway :one
SELECT EXISTS (
    SELECT 1 FROM billing.actions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
      AND intent_type = 'nmi_schedule_pause' AND status IN ('in_flight', 'unknown_needs_verify')
      AND id < sqlc.arg(before_id)::uuid
)::boolean;

-- name: ActionClaimHeld :one
SELECT EXISTS (
    SELECT 1 FROM billing.actions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
      AND status = sqlc.arg(status)::text AND claim_token = sqlc.arg(claim_token)::int
      AND lease_expires_at > now() + make_interval(secs => sqlc.arg(hold_seconds)::float8)
);

-- name: ActionDispatchWait :one
-- The later of the release slot and lease on the database's clock.
SELECT GREATEST(EXTRACT(EPOCH FROM GREATEST(lease_expires_at, dispatch_at) - now()), 0)::float8 AS seconds
FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- The current claim clears a prior proven-unsent marker before any new wire
-- call. A crash after this fence is uncertain and must verify before retrying.
-- name: FenceDestructiveProviderSend :execrows
UPDATE billing.actions
SET result_evidence=coalesce(result_evidence,'{}'::jsonb)-'destructive_before_effect',updated_at=sqlc.arg(now)::timestamptz
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid
 AND destructive_action_id=sqlc.arg(destructive_action_id)::uuid
 AND status='in_flight' AND attempts=sqlc.arg(attempts)::int
 AND claim_token=sqlc.arg(claim_token)::int
 AND lease_expires_at>now();

-- The subscription row is locked by cancellation and the pull's pre-submit
-- fence. A signed transaction remains an unresolved charge until reconciled.
-- name: HasSubmittedSolanaPull :one
SELECT EXISTS (
  SELECT 1 FROM billing.actions i
  WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
    AND i.subscription_id = sqlc.arg(subscription_id)::uuid
    AND i.intent_type = 'solana_pull'
    -- Status is not monetary evidence: parked, expired, superseded and even
    -- terminal/succeeded legacy rows can still retain an unresolved send.
    AND i.result_evidence ? 'transaction_id'
    AND (COALESCE(i.result_evidence->>'needs_qualification', 'false') = 'true'
      OR NOT COALESCE(i.result_evidence->>'transaction_id' = i.result_evidence->>'reverted_transaction_id', false))
    AND NOT EXISTS (
      SELECT 1 FROM billing.invoices o
      JOIN billing.payments p ON p.merchant_id=o.merchant_id AND p.invoice_id=o.id
      WHERE o.merchant_id=i.merchant_id AND o.psp_id=i.psp_id
        AND o.source_kind='solana_pull' AND o.source_key=i.id::text
        AND o.collection_owner='engine'
        AND p.psp_id=i.psp_id AND p.subscription_id=i.subscription_id
        AND p.transaction_id=i.result_evidence->>'transaction_id'
        AND p.channel = 'rail' AND p.amount > 0 AND p.deleted_at IS NULL
        AND p.reversal_kind IS NULL
    )
);

-- name: FenceSolanaPullSubmission :execrows
UPDATE billing.actions
SET result_evidence = COALESCE(result_evidence, '{}'::jsonb) || jsonb_build_object('transaction_id', sqlc.arg(signature)::text, 'execution', sqlc.arg(execution)::jsonb),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND intent_type = 'solana_pull' AND status = 'in_flight'
  AND attempts = sqlc.arg(attempts)::int AND claim_token = sqlc.arg(claim_token)::int
  AND lease_expires_at > now();

-- A pull with nothing signed, or whose signed transaction reverted, freezes
-- what it pulls under the subscription lock and its current claim, before
-- anything is signed.
-- name: FreezeSolanaPullAgreement :execrows
UPDATE billing.actions
SET payload = jsonb_set(payload, '{agreement}', sqlc.arg(agreement)::jsonb), updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND intent_type='solana_pull' AND status='in_flight' AND attempts=sqlc.arg(attempts)::int
  AND claim_token=sqlc.arg(claim_token)::int AND lease_expires_at > now()
  AND (NOT (COALESCE(result_evidence, '{}'::jsonb) ? 'transaction_id')
       OR result_evidence->>'transaction_id' = result_evidence->>'reverted_transaction_id');

-- name: ListOverdueProviderOperations :many
-- CROSS-MERCHANT: live operations whose next attempt ended before before (on
-- the business clock) and whose lease and release slot, if any, ended more
-- than lease_grace_seconds ago (on the database clock), oldest first from the
-- (after_at, after_id) cursor: each one's wake should have run it by then.
-- Operations blocked on a cause have no wake.
SELECT merchant_id, id, next_attempt_at FROM billing.actions
WHERE status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify') AND blocked_by IS NULL
  AND next_attempt_at < sqlc.arg(before)::timestamptz
  AND (next_attempt_at, id) > (sqlc.arg(after_at)::timestamptz, sqlc.arg(after_id)::uuid)
  AND (lease_expires_at IS NULL OR lease_expires_at < now() - make_interval(secs => sqlc.arg(lease_grace_seconds)::float8))
  AND (dispatch_at IS NULL OR dispatch_at < now() - make_interval(secs => sqlc.arg(lease_grace_seconds)::float8))
ORDER BY next_attempt_at, id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListLiveProviderOperations :many
-- One merchant's live operations a wake runs, in id order after a cursor.
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id > sqlc.arg(after_id)::uuid
  AND status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify')
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: HasEarlierStripeScheduleWrite :one
-- Another Stripe cancel or resume of the subscription, committed before this
-- one, whose write is in flight or unresolved: this one waits for it, so they
-- reach Stripe in the order they were committed. Each is inserted under the
-- subscription's row lock, so created_at orders them by commit.
SELECT EXISTS (
    SELECT 1 FROM billing.actions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
      AND ((intent_type = 'provider_cancel' AND rail = 'stripe') OR intent_type = 'stripe_resume_subscription')
      AND (created_at, id) < (sqlc.arg(created_at)::timestamptz, sqlc.arg(id)::uuid)
      AND status IN ('in_flight', 'unknown_needs_verify')
);

-- name: HasOpenStripeOperation :one
-- A Stripe cancel or resume of the subscription not settled yet: until it is,
-- Stripe's cancel_at_period_end is what it changes, not a portal change.
SELECT EXISTS (
    SELECT 1 FROM billing.actions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
      AND rail = 'stripe' AND intent_type = sqlc.arg(intent_type)::text
      AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
);

-- name: LatestSubscriptionIntent :one
-- The subscription's newest operation of a type.
SELECT id FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND intent_type = sqlc.arg(intent_type)::text
ORDER BY id DESC
LIMIT 1;

-- name: PendingProviderStop :one
-- The subscription's newest provider stop that may still run: waiting,
-- claimed, retrying or not yet read back.
SELECT id FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND intent_type = 'provider_cancel' AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
ORDER BY id DESC
LIMIT 1;

-- name: PendingUnlinkedProviderStop :one
-- The unlinked provider schedule's newest provider stop that may still run.
SELECT id FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND intent_type = 'provider_cancel'
  AND payload->>'rail_subscription_id' = sqlc.arg(rail_subscription_id)::text
  AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
ORDER BY id DESC
LIMIT 1;

-- Discards unsubmitted actions permanently: unlike superseded, a discarded
-- action is never revived by re-enqueuing the same idempotency_key. Unsubmitted
-- staged charges (sent_attempt IS NULL and collection_bound_at IS NULL) can be
-- discarded cleanly while held.
-- name: DiscardActions :many
UPDATE billing.actions
SET status = 'discarded',
    last_failure_reason = sqlc.arg(reason)::text,
    canceled_at = sqlc.arg(canceled_at)::timestamptz,
    canceled_by = sqlc.arg(canceled_by)::text,
    cancel_reason = sqlc.arg(cancel_reason)::text,
    blocked_by = NULL,
    lease_expires_at = NULL,
    updated_at = now()
WHERE billing.actions.merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = ANY(sqlc.arg(ids)::uuid[])
  AND sent_attempt IS NULL
  AND status IN ('pending', 'failed_retryable')
  AND NOT (coalesce(result_evidence, '{}'::jsonb) ?| sqlc.arg(fences)::text[])
  AND intent_type NOT IN ('card_sale', 'initial_membership')
  AND billing.actions.collection_bound_at IS NULL
  AND (intent_type <> 'solana_pull' OR NOT (coalesce(result_evidence, '{}'::jsonb) ? 'transaction_id'))
  AND (intent_type <> 'tier_change' OR rail <> 'solana' OR coalesce(result_evidence, '{}'::jsonb) ? 'never_landed')
RETURNING *;

-- name: StallDiscardedRenewals :many
-- Clears the next retry of each discarded system renewal still due and returns
-- those subscriptions. The caller holds their locks through incident creation.
WITH discarded AS (
    SELECT a.id AS action_id, a.subscription_id,
           CASE WHEN a.intent_type = 'subscription_collection' THEN (a.payload->>'previous_period_end')::timestamptz
                ELSE (a.payload->'renewal'->>'period_start')::timestamptz END AS due_at
      FROM billing.actions a
     WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.id = ANY(sqlc.arg(ids)::uuid[])
       AND a.status = 'discarded' AND a.origin = 'system' AND a.subscription_id IS NOT NULL
       AND a.intent_type IN ('subscription_collection', 'manual_rebill')
), current_due AS (
    SELECT s.id, s.status, s.collection_policy, d.due_at, d.action_id
      FROM discarded d
      JOIN billing.subscriptions s ON s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = d.subscription_id
     WHERE s.deleted_at IS NULL AND s.canceled_at IS NULL AND NOT s.cancel_at_period_end
       AND s.status IN ('active', 'past_due') AND s.current_period_ends_at = d.due_at
), stalled AS (
    SELECT DISTINCT ON (id) id, status, collection_policy, due_at, action_id
      FROM current_due
     ORDER BY id, action_id
), cleared AS (
    UPDATE billing.invoices i
       SET next_collection_attempt_at = NULL, dunning_wait = NULL, dunning_ends_at = NULL, updated_at = sqlc.arg(now)::timestamptz
      FROM stalled st
     WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.subscription_id = st.id
       AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
       AND i.collection_owner = st.collection_policy AND i.period_starts_at = st.due_at
       AND i.status = 'open' AND (i.next_collection_attempt_at IS NOT NULL OR i.dunning_wait IS NOT NULL)
    RETURNING i.id
)
-- A data-modifying WITH runs whether or not the SELECT reads it.
SELECT st.id AS subscription_id, st.status, st.collection_policy, st.due_at::timestamptz AS due_at, st.action_id
  FROM stalled st;

-- Latest live or operator-discarded scheduled invoice_collection for an invoice.
-- name: GetLatestSystemInvoiceCollection :one
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND invoice_id = sqlc.arg(invoice_id)::uuid
  AND intent_type = 'invoice_collection'
  AND origin = 'system'
  AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable', 'discarded')
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- Binds a deferred renewal invoice_id onto an action when execution opens it.
-- name: SetActionInvoiceID :exec
UPDATE billing.actions
SET invoice_id = sqlc.arg(invoice_id)::uuid,
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND invoice_id IS NULL;

-- Supersedes an unsubmitted held system action under subscription lock when a
-- verified customer self-service retry takes over.
-- name: SupersedeUnsubmittedSystemAction :execrows
UPDATE billing.actions
SET status = 'superseded',
    last_failure_reason = sqlc.arg(reason)::text,
    blocked_by = NULL,
    lease_expires_at = NULL,
    updated_at = now()
WHERE billing.actions.merchant_id = sqlc.arg(merchant_id)::uuid
  AND billing.actions.id = sqlc.arg(id)::uuid
  AND billing.actions.origin = 'system'
  AND billing.actions.status = 'pending'
  AND billing.actions.sent_attempt IS NULL
  AND NOT (coalesce(billing.actions.result_evidence, '{}'::jsonb) ? 'submitted_at')
  AND billing.actions.collection_bound_at IS NULL;

-- Multi-replica per-PSP concurrency count for the in_flight cap
-- (actions_in_flight_psp_idx).
-- name: CountInFlightActionsByPSP :one
SELECT count(*)::bigint FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND status = 'in_flight'
  AND (lease_expires_at IS NULL OR lease_expires_at > now());

-- name: HasActiveNMIScheduleTakeover :one
-- Reports whether an active nmi_schedule_takeover action exists for the
-- subscription so NMI delete webhooks and reconciliation reads suppress
-- provider_ended while the schedule is intentionally deleted for engine takeover.
SELECT EXISTS (
    SELECT 1 FROM billing.actions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid
      AND subscription_id = sqlc.arg(subscription_id)::uuid
      AND intent_type = 'nmi_schedule_takeover'
      AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
)::boolean;

-- name: GetActiveNMIScheduleTakeover :one
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND intent_type = 'nmi_schedule_takeover'
  AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
LIMIT 1;

-- name: GetLatestActionByFailoverGroup :one
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND failover_group_id = sqlc.arg(failover_group_id)::uuid
ORDER BY failover_hop DESC
LIMIT 1;

-- name: ListActionsByFailoverGroup :many
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND failover_group_id = sqlc.arg(failover_group_id)::uuid
ORDER BY failover_hop ASC;

-- name: LockActionForFailover :one
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: ListInvoiceAuthorizations :many
-- A provider action is one authorization identity, including its idempotent
-- replays. A qualified response can also establish a send found by readback.
SELECT history.sent_at::timestamptz AS sent_at
FROM (
    SELECT COALESCE(
        CASE WHEN a.intent_type <> 'card_sale' OR a.result_evidence ->> 'sale_submitted' = 'true'
             THEN NULLIF(a.result_evidence ->> 'submitted_at', '')::timestamptz END,
        (SELECT min(p.attempted_at)
         FROM billing.payment_attempts p
         WHERE p.merchant_id = a.merchant_id AND p.invoice_id = sqlc.arg(invoice_id)::uuid
           AND p.action_id = a.id AND p.kind <> 'verify'
           AND (p.outcome = 'approved' OR p.outcome_certainty = 'definitive'))
    ) AS sent_at
    FROM billing.actions a
    WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.id <> sqlc.arg(exclude_action_id)::uuid
      AND (
        (a.intent_type IN ('invoice_collection', 'subscription_collection')
         AND a.invoice_id = sqlc.arg(invoice_id)::uuid AND a.payment_method_id = sqlc.arg(payment_method_id)::uuid)
        OR
        (a.intent_type = 'card_sale' AND a.origin = 'user'
         AND a.payload ->> 'order_id' = sqlc.arg(invoice_id)::uuid::text
         AND a.payload ->> 'payment_method_id' = sqlc.arg(payment_method_id)::uuid::text)
      )
      AND (a.result_evidence ? 'resent_1_at'
          OR COALESCE(a.result_evidence #>> '{qualified_collection_nonexecution,code}', '') NOT IN ('not_dispatched', 'instrument_changed'))
      AND a.result_evidence ->> 'not_dispatched' IS DISTINCT FROM 'true'
) history
WHERE history.sent_at IS NOT NULL
ORDER BY history.sent_at;
