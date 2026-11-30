-- Reconciliation findings, the engine's local-state reads, and the
-- enforce appliers' idempotent local writes. Statements that read
-- billing.current_merchant_id() need a merchant-pinned connection.

-- Re-runs UPDATE the standing finding for (merchant, finding_type, subject_key).
-- A previously resolved finding that reappears is REOPENED with the freshly
-- computed status; an ignored finding stays ignored (an operator explicitly
-- silenced this identity), unless it is a dismissed proposal whose provider
-- evidence now differs (evidence_digest).
-- name: UpsertReconciliationFinding :one
-- An ignored finding stays ignored while its evidence is unchanged; one resolved
-- as foreign stays so whatever the provider record later reads (evidence still
-- refreshes).
INSERT INTO billing.reconciliation_findings (
    merchant_id, finding_type, subject_key, severity, status,
    recommended_action, evidence, resolved_at, resolution,
    first_seen_run, last_seen_run, psp_id, rail, change, source, evidence_digest, pull_id
) VALUES (
    sqlc.arg(merchant_id), sqlc.arg(finding_type), sqlc.arg(subject_key),
    sqlc.arg(severity), sqlc.arg(status), sqlc.narg(recommended_action),
    sqlc.narg(evidence)::jsonb,
    CASE WHEN sqlc.arg(status)::text = 'auto_fixed' THEN now() ELSE NULL END,
    CASE WHEN sqlc.arg(status)::text = 'auto_fixed' THEN 'enforced' ELSE NULL END,
    sqlc.narg(run_id), sqlc.narg(run_id), sqlc.narg(psp_id)::uuid,
    -- A pull finding carries its PSP's rail (the psps FK checks they agree).
    (SELECT p.rail FROM billing.psps p WHERE p.merchant_id = sqlc.arg(merchant_id) AND p.id = sqlc.narg(psp_id)::uuid),
    sqlc.narg(change)::jsonb, sqlc.narg(source)::text, sqlc.narg(evidence_digest)::text, sqlc.narg(pull_id)::uuid
)
ON CONFLICT (merchant_id, finding_type, psp_id, subject_key) DO UPDATE SET
    -- The latest import whose pull saw the finding.
    pull_id = COALESCE(EXCLUDED.pull_id, billing.reconciliation_findings.pull_id),
    severity = EXCLUDED.severity,
    status = CASE
        WHEN billing.reconciliation_findings.status = 'ignored'
             AND (EXCLUDED.evidence_digest IS NULL OR billing.reconciliation_findings.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR billing.reconciliation_findings.resolution = 'foreign') THEN 'ignored'
        ELSE EXCLUDED.status
    END,
    recommended_action = EXCLUDED.recommended_action,
    evidence = CASE
        WHEN billing.reconciliation_findings.status = 'ignored'
             AND (EXCLUDED.evidence_digest IS NULL OR billing.reconciliation_findings.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest) THEN billing.reconciliation_findings.evidence
        ELSE EXCLUDED.evidence
    END,
    change = CASE
        WHEN billing.reconciliation_findings.status = 'ignored'
             AND (EXCLUDED.evidence_digest IS NULL OR billing.reconciliation_findings.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest) THEN billing.reconciliation_findings.change
        ELSE EXCLUDED.change
    END,
    evidence_digest = CASE
        WHEN billing.reconciliation_findings.status = 'ignored'
             AND (EXCLUDED.evidence_digest IS NULL OR billing.reconciliation_findings.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest) THEN billing.reconciliation_findings.evidence_digest
        ELSE EXCLUDED.evidence_digest
    END,
    source = COALESCE(EXCLUDED.source, billing.reconciliation_findings.source),
    resolved_at = CASE
        WHEN billing.reconciliation_findings.status = 'ignored'
             AND (EXCLUDED.evidence_digest IS NULL OR billing.reconciliation_findings.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR billing.reconciliation_findings.resolution = 'foreign') THEN billing.reconciliation_findings.resolved_at
        WHEN EXCLUDED.status = 'auto_fixed' THEN EXCLUDED.resolved_at
        ELSE NULL
    END,
    resolution = CASE
        WHEN billing.reconciliation_findings.status = 'ignored'
             AND (EXCLUDED.evidence_digest IS NULL OR billing.reconciliation_findings.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR billing.reconciliation_findings.resolution = 'foreign') THEN billing.reconciliation_findings.resolution
        WHEN EXCLUDED.status = 'auto_fixed' THEN EXCLUDED.resolution
        ELSE NULL
    END,
    -- A reopened finding is a new episode: the previous resolver and
    -- approval run belong to the episode they closed.
    resolved_by = CASE
        WHEN billing.reconciliation_findings.status = 'ignored'
             AND (EXCLUDED.evidence_digest IS NULL OR billing.reconciliation_findings.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR billing.reconciliation_findings.resolution = 'foreign') THEN billing.reconciliation_findings.resolved_by
        WHEN billing.reconciliation_findings.resolved_at IS NULL THEN billing.reconciliation_findings.resolved_by
        ELSE NULL
    END,
    approval_run_id = NULL,
    -- An inline auto_fixed is a resolution: clear the notify linkage so a
    -- reopen of this identity notifies again.
    notified_at = CASE
        WHEN billing.reconciliation_findings.status = 'ignored'
             AND (EXCLUDED.evidence_digest IS NULL OR billing.reconciliation_findings.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR billing.reconciliation_findings.resolution = 'foreign') THEN billing.reconciliation_findings.notified_at
        WHEN EXCLUDED.status = 'auto_fixed' THEN NULL
        ELSE billing.reconciliation_findings.notified_at
    END,
    notified_severity = CASE
        WHEN billing.reconciliation_findings.status = 'ignored'
             AND (EXCLUDED.evidence_digest IS NULL OR billing.reconciliation_findings.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR billing.reconciliation_findings.resolution = 'foreign') THEN billing.reconciliation_findings.notified_severity
        WHEN EXCLUDED.status = 'auto_fixed' THEN NULL
        ELSE billing.reconciliation_findings.notified_severity
    END,
    last_seen_run = COALESCE(EXCLUDED.last_seen_run, billing.reconciliation_findings.last_seen_run),
    last_seen_at = now(),
    updated_at = now()
-- A finding a pull raised is the import's: a writer naming no pull leaves it
-- (defer_to_pull), and gets no row back.
WHERE NOT (sqlc.arg(defer_to_pull)::boolean AND billing.reconciliation_findings.pull_id IS NOT NULL)
RETURNING *;

-- name: InsertNewSubscriptionFindings :exec
-- UpsertReconciliationFinding of PSP-less findings about subscriptions this
-- transaction created, which no finding can name yet: each inserts.
INSERT INTO billing.reconciliation_findings (merchant_id, finding_type, subject_key, severity, status, recommended_action, evidence)
SELECT sqlc.arg(merchant_id)::uuid, f.finding_type, f.subject_key, f.severity, f.status, f.recommended_action, f.evidence
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS f(ord int, finding_type text, subject_key text, severity text, status text, recommended_action text, evidence jsonb)
ORDER BY f.ord;

-- name: ClaimReconciliationFindingNotification :execrows
-- Claim one open episode/escalation in the same transaction as its notification.
UPDATE billing.reconciliation_findings
SET notified_at = sqlc.arg(notified_at)::timestamptz,
    notified_severity = sqlc.arg(severity)::text
WHERE reconciliation_findings.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'requires_review'
  AND severity = sqlc.arg(severity)::text
  AND (notified_at IS NULL OR
       array_position(ARRAY['critical','high','medium','low'], severity) <
       COALESCE(array_position(ARRAY['critical','high','medium','low'], notified_severity), 5));

-- name: MarkReconciliationFindingNotified :execrows
-- Dedupe linkage for the immediate notify path: set once a finding notifies,
-- cleared by every resolution so a reopened finding notifies again.
UPDATE billing.reconciliation_findings
SET notified_at = sqlc.arg(notified_at)::timestamptz,
    notified_severity = sqlc.arg(severity)::text
WHERE reconciliation_findings.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id);

-- By-id admin read. The resolve acts on whatever the finding names, so the
-- merchant predicate (the pinned connection's merchant) is its only scope.
-- name: GetReconciliationFinding :one
SELECT * FROM billing.reconciliation_findings
WHERE id = $1 AND merchant_id = billing.current_merchant_id();

-- name: ListReconciliationFindings :many
SELECT * FROM billing.reconciliation_findings
WHERE reconciliation_findings.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(provider)::text IS NULL OR COALESCE(NULLIF(rail,''),evidence->>'provider') = sqlc.narg(provider)::text)
  AND (sqlc.narg(finding_type)::text IS NULL OR finding_type = sqlc.narg(finding_type)::text)
  AND (NOT sqlc.arg(only_review_queue)::boolean OR status = 'requires_review')
ORDER BY last_seen_at DESC, id
LIMIT sqlc.arg(page_limit) OFFSET sqlc.arg(page_offset);

-- name: GetPSPFindingByIdentity :one
SELECT * FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND subject_key = sqlc.arg(subject_key)::text;

-- name: ListActionablePullFindingsForPSP :many
SELECT * FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND finding_type LIKE 'pull.%' AND status IN ('reconcile_required', 'requires_review', 'ignored')
ORDER BY finding_type, subject_key;

-- Findings of the given state-roster types absent from the just-completed run
-- covering their PSP vanished on their own. Batched by row_limit.
-- name: AutoResolveVanishedReconciliationFindings :execrows
UPDATE billing.reconciliation_findings
SET status = 'fixed',
    resolution = 'auto_vanished',
    resolved_at = now(),
    notified_at = NULL, notified_severity = NULL, -- resolution clears the notify linkage
    updated_at = now()
WHERE ctid IN (
    SELECT f.ctid FROM billing.reconciliation_findings f
    WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid
      AND f.psp_id = sqlc.arg(psp_id)::uuid
      AND f.status IN ('reconcile_required', 'requires_review', 'ignored')
      AND f.last_seen_run IS DISTINCT FROM sqlc.arg(run_id)
      AND f.finding_type = ANY (sqlc.arg(finding_types)::text[])
      -- A proposal a pull raised vanishes only on a later pull.
      AND (sqlc.arg(include_pulled)::boolean OR f.pull_id IS NULL)
    LIMIT sqlc.arg(row_limit)::int
);

-- life.provider_intent.stuck findings recover subject-first: an open finding
-- whose intent no longer meets the stuck criteria (executed, superseded, or
-- re-scheduled) auto-resolves on the next LIFE pass. Cutoffs mirror the
-- detection (ListStuckProviderIntents) exactly — edit together.
-- name: AutoResolveRecoveredStuckIntentFindings :execrows
UPDATE billing.reconciliation_findings f
SET status = 'fixed',
    resolution = 'auto_vanished',
    resolved_at = now(),
    notified_at = NULL, notified_severity = NULL, -- resolution clears the notify linkage
    updated_at = now()
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid
  AND f.finding_type = 'life.provider_intent.stuck'
  AND f.status IN ('reconcile_required', 'requires_review')
  AND NOT EXISTS (
      SELECT 1 FROM billing.provider_intents pi
      WHERE pi.merchant_id = f.merchant_id
        AND pi.id::text = f.subject_key
        AND ((pi.status = 'pending' AND pi.last_failure_reason IS NULL AND pi.next_attempt_at <= sqlc.arg(action_cutoff)::timestamptz)
          OR ((pi.status = 'failed_retryable' OR pi.status = 'pending' AND pi.last_failure_reason IS NOT NULL) AND pi.created_at <= sqlc.arg(action_cutoff)::timestamptz)
          OR (pi.status IN ('in_flight', 'unknown_needs_verify') AND pi.created_at <= sqlc.arg(verify_cutoff)::timestamptz))
  );

-- name: MarkReconciliationFindingVanished :execrows
UPDATE billing.reconciliation_findings
SET status = 'fixed',
    resolution = 'auto_vanished',
    resolved_at = now(),
    notified_at = NULL, notified_severity = NULL, -- resolution clears the notify linkage
    updated_at = now()
WHERE reconciliation_findings.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id) AND status IN ('reconcile_required', 'requires_review', 'ignored');

-- name: MarkReconciliationFindingAutoFixed :execrows
UPDATE billing.reconciliation_findings
SET status = 'auto_fixed',
    resolution = 'enforced',
    evidence = jsonb_set(COALESCE(evidence, '{}'::jsonb), '{resolution}', sqlc.narg(resolution_evidence)::jsonb, true),
    resolved_at = now(),
    notified_at = NULL, notified_severity = NULL, -- resolution clears the notify linkage
    updated_at = now()
WHERE reconciliation_findings.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id) AND status IN ('reconcile_required', 'requires_review');

-- The operator work list: open findings unless a status filter is given,
-- critical first, then oldest first; keyset-paged.
-- name: AdminListReconciliationFindings :many
SELECT f.*
FROM billing.reconciliation_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (CASE
         WHEN sqlc.narg(status)::text IS NULL THEN f.status IN ('reconcile_required', 'requires_review')
         ELSE f.status = sqlc.narg(status)::text
       END)
  AND (sqlc.narg(severity)::text IS NULL OR f.severity = sqlc.narg(severity)::text)
  AND (sqlc.narg(finding_type)::text IS NULL OR f.finding_type = sqlc.narg(finding_type)::text)
  AND (sqlc.narg(type_prefix)::text IS NULL OR starts_with(f.finding_type, sqlc.narg(type_prefix)::text))
  AND (sqlc.narg(after_rank)::int IS NULL
       OR (CASE f.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END, f.created_at, f.id)
          > (sqlc.narg(after_rank)::int, sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY CASE f.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END,
         f.created_at, f.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListReconciliationFindingsByIDs :many
-- Named findings, open or resolved, in the work list's order.
SELECT f.*
FROM billing.reconciliation_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY CASE f.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END,
         f.created_at, f.id;

-- Approve: the recommendation executed; mark fixed/admin_fixed with operator
-- notes + attribution, and record the execution evidence under
-- evidence.resolution. Only OPEN findings resolve — approve on an already-
-- resolved finding is a handler-level 409.
-- name: AdminResolveReconciliationFinding :execrows
UPDATE billing.reconciliation_findings
SET status = 'fixed',
    resolution = 'admin_fixed',
    operator_notes = sqlc.narg(operator_notes),
    resolved_by = sqlc.arg(resolved_by),
    evidence = CASE
        WHEN sqlc.narg(resolution_evidence)::jsonb IS NULL THEN evidence
        ELSE jsonb_set(COALESCE(evidence, '{}'::jsonb), '{resolution}', sqlc.narg(resolution_evidence)::jsonb, true)
    END,
    resolved_at = now(),
    notified_at = NULL, notified_severity = NULL, -- resolution clears the notify linkage
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND merchant_id = billing.current_merchant_id() -- defence in depth, see GetReconciliationFinding
  AND status IN ('reconcile_required', 'requires_review');

-- Ignore: permanent silence for the subject (the upsert keeps ignored
-- identities ignored across re-runs — same semantics the breaker's dismiss
-- honors). Notes are REQUIRED (enforced at the handler).
-- name: AdminIgnoreReconciliationFinding :execrows
UPDATE billing.reconciliation_findings
SET status = 'ignored',
    resolution = 'ignored',
    operator_notes = sqlc.narg(operator_notes),
    resolved_by = sqlc.arg(resolved_by),
    resolved_at = now(),
    notified_at = NULL, notified_severity = NULL, -- resolution clears the notify linkage
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND merchant_id = billing.current_merchant_id() -- defence in depth, see GetReconciliationFinding
  AND status IN ('reconcile_required', 'requires_review');

-- Partial failure: append the execution error to operator_notes; the finding
-- STAYS OPEN (never half-marked fixed).
-- name: AppendReconciliationFindingNotes :execrows
UPDATE billing.reconciliation_findings
SET operator_notes = CASE
        WHEN COALESCE(operator_notes, '') = '' THEN sqlc.arg(note)::text
        ELSE operator_notes || E'\n' || sqlc.arg(note)::text
    END,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND merchant_id = billing.current_merchant_id() -- defence in depth, see GetReconciliationFinding
  AND status IN ('reconcile_required', 'requires_review');

-- Proposals: the pull.* plane, approved or dismissed by internal/proposals
-- only. Each id is locked and resolved in its own transaction.

-- name: LockProposal :one
SELECT * FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND finding_type LIKE 'pull.%'
FOR UPDATE;

-- name: ProposalSubjectIsLocal :one
-- Whether anything of the merchant names a provider record a pull.* finding
-- reports: a subscription on its PSP by the record's id, or the record's
-- customer reference on a payment method or PSP customer of that PSP.
SELECT (EXISTS(SELECT 1 FROM billing.subscriptions s
          WHERE s.merchant_id=f.merchant_id AND s.psp_id=f.psp_id AND s.rail=f.rail
            AND s.rail_subscription_key=billing.rail_subscription_key(f.rail, f.subject_key))
     OR EXISTS(SELECT 1 FROM billing.payment_methods pm
          WHERE pm.merchant_id=f.merchant_id AND pm.psp_id=f.psp_id AND pm.rail_customer_ref=f.evidence->'remote'->>'customer_id')
     OR EXISTS(SELECT 1 FROM billing.psp_customers pc
          WHERE pc.merchant_id=f.merchant_id AND pc.psp_id=f.psp_id AND pc.remote_customer_ref=f.evidence->'remote'->>'customer_id'))::boolean
FROM billing.reconciliation_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.id = sqlc.arg(id)::uuid AND f.finding_type LIKE 'pull.%';

-- name: PSPForeignObjectCheck :one
-- Whether the PSP moves real money, and whether anything of the merchant names a
-- provider object: a subscription or plan by id, a vault or customer
-- reference, or an invoice or operation by uuid. Each probe is a key lookup.
SELECT p.live::boolean AS live,
    (EXISTS(SELECT 1 FROM billing.subscriptions s
            WHERE s.merchant_id=p.merchant_id AND s.psp_id=p.id AND sqlc.narg(subscription_ref)::text IS NOT NULL
              AND s.rail_subscription_key=billing.rail_subscription_key(p.rail, sqlc.narg(subscription_ref)::text))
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
              AND pay.transaction_id=sqlc.narg(transaction_id)::text)
     OR EXISTS(SELECT 1 FROM billing.invoices o
            WHERE o.merchant_id=p.merchant_id AND sqlc.narg(reference_id)::uuid IS NOT NULL AND o.id=sqlc.narg(reference_id)::uuid)
     OR EXISTS(SELECT 1 FROM billing.provider_intents i
            WHERE i.merchant_id=p.merchant_id AND sqlc.narg(reference_id)::uuid IS NOT NULL AND i.id=sqlc.narg(reference_id)::uuid)
     OR EXISTS(SELECT 1 FROM billing.subscriptions s
            WHERE s.merchant_id=p.merchant_id AND sqlc.narg(reference_id)::uuid IS NOT NULL AND s.id=sqlc.narg(reference_id)::uuid)
    )::boolean AS named
FROM billing.psps p
WHERE p.merchant_id=sqlc.arg(merchant_id)::uuid AND p.id=sqlc.arg(psp_id)::uuid;

-- name: ResolveProposal :execrows
-- approved and superseded close as fixed, dismissed and foreign as ignored (a
-- dismissed proposal is raised again only on other evidence). The execution or
-- the reason is recorded under evidence.resolution. from_dismissed also admits
-- a dismissed finding (only foreign resolves one).
UPDATE billing.reconciliation_findings
SET status = CASE WHEN sqlc.arg(resolution)::text IN ('dismissed', 'foreign') THEN 'ignored' ELSE 'fixed' END,
    resolution = sqlc.arg(resolution)::text,
    dismissed_at = CASE WHEN sqlc.arg(resolution)::text = 'dismissed' THEN sqlc.arg(now)::timestamptz ELSE dismissed_at END,
    operator_notes = sqlc.narg(operator_notes),
    resolved_by = sqlc.narg(resolved_by),
    approval_run_id = sqlc.narg(approval_run_id)::uuid,
    evidence = CASE
        WHEN sqlc.narg(resolution_evidence)::jsonb IS NULL THEN evidence
        ELSE jsonb_set(COALESCE(evidence, '{}'::jsonb), '{resolution}', sqlc.narg(resolution_evidence)::jsonb, true)
    END,
    resolved_at = sqlc.arg(now)::timestamptz,
    notified_at = NULL, notified_severity = NULL, -- resolution clears the notify linkage
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND finding_type LIKE 'pull.%'
  AND (status IN ('reconcile_required', 'requires_review')
       OR (sqlc.arg(from_dismissed)::boolean AND status = 'ignored' AND resolution = 'dismissed'));

-- name: ListProposals :many
-- Open pull.* findings unless a status is named, most severe first, then
-- oldest; keyset-paged.
SELECT f.*
FROM billing.reconciliation_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid
  AND f.finding_type LIKE 'pull.%'
  AND (CASE
         WHEN sqlc.narg(status)::text IS NULL THEN f.status IN ('reconcile_required', 'requires_review')
         ELSE f.status = sqlc.narg(status)::text
       END)
  AND (sqlc.narg(psp_id)::uuid IS NULL OR f.psp_id = sqlc.narg(psp_id)::uuid)
  AND (sqlc.narg(kind)::text IS NULL OR f.change->>'kind' = sqlc.narg(kind)::text)
  AND (sqlc.narg(source)::text IS NULL OR f.source = sqlc.narg(source)::text)
  AND (sqlc.narg(pull_id)::uuid IS NULL OR f.pull_id = sqlc.narg(pull_id)::uuid)
  AND (sqlc.narg(after_rank)::int IS NULL
       OR (CASE f.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END, f.created_at, f.id)
          > (sqlc.narg(after_rank)::int, sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY CASE f.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END,
         f.created_at, f.id
LIMIT sqlc.arg(row_limit)::int;

-- name: LatestCardVersionID :one
-- An update_card proposal's basis: the card version it was computed against.
SELECT COALESCE((SELECT v.id FROM billing.payment_method_versions v
    WHERE v.merchant_id = sqlc.arg(merchant_id)::uuid AND v.payment_method_id = sqlc.arg(payment_method_id)::uuid
    ORDER BY v.effective_at DESC, v.id DESC LIMIT 1), '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS id;

-- name: ProposalRailIDRecorded :one
-- A create or record proposal's basis is its rail id still unrecorded on the
-- finding's PSP: a subscription's, or a payment's transaction.
SELECT CASE WHEN sqlc.arg(subscription)::boolean
    THEN EXISTS (SELECT 1 FROM billing.psps p JOIN billing.subscriptions s ON s.merchant_id = p.merchant_id AND s.psp_id = p.id
        WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(psp_id)::uuid
          AND s.rail_subscription_key = billing.rail_subscription_key(p.rail, sqlc.arg(rail_id)::text) AND s.deleted_at IS NULL)
    ELSE EXISTS (SELECT 1 FROM billing.payments p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
        AND p.psp_id = sqlc.arg(psp_id)::uuid AND p.transaction_id = sqlc.arg(rail_id)::text AND p.deleted_at IS NULL)
END::boolean AS recorded;

-- name: ProposalPaymentID :one
SELECT id FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND transaction_id = sqlc.arg(transaction_id)::text AND deleted_at IS NULL;

-- name: ReconcileListSubscriptionsByRails :many
SELECT subscriptions.id, subscriptions.customer_id, subscriptions.price_id, subscriptions.product_id,
       subscriptions.row_version, subscriptions.status, subscriptions.rail, subscriptions.collection_policy, subscriptions.rail_subscription_id,
       charged.id AS payment_method_id,
       subscriptions.current_period_starts_at, subscriptions.current_period_ends_at,
       subscriptions.started_at, subscriptions.ended_at, subscriptions.canceled_at, subscriptions.cancel_type,
       subscriptions.deletion_scheduled_at, subscriptions.tier_group, subscriptions.last_retry_at,
       subscriptions.retry_attempts, subscriptions.next_retry_at,
       subscriptions.access_duration_hours_snapshot, subscriptions.provider_access_default_snapshot,
       scheduled.price_id AS scheduled_price_id,
       price.currency AS price_currency,
       COALESCE((SELECT ps.source_reference FROM billing.provider_schedules ps
                 WHERE ps.merchant_id = subscriptions.merchant_id AND ps.subscription_id = subscriptions.id
                 ORDER BY ps.accepted_version DESC LIMIT 1), '')::text AS accepted_schedule_source,
       EXISTS (SELECT 1 FROM billing.provider_intents ri
               WHERE ri.merchant_id = subscriptions.merchant_id AND ri.subscription_id = subscriptions.id
                 AND ri.intent_type = 'nmi_upgrade'
                 AND ri.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))::boolean AS tier_change_pending
FROM billing.subscriptions subscriptions
LEFT JOIN billing.prices price ON price.merchant_id = subscriptions.merchant_id AND price.id = subscriptions.price_id
LEFT JOIN billing.scheduled_changes scheduled ON scheduled.merchant_id = subscriptions.merchant_id
  AND scheduled.subscription_id = subscriptions.id AND scheduled.status = 'scheduled'
LEFT JOIN billing.payment_methods charged ON charged.merchant_id = subscriptions.merchant_id
  AND charged.id = billing.subscription_payment_method_id(subscriptions.merchant_id, subscriptions.customer_id, subscriptions.payment_method_id, subscriptions.price_id, subscriptions.rail, subscriptions.collection_policy)
WHERE subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid AND subscriptions.rail = ANY (sqlc.arg(rails)::text[])
  AND subscriptions.deleted_at IS NULL
  AND subscriptions.psp_id = sqlc.arg(psp_id)::uuid
  AND (sqlc.narg(customer_ids)::uuid[] IS NULL OR subscriptions.customer_id = ANY(sqlc.narg(customer_ids)::uuid[]));

-- name: ReconcileListPaymentsByTransactionIDs :many
SELECT id, customer_id, rail, transaction_id, amount, currency, status,
       subscription_id, refunded_payment_id, purchased_at, invoice_id, ledger_transfer_id, reversal_kind
FROM billing.payments
WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND rail::text = ANY (sqlc.arg(rails)::text[])
  AND deleted_at IS NULL
  AND transaction_id = ANY (sqlc.arg(transaction_ids)::text[])
  AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: RecordProviderListedRebills :exec
-- The rebills a read of the PSP listed; the first listing stands.
INSERT INTO billing.provider_listed_rebills (merchant_id, psp_id, transaction_key, subscription_key, amount, listed_at)
SELECT sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, l.transaction_key, l.subscription_key, NULLIF(l.amount, ''), sqlc.arg(listed_at)::timestamptz
FROM unnest(sqlc.arg(transaction_keys)::text[], sqlc.arg(subscription_keys)::text[], sqlc.arg(amounts)::text[]) AS l (transaction_key, subscription_key, amount)
ON CONFLICT (merchant_id, psp_id, transaction_key) DO NOTHING;

-- name: ReconcileListUnconfirmedCallbackRebills :many
-- The PSP's CCBill rebills recorded from its callbacks, received (created_at,
-- the server's clock) in [received_from, received_before), that no read has
-- listed under their subscription: positive rail charges, no reversals.
SELECT p.id, p.customer_id, p.subscription_id, p.transaction_id, p.amount, p.currency, p.purchased_at, p.created_at,
       s.rail_subscription_id, other.subscription_key AS listed_subscription_key, other.amount AS listed_amount
FROM billing.payments p
LEFT JOIN billing.subscriptions s ON s.merchant_id = p.merchant_id AND s.id = p.subscription_id
-- A listing of the transaction under another subscription is evidence only.
LEFT JOIN billing.provider_listed_rebills other ON other.merchant_id = p.merchant_id AND other.psp_id = p.psp_id
  AND other.transaction_key = ltrim(p.transaction_id, '0')
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.psp_id = sqlc.arg(psp_id)::uuid AND p.rail = 'ccbill'
  AND p.created_at >= sqlc.arg(received_from)::timestamptz AND p.created_at < sqlc.arg(received_before)::timestamptz
  AND p.deleted_at IS NULL AND p.amount > 0 AND p.money_movement = 'rail'
  AND p.status IN ('succeeded', 'refunded') AND p.refunded_payment_id IS NULL AND p.reversal_kind IS NULL
  AND EXISTS (SELECT 1 FROM billing.payment_attempts a
              WHERE a.merchant_id = p.merchant_id AND a.psp_id = p.psp_id AND a.transaction_id = p.transaction_id
                AND a.observed_via = 'webhook' AND a.kind IN ('rebill', 'dunning_retry', 'customer_retry'))
  AND NOT EXISTS (SELECT 1 FROM billing.provider_listed_rebills l
              WHERE l.merchant_id = p.merchant_id AND l.psp_id = p.psp_id AND l.transaction_key = ltrim(p.transaction_id, '0')
                AND l.subscription_key = s.rail_subscription_key)
ORDER BY p.created_at, p.id;

-- name: ReconcileListConfirmedUnconfirmedCharges :many
-- Open pull.charge.unconfirmed findings of the PSP whose payment a read has
-- since listed under its subscription.
SELECT f.id FROM billing.reconciliation_findings f
JOIN billing.payments p ON p.merchant_id = f.merchant_id AND p.psp_id = f.psp_id AND p.transaction_id = f.subject_key
JOIN billing.subscriptions s ON s.merchant_id = p.merchant_id AND s.id = p.subscription_id
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.psp_id = sqlc.arg(psp_id)::uuid
  AND f.finding_type = 'pull.charge.unconfirmed' AND f.status IN ('reconcile_required', 'requires_review')
  AND EXISTS (SELECT 1 FROM billing.provider_listed_rebills l
              WHERE l.merchant_id = f.merchant_id AND l.psp_id = f.psp_id AND l.transaction_key = ltrim(f.subject_key, '0')
                AND l.subscription_key = s.rail_subscription_key);

-- name: ReconcilePSPHasExecutingOperations :one
-- Whether one of the PSP's provider operations is executing: claimed, its
-- lease live at now.
SELECT EXISTS(SELECT 1 FROM billing.provider_intents
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
   AND status = 'in_flight' AND lease_expires_at > sqlc.arg(now)::timestamptz)::boolean;

-- name: ReconcileExecutingOperations :many
-- Of ids, the PSP's provider operations executing at now.
SELECT id FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND id = ANY (sqlc.arg(ids)::uuid[])
  AND status = 'in_flight' AND lease_expires_at > sqlc.arg(now)::timestamptz;

-- name: ReconcileListPaymentMethodsByRails :many
-- rail_customer_ref is the rail's handle on the stored instrument (on NMI the
-- customer_vault_id).
SELECT id, customer_id, rail, rail_customer_ref, rail_method_ref, card_brand, card_last4,
       card_exp_month, card_exp_year,
       COALESCE((SELECT v.id FROM billing.payment_method_versions v
        WHERE v.merchant_id = payment_methods.merchant_id AND v.payment_method_id = payment_methods.id
        ORDER BY v.effective_at DESC, v.id DESC LIMIT 1), '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS card_version_id
FROM billing.payment_methods
WHERE payment_methods.merchant_id = sqlc.arg(merchant_id)::uuid AND rail = ANY (sqlc.arg(rails)::text[])
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND (sqlc.narg(customer_ids)::uuid[] IS NULL OR payment_methods.customer_id = ANY(sqlc.narg(customer_ids)::uuid[]));

-- name: ReconcileListSolanaSubscriptionRefs :many
SELECT subscription_pda, plan_pda, subscriber_wallet
FROM billing.solana_subscriptions
WHERE solana_subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid
;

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
    current_period_starts_at, current_period_ends_at, started_at, first_seen_at,
    access_duration_hours_snapshot, provider_access_default_snapshot, customer_id, psp_id, collection_policy, facts_authority
)
SELECT sqlc.arg(merchant_id)::uuid, pr.id, pr.product_id, sqlc.arg(status)::text,
       sqlc.arg(rail), NULLIF(sqlc.arg(rail_subscription_id)::text, ''),
       sqlc.narg(period_starts_at)::timestamptz,
       sqlc.narg(period_ends_at)::timestamptz,
       sqlc.narg(started_at)::timestamptz,
       -- A start no source states is unknown: bounded by when OpenRails saw it.
       CASE WHEN sqlc.narg(started_at)::timestamptz IS NULL THEN COALESCE(sqlc.narg(first_seen_at)::timestamptz, now()) END,
       pr.access_duration_hours, pr.provider_access_default, sqlc.arg(customer_id), sqlc.arg(psp_id)::uuid, COALESCE(NULLIF(sqlc.arg(collection_policy)::text,''),'provider'),
       COALESCE(NULLIF(sqlc.arg(facts_authority)::text,''),'provider')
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
RETURNING id, product_id, access_duration_hours_snapshot,
          provider_access_default_snapshot, current_period_ends_at;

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

-- The per-(merchant, source_domain) confirmed-absence gate.
-- reconcile.MarkReconciledSourceDomains sets it once a pull proves exhaustive
-- coverage of every PSP whose rail could hold the domain's sources. No pull
-- proves the local-sourced grants domain; it stays a manual decision. Pulls
-- never unset the flag.

-- name: UpsertReconciliationState :one
-- Mark a source domain's reconciliation watermark: pass fully_reconciled=true
-- after a completed authoritative pull/import for that domain.
INSERT INTO billing.reconciliation_state (
    merchant_id, source_domain, fully_reconciled, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(source_domain)::text,
    sqlc.arg(fully_reconciled)::boolean, now()
)
ON CONFLICT (merchant_id, source_domain) DO UPDATE SET
    fully_reconciled = EXCLUDED.fully_reconciled,
    updated_at = now()
RETURNING *;

-- CROSS-MERCHANT: merchants holding an active provider-billed subscription
-- past its rail's deadline with no renewal payment (see ListOverdueRenewals),
-- ids in order after a cursor.
-- name: ListOverdueRenewalMerchants :many
SELECT DISTINCT s.merchant_id
FROM billing.subscriptions s
WHERE s.status = 'active'
  AND ((s.rail = 'nmi' AND s.current_period_ends_at < sqlc.arg(nmi_overdue_before)::timestamptz)
       OR (s.rail <> 'nmi' AND s.current_period_ends_at < sqlc.arg(overdue_before)::timestamptz))
  AND s.collection_policy <> 'engine'
  AND s.deleted_at IS NULL
  AND s.merchant_id > sqlc.arg(after_merchant_id)::uuid
  AND NOT EXISTS (SELECT 1 FROM billing.psp_freshness f
                  WHERE f.merchant_id = s.merchant_id AND f.psp_id = s.psp_id AND f.stale_since IS NOT NULL)
  AND NOT EXISTS (
      SELECT 1 FROM billing.payments p
      WHERE p.merchant_id = s.merchant_id AND p.subscription_id = s.id
        AND p.deleted_at IS NULL AND p.status = 'succeeded'
        AND p.purchased_at >= s.current_period_ends_at
  )
ORDER BY s.merchant_id
LIMIT sqlc.arg(merchant_limit)::int;

-- An active provider-billed subscription with no renewal payment whose paid
-- period ended before its rail's cutoff: nmi_overdue_before for an NMI
-- schedule, overdue_before for the rest. A clock reading only: the due pass
-- asks the provider (RenewalOverdue -> unverified). A stale PSP's renewals
-- are not overdue: its record ends before them. Oldest lapse first, a page
-- after the (period end, id) cursor.
-- name: ListOverdueRenewals :many
SELECT s.id, s.psp_id, s.rail, s.current_period_ends_at
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.deleted_at IS NULL
  AND s.status = 'active'
  AND s.collection_policy <> 'engine'
  AND NOT EXISTS (SELECT 1 FROM billing.psp_freshness f
                  WHERE f.merchant_id = s.merchant_id AND f.psp_id = s.psp_id AND f.stale_since IS NOT NULL)
  AND ((s.rail = 'nmi' AND s.current_period_ends_at < sqlc.arg(nmi_overdue_before)::timestamptz)
       OR (s.rail <> 'nmi' AND s.current_period_ends_at < sqlc.arg(overdue_before)::timestamptz))
  AND (s.current_period_ends_at, s.id) > (sqlc.arg(after_due_at)::timestamptz, sqlc.arg(after_id)::uuid)
  AND NOT EXISTS (
      SELECT 1 FROM billing.payments p
      WHERE p.merchant_id = s.merchant_id AND p.subscription_id = s.id
        AND p.deleted_at IS NULL AND p.status = 'succeeded'
        AND p.purchased_at >= s.current_period_ends_at
  )
ORDER BY s.current_period_ends_at, s.id
LIMIT sqlc.arg(row_limit)::int;

-- life.provider_intent.abandoned: provider actions that will not auto-retry:
-- ended failed or expired since since, or past their deadline while live.
-- A provider's decline is no abandoned action: nothing moved, and the invoice
-- or dunning that asked for it owns what follows.
-- name: ListAbandonedProviderIntents :many
SELECT id, intent_type, status, rail FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (
        (status IN ('failed_terminal', 'expired') AND updated_at > sqlc.arg(since)::timestamptz
         AND NOT (status = 'failed_terminal' AND result_evidence->>'declined' IS NOT DISTINCT FROM 'true'))
        OR (status IN ('pending', 'failed_retryable', 'unknown_needs_verify')
            AND expires_at IS NOT NULL AND expires_at < sqlc.arg(now)::timestamptz)
      )
ORDER BY created_at, id
LIMIT sqlc.arg(row_limit)::int;

-- life.provider_intent.abandoned findings close subject-first once their
-- operation is no longer abandoned (it ran after all, or is gone).
-- name: AutoResolveRecoveredAbandonedIntentFindings :execrows
UPDATE billing.reconciliation_findings f
SET status = 'fixed', resolution = 'auto_vanished', resolved_at = now(),
    notified_at = NULL, notified_severity = NULL, updated_at = now()
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid
  AND f.finding_type = 'life.provider_intent.abandoned'
  AND f.status IN ('reconcile_required', 'requires_review')
  AND NOT EXISTS (
      SELECT 1 FROM billing.provider_intents pi
      WHERE pi.merchant_id = f.merchant_id AND 'provider_intent:' || pi.id::text = f.subject_key
        AND ((pi.status IN ('failed_terminal', 'expired')
              AND NOT (pi.status = 'failed_terminal' AND pi.result_evidence->>'declined' IS NOT DISTINCT FROM 'true'))
             OR (pi.status IN ('pending', 'failed_retryable', 'unknown_needs_verify')
                 AND pi.expires_at IS NOT NULL AND pi.expires_at < sqlc.arg(now)::timestamptz))
  );

-- The unverified cohort awaiting provider verification, oldest period first,
-- bounded per call so a provider pull windows it in batches. NULLS FIRST: rows
-- without a local period (legacy imports) resolve only here and must not starve
-- behind the dated cohort.
-- name: ListUnknownSubscriptions :many
SELECT id, rail, psp_id, current_period_starts_at, current_period_ends_at, rail_subscription_id FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR customer_id = sqlc.narg(customer_id)::uuid)
  AND deleted_at IS NULL
  AND collection_policy <> 'engine'
  AND status = 'unverified'
  AND (sqlc.narg(rail)::text IS NULL OR rail = sqlc.narg(rail)::text)
ORDER BY current_period_ends_at ASC NULLS FIRST
LIMIT sqlc.arg(max_rows)::int;

-- derive.grant_effect.mismatch (grant direction): an active subscription in a
-- running period with a subscription grant but no subscription window (live or
-- revoked) of its product overlapping the period; a recorded revoke is never
-- re-granted. Subscriptions without a grant are derive.subscription.missing's.
-- A period whose start no source recorded is held from now to its end. NULL
-- customer_id = merchant-wide.
-- name: ListActiveSubsMissingAccessProjection :many
SELECT s.id, s.customer_id, s.product_id, s.status,
       s.current_period_starts_at, s.current_period_ends_at, s.started_at, s.ended_at, s.access_duration_hours_snapshot, s.provider_access_default_snapshot
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
  AND s.deleted_at IS NULL
  AND s.status = 'active'
  AND (s.provider_access_default_snapshot AND s.current_period_ends_at > sqlc.arg(now)::timestamptz
       OR NOT s.provider_access_default_snapshot AND (s.access_duration_hours_snapshot IS NULL OR
       COALESCE(s.current_period_starts_at + s.access_duration_hours_snapshot * interval '1 hour', s.current_period_ends_at,
                COALESCE(s.started_at, s.first_seen_at) + s.access_duration_hours_snapshot * interval '1 hour') > sqlc.arg(now)::timestamptz))
  AND COALESCE(s.current_period_starts_at, s.started_at, s.first_seen_at) <= sqlc.arg(now)::timestamptz
  AND EXISTS (
      SELECT 1 FROM billing.grants g
      WHERE g.merchant_id = s.merchant_id AND g.event = 'grant'
        AND g.source_type = 'subscription' AND g.source_id = s.id::text
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.product_access pa
      WHERE pa.merchant_id = s.merchant_id
        AND pa.source_type = 'subscription' AND pa.source_id = s.id::text
        AND pa.product_id = s.product_id
        AND pa.deleted_at IS NULL
        AND (s.provider_access_default_snapshot AND pa.starts_at < s.current_period_ends_at
             OR NOT s.provider_access_default_snapshot AND (s.access_duration_hours_snapshot IS NULL OR
             pa.starts_at < COALESCE(s.current_period_starts_at + s.access_duration_hours_snapshot * interval '1 hour', s.current_period_ends_at,
                                     COALESCE(s.started_at, s.first_seen_at) + s.access_duration_hours_snapshot * interval '1 hour')))
        AND (pa.ends_at IS NULL OR pa.ends_at > COALESCE(s.current_period_starts_at,
             CASE WHEN s.current_period_ends_at IS NOT NULL THEN sqlc.arg(now)::timestamptz END, s.started_at, s.first_seen_at))
  )
ORDER BY s.current_period_ends_at, s.id
LIMIT sqlc.arg(row_limit)::int;

-- A chargeback revokes access. Ordinary cancellation only stops billing and
-- leaves all previously purchased access windows intact, including indefinite
-- and longer-than-billing-period terms.
-- name: ListDeadSubsWithLiveAccess :many
SELECT s.id, s.customer_id, s.status,
       NULL::timestamptz AS current_period_ends_at, s.canceled_at AS ended_at
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
  AND s.deleted_at IS NULL AND s.status = 'canceled' AND s.cancel_type = 'chargeback'
  AND (EXISTS (
      SELECT 1 FROM billing.product_access e
      WHERE e.merchant_id = s.merchant_id
        AND e.source_type = 'subscription' AND e.source_id = s.id::text
        AND e.revoked_at IS NULL AND e.deleted_at IS NULL
        AND (e.ends_at IS NULL OR (e.ends_at > sqlc.arg(now)::timestamptz AND e.ends_at > s.canceled_at))
  ) OR EXISTS (
      SELECT 1 FROM billing.grants g
      WHERE g.merchant_id = s.merchant_id AND g.customer_id = s.customer_id
        AND g.kind = 'access' AND g.event = 'grant' AND g.source_type = 'subscription'
        AND g.source_id = s.id::text AND COALESCE(g.starts_at, g.first_seen_at) >= s.canceled_at
        AND NOT EXISTS (
            SELECT 1 FROM billing.grants t
            WHERE t.merchant_id = g.merchant_id AND t.supersedes_id = g.id
              AND t.event IN ('revoke', 'expire', 'supersede')
        )
  ))
ORDER BY s.canceled_at, s.id
LIMIT sqlc.arg(row_limit)::int;

-- derive.access.unjustified (freeloader): a live window whose source is proven
-- absent or reversed: missing_subscription or refunded_payment. Never fires while
-- a live access grant covers now (a live window past paid-through is normal for
-- auto-renew), nor when the backing grant is terminated
-- (derive.grant_effect.excess's). Surface-only: revoking access is an operator
-- decision. NULL customer_id = merchant-wide.
-- name: ListUnjustifiedAccessWindows :many
SELECT e.id AS access_id, e.customer_id, e.product_id,
       e.source_type, e.source_id, e.starts_at, e.ends_at,
       pay.id AS payment_id,
       paid_line.product_id AS payment_product_id,
       CASE
           WHEN e.source_type = 'subscription' AND s.id IS NULL THEN 'missing_subscription'
           ELSE 'refunded_payment'
       END::text AS cause
FROM billing.product_access e
LEFT JOIN billing.subscriptions s
       ON e.source_type = 'subscription' AND s.id::text = e.source_id AND s.merchant_id = e.merchant_id AND s.deleted_at IS NULL
LEFT JOIN billing.payments pay
       ON e.source_type = 'purchase' AND pay.id = e.payment_id AND pay.merchant_id = e.merchant_id AND pay.deleted_at IS NULL
LEFT JOIN LATERAL (SELECT l.product_id FROM billing.invoice_lines l
       WHERE l.merchant_id=e.merchant_id AND l.invoice_id=pay.invoice_id AND l.product_id=e.product_id
       LIMIT 1) paid_line ON true
LEFT JOIN LATERAL (SELECT true AS settled FROM billing.payments r
       WHERE r.merchant_id = pay.merchant_id AND r.refunded_payment_id = pay.id
         AND r.deleted_at IS NULL AND r.status = 'succeeded'
         AND r.amount < 0 AND r.reversal_kind = 'refund'
       LIMIT 1) refund ON true
WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR e.customer_id = sqlc.narg(customer_id)::uuid)
  AND e.revoked_at IS NULL AND e.deleted_at IS NULL
  AND e.starts_at <= sqlc.arg(now)::timestamptz
  AND (e.ends_at IS NULL OR e.ends_at > sqlc.arg(now)::timestamptz)
  AND e.source_type IN ('subscription', 'purchase')
  -- no live un-terminated access grant covering now justifies the window
  AND NOT EXISTS (
      SELECT 1 FROM billing.grants g
      WHERE g.merchant_id = e.merchant_id
        AND g.customer_id = e.customer_id
        AND g.event = 'grant' AND g.kind = 'access'
        AND (g.id = e.grant_id OR (g.source_id = e.source_id AND g.source_type = e.source_type))
        AND COALESCE(g.starts_at, g.first_seen_at) <= sqlc.arg(now)::timestamptz
        AND (g.ends_at IS NULL OR g.ends_at > sqlc.arg(now)::timestamptz)
        AND NOT EXISTS (
            SELECT 1 FROM billing.grants t
            WHERE t.merchant_id = g.merchant_id AND t.supersedes_id = g.id
              AND t.event IN ('revoke', 'expire', 'supersede'))
  )
  -- a TERMINATED backing grant means derive.grant_effect.excess owns the retraction
  AND NOT EXISTS (
      SELECT 1 FROM billing.grants tg
      JOIN billing.grants t ON t.merchant_id = tg.merchant_id AND t.supersedes_id = tg.id
                             AND t.event IN ('revoke', 'expire', 'supersede')
      WHERE tg.merchant_id = e.merchant_id AND tg.id = e.grant_id
  )
  AND (
      (e.source_type = 'subscription' AND s.id IS NULL)
      OR (e.source_type = 'purchase' AND pay.id IS NOT NULL
          AND (pay.status = 'refunded' OR refund.settled))
  )
-- Oldest window first, capped: truncation delays an operator decision rather
-- than losing one.
ORDER BY e.starts_at, e.id
LIMIT sqlc.arg(row_limit)::int;

-- CROSS-MERCHANT: the active merchants.
-- name: ListActiveMerchantIDs :many
SELECT id FROM billing.merchants
WHERE status = 'active' AND deleted_at IS NULL
ORDER BY id;

-- notify.access_ended: customers whose last window of a product closed
-- (LEAST(ends_at, revoked_at)) in (closed_after, now] with no other live window
-- of it. One row per customer (latest close): one email, whatever ended the
-- access. NULL customer_id = merchant-wide.
-- name: ListRecentlyClosedLastAccessWindows :many
SELECT DISTINCT ON (e.customer_id)
       e.id, e.customer_id, e.product_id,
       LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) AS closed_at,
       e.source_type, e.source_id, e.payment_id
FROM billing.product_access e
WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR e.customer_id = sqlc.narg(customer_id)::uuid)
  AND e.deleted_at IS NULL
  AND (e.ends_at IS NOT NULL OR e.revoked_at IS NOT NULL)
  AND LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) > sqlc.arg(closed_after)::timestamptz
  AND LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) <= sqlc.arg(now)::timestamptz
  AND NOT EXISTS (
      SELECT 1 FROM billing.product_access live
      WHERE live.merchant_id = e.merchant_id
        AND live.customer_id = e.customer_id
        AND live.product_id = e.product_id
        AND live.deleted_at IS NULL AND live.revoked_at IS NULL
        AND live.starts_at <= sqlc.arg(now)::timestamptz
        AND (live.ends_at IS NULL OR live.ends_at > sqlc.arg(now)::timestamptz)
  )
  -- A tier change supersedes the replaced tier's window while the customer
  -- holds the new tier's access: that is not access ending.
  AND NOT (e.revoke_reason = 'superseded' AND EXISTS (
      SELECT 1 FROM billing.product_access nw
      WHERE nw.merchant_id = e.merchant_id
        AND nw.customer_id = e.customer_id
        AND nw.deleted_at IS NULL AND nw.revoked_at IS NULL
        AND (nw.ends_at IS NULL OR nw.ends_at > sqlc.arg(now)::timestamptz)
  ))
ORDER BY e.customer_id,
         LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) DESC;

-- name: ResolveStandingFinding :execrows
-- A standing finding whose subject is healthy again closes itself.
UPDATE billing.reconciliation_findings
   SET status = 'fixed', resolution = 'auto_vanished', resolved_at = now()
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid
   AND finding_type = sqlc.arg(finding_type)::text
   AND subject_key = sqlc.arg(subject_key)::text
   AND status IN ('reconcile_required', 'requires_review');

-- name: ConvergeObservedFrom :one
-- When a merchant-wide converge begins to look, on the clock that stamps
-- findings' last_seen_at.
SELECT clock_timestamp()::timestamptz AS observed_from;

-- name: ResolveClearedFindings :execrows
-- Open findings of the given standing types that a merchant-wide converge no
-- longer reports (keep = type || chr(31) || subject) have cleared, unless
-- another pass saw them after this one began to look: an overlapping pass
-- that scanned earlier never closes what a later one found.
UPDATE billing.reconciliation_findings
   SET status = 'fixed', resolution = 'auto_vanished', resolved_at = now(),
       notified_at = NULL, notified_severity = NULL, updated_at = now()
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid
   AND finding_type = ANY(sqlc.arg(finding_types)::text[])
   AND status IN ('reconcile_required', 'requires_review')
   AND last_seen_at < sqlc.arg(observed_from)::timestamptz
   AND NOT ((finding_type || chr(31) || subject_key) = ANY(sqlc.arg(keep)::text[]));

-- name: ResolveClearedCustomerFindings :execrows
-- Open findings of the given standing types about one customer that its
-- converge no longer reports (keep, as ResolveClearedFindings) have cleared,
-- unless another pass saw them after this one began to look.
UPDATE billing.reconciliation_findings
   SET status = 'fixed', resolution = 'auto_vanished', resolved_at = now(),
       notified_at = NULL, notified_severity = NULL, updated_at = now()
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid
   AND finding_type = ANY(sqlc.arg(finding_types)::text[])
   AND status IN ('reconcile_required', 'requires_review')
   AND evidence->'local'->>'customer_id' = sqlc.arg(customer_id)::text
   AND last_seen_at < sqlc.arg(observed_from)::timestamptz
   AND NOT ((finding_type || chr(31) || subject_key) = ANY(sqlc.arg(keep)::text[]));

-- CROSS-MERCHANT: the merchants whose health findings may have changed since
-- the last hourly pass: payment attempts in the spike window, health findings
-- still open, unverified subscriptions, engine renewals past their earliest
-- allowance, provider operations that changed or aged past the stuck
-- threshold, and timed access windows that lapsed. Index probes per merchant;
-- ids in order after a cursor.
-- name: ListHealthMerchants :many
SELECT m.id FROM billing.merchants m
WHERE m.status = 'active' AND m.deleted_at IS NULL AND m.id > sqlc.arg(after_merchant_id)::uuid
  AND (EXISTS (SELECT 1 FROM billing.payment_attempts a WHERE a.merchant_id = m.id AND a.attempted_at > sqlc.arg(active_since)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.reconciliation_findings f WHERE f.merchant_id = m.id AND f.finding_type = ANY(sqlc.arg(finding_types)::text[])
               AND f.status IN ('reconcile_required', 'requires_review'))
    OR EXISTS (SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id = m.id AND s.status = 'unverified' AND s.deleted_at IS NULL)
    OR EXISTS (SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id = m.id AND s.collection_policy = 'engine'
               AND s.status IN ('active', 'past_due') AND s.deleted_at IS NULL AND s.current_period_ends_at <= sqlc.arg(held_before)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = m.id AND i.updated_at > sqlc.arg(active_since)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = m.id
               AND i.status IN ('pending', 'in_flight', 'failed_retryable', 'unknown_needs_verify')
               AND CASE WHEN i.status = 'pending' AND i.last_failure_reason IS NULL THEN i.next_attempt_at ELSE i.created_at END <= sqlc.arg(stuck_before)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.product_access e WHERE e.merchant_id = m.id AND e.deleted_at IS NULL
               AND LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) > sqlc.arg(lapsed_since)::timestamptz
               AND LEAST(COALESCE(e.ends_at, 'infinity'::timestamptz), COALESCE(e.revoked_at, 'infinity'::timestamptz)) <= sqlc.arg(now)::timestamptz))
ORDER BY m.id
LIMIT sqlc.arg(merchant_limit)::int;

-- name: SummarizeHeldEngineRenewals :one
-- LIFE life.renewal.held: engine renewals with no outcome past their allowance,
-- min(24h, max(2h, period/10)) after the paid period. Collection is stopped.
SELECT count(*)::int AS held,
       COALESCE(min(s.current_period_ends_at), sqlc.arg(now)::timestamptz)::timestamptz AS oldest_due_at
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.deleted_at IS NULL AND s.canceled_at IS NULL
  AND s.status = 'active' AND s.collection_policy = 'engine'
  AND s.current_period_ends_at > s.current_period_starts_at
  AND s.current_period_ends_at + LEAST(interval '24 hours', GREATEST(interval '2 hours',
      (s.current_period_ends_at - s.current_period_starts_at) / 10)) <= sqlc.arg(now)::timestamptz;

-- LIFE life.unverified.*: unverified subscriptions with the instant they became
-- unverified, oldest first, capped.
-- name: ListUnverifiedSubscriptions :many
SELECT s.id, s.psp_id, s.rail, s.unverified_reason::text AS unverified_reason,
       COALESCE(v.unverified_at, s.updated_at)::timestamptz AS unverified_at,
       COALESCE(v.reads, 0)::int AS reads, v.last_read_at
FROM billing.subscriptions s
LEFT JOIN billing.subscription_verifications v ON v.merchant_id = s.merchant_id AND v.subscription_id = s.id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
  AND s.deleted_at IS NULL
  AND s.status = 'unverified'
ORDER BY 5, s.id
LIMIT sqlc.arg(row_limit)::int;

-- LIFE life.dunning.funnel: live subscriptions by lifecycle state and the age of
-- the oldest unverified entry (0 when none).
-- name: CountSubscriptionFunnel :one
SELECT count(*) FILTER (WHERE s.status = 'active')::bigint AS active,
       count(*) FILTER (WHERE s.status = 'past_due')::bigint AS past_due,
       count(*) FILTER (WHERE s.status = 'awaiting_method')::bigint AS awaiting_method,
       count(*) FILTER (WHERE s.status = 'unverified')::bigint AS unverified,
       COALESCE(EXTRACT(EPOCH FROM (sqlc.arg(now)::timestamptz - min(COALESCE(v.unverified_at, s.updated_at)) FILTER (WHERE s.status = 'unverified'))), 0)::bigint AS oldest_unverified_age_seconds
FROM billing.subscriptions s
LEFT JOIN billing.subscription_verifications v ON v.merchant_id = s.merchant_id AND v.subscription_id = s.id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.deleted_at IS NULL
  AND s.status IN ('active', 'past_due', 'awaiting_method', 'unverified');

-- life.dunning.funnel: provider operations whose outcome is unknown (a charge
-- that may or may not have happened), with the oldest one's age.
-- name: CountUnknownOperations :one
SELECT count(*)::bigint AS open_count,
       COALESCE(EXTRACT(EPOCH FROM (sqlc.arg(now)::timestamptz - min(created_at))), 0)::bigint AS oldest_age_seconds
FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND status = 'unknown_needs_verify';

-- A LIFE repair's premise, re-checked under the row lock: a completed payment
-- for the subscription (at or after since, when given).
-- name: SubscriptionHasCompletedPayment :one
SELECT EXISTS (
    SELECT 1 FROM billing.payments p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND p.subscription_id = sqlc.arg(subscription_id)::uuid
      AND p.deleted_at IS NULL AND p.status = 'succeeded'
      AND (sqlc.narg(since)::timestamptz IS NULL OR p.purchased_at >= sqlc.narg(since)::timestamptz)
)::bool AS paid;

-- name: ListUnverifiedSubscriptionIDsIn :many
SELECT id FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
  AND status = 'unverified' AND deleted_at IS NULL
  AND collection_policy <> 'engine' AND rail_subscription_id IS NOT NULL;

-- CROSS-MERCHANT: route due verification ids. The workers read the owning PSP
-- and apply decisions inside each merchant's scope.
-- name: ListDueSubscriptionVerifications :many
SELECT v.merchant_id, v.subscription_id
FROM billing.subscription_verifications v
JOIN billing.subscriptions s ON s.merchant_id = v.merchant_id AND s.id = v.subscription_id
JOIN billing.merchants m ON m.id = v.merchant_id
WHERE COALESCE(v.last_read_at, v.unverified_at) <= sqlc.arg(read_before)::timestamptz
  AND m.status = 'active' AND m.deleted_at IS NULL
  AND s.status = 'unverified' AND s.deleted_at IS NULL
  AND s.collection_policy <> 'engine' AND s.rail_subscription_id IS NOT NULL
  AND s.rail IN ('nmi', 'stripe', 'ccbill')
ORDER BY COALESCE(v.last_read_at, v.unverified_at), v.merchant_id, v.subscription_id
LIMIT sqlc.arg(row_limit)::int;

-- CROSS-MERCHANT: route unverified rows no read has reached yet, what a
-- verifier missed while it was not listening.
-- name: ListUnreadSubscriptionVerifications :many
SELECT v.merchant_id, v.subscription_id
FROM billing.subscription_verifications v
JOIN billing.subscriptions s ON s.merchant_id = v.merchant_id AND s.id = v.subscription_id
JOIN billing.merchants m ON m.id = v.merchant_id
WHERE v.last_read_at IS NULL
  AND m.status = 'active' AND m.deleted_at IS NULL
  AND s.status = 'unverified' AND s.deleted_at IS NULL
  AND s.collection_policy <> 'engine' AND s.rail_subscription_id IS NOT NULL
  AND s.rail IN ('nmi', 'stripe', 'ccbill')
ORDER BY v.unverified_at, v.merchant_id, v.subscription_id
LIMIT sqlc.arg(row_limit)::int;

-- How many unverified NMI rows each of the merchant's NMI PSPs holds: each PSP
-- is read in bulk or row by row on its own count.
-- name: CountUnverifiedNMISubscriptionsByPSP :many
SELECT psp_id, count(*)::bigint AS rows FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND rail = 'nmi' AND status = 'unverified' AND deleted_at IS NULL
  AND collection_policy <> 'engine' AND rail_subscription_id IS NOT NULL
GROUP BY psp_id
ORDER BY psp_id;

-- name: ListUnverifiedSubscriptionIDsForPSP :many
SELECT id FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND status = 'unverified' AND deleted_at IS NULL
  AND collection_policy <> 'engine' AND rail_subscription_id IS NOT NULL
ORDER BY current_period_ends_at NULLS FIRST;

-- name: RecordSubscriptionVerificationReads :exec
UPDATE billing.subscription_verifications
SET reads = reads + 1, last_read_at = sqlc.arg(read_at)::timestamptz, last_error = sqlc.narg(last_error)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[]);

-- name: ListSubscriptionVaultRefs :many
SELECT s.id, pm.rail_customer_ref
FROM billing.subscriptions s
JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id AND pm.id = billing.subscription_payment_method_id(s.merchant_id, s.customer_id, s.payment_method_id, s.price_id, s.rail, s.collection_policy)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(ids)::uuid[]) AND s.deleted_at IS NULL;

-- Recorded charges (payments) and declines (attempts) a bulk pass decides from.
-- name: ListRecordedSubscriptionCharges :many
SELECT subscription_id, transaction_id::text AS transaction_id, 'succeeded'::text AS status,
       purchased_at::timestamptz AS occurred_at, amount::bigint AS amount, currency::text AS currency,
       ''::text AS response_code
FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND purchased_at >= sqlc.arg(since)::timestamptz AND status = 'succeeded' AND deleted_at IS NULL
UNION ALL
SELECT subscription_id, transaction_id::text, 'failed'::text, attempted_at::timestamptz, amount::bigint,
       COALESCE(currency, '')::text, COALESCE(response_code, '')::text
FROM billing.payment_attempts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND attempted_at >= sqlc.arg(since)::timestamptz AND outcome <> 'approved' AND transaction_id IS NOT NULL;

-- Resumes an interrupted bulk read, or starts one.
-- name: StartNMIBulkCheckpoint :one
INSERT INTO billing.nmi_bulk_checkpoints (merchant_id, psp_id, window_starts_at, window_ends_at, next_page, started_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(window_starts_at)::timestamptz,
        sqlc.arg(window_ends_at)::timestamptz, 1, sqlc.arg(window_ends_at)::timestamptz)
ON CONFLICT (merchant_id, psp_id) DO UPDATE SET merchant_id = EXCLUDED.merchant_id
RETURNING window_starts_at, window_ends_at, next_page;

-- name: SetNMIBulkCheckpointPage :exec
UPDATE billing.nmi_bulk_checkpoints SET next_page = sqlc.arg(next_page)::bigint
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: DeleteNMIBulkCheckpoint :exec
DELETE FROM billing.nmi_bulk_checkpoints
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: AutoResolveFindingBySubject :exec
UPDATE billing.reconciliation_findings
SET status = 'fixed', resolution = 'auto_vanished', resolved_at = now(),
    notified_at = NULL, notified_severity = NULL, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND subject_key = sqlc.arg(subject_key)::text
  AND status IN ('reconcile_required', 'requires_review');

-- The PSP's subscriptions whose imported provider schedule is unresolved,
-- each named by its open life.import.schedule_unresolved finding; keyset
-- paged by subject.
-- name: ListUnresolvedScheduleSubscriptions :many
SELECT f.id AS finding_id, f.subject_key, s.id AS subscription_id
FROM billing.reconciliation_findings f
JOIN billing.subscriptions s ON s.merchant_id = f.merchant_id AND s.id = substr(f.subject_key, 14)::uuid
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.finding_type = 'life.import.schedule_unresolved'
  AND f.psp_id IS NULL AND f.status IN ('reconcile_required', 'requires_review')
  AND f.subject_key > sqlc.arg(after)::text AND s.psp_id = sqlc.arg(psp_id)::uuid AND s.deleted_at IS NULL
ORDER BY f.subject_key
LIMIT sqlc.arg(row_limit)::int;

-- Open unresolved-receipt findings of the named subscriptions on one PSP.
-- name: ListUnresolvedReceiptFindings :many
SELECT id, substr(subject_key, 9)::text AS transaction_id, (evidence->>'subscription_id')::text AS subscription_id
FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = 'pull.bill.unresolved' AND psp_id = sqlc.arg(psp_id)::uuid
  AND status IN ('reconcile_required', 'requires_review')
  AND evidence->>'subscription_id' = ANY(sqlc.arg(subscription_ids)::text[])
ORDER BY subject_key
LIMIT sqlc.arg(row_limit)::int;

-- name: ListPullCorrections :many
-- The import's open proposals its Apply approves: recorded charges and cards,
-- renewals and period ends, and corrections that keep access, none a person
-- ever dismissed. Corrections go first: a charge is placed on the schedule a
-- correction accepts.
SELECT id FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND pull_id = sqlc.arg(pull_id)::uuid
  AND status IN ('reconcile_required', 'requires_review') AND dismissed_at IS NULL AND (
    change->>'kind' IN ('record_charge', 'update_card')
    OR change->>'kind' = 'adopt_subscription' AND change->'to'->>'transition' IN ('renew', 'adopt_period_end')
    OR change->>'kind' = 'correct_subscription' AND NOT COALESCE((change->'effects'->>'ends_access')::boolean, false))
ORDER BY change->>'kind' = 'correct_subscription' DESC, created_at, id;

-- name: FlipPSPImportBasis :execrows
-- Apply hands to the provider's evidence the held subscriptions a host book
-- landed, at the row version the import read: one statement, so a row moved
-- meanwhile is left.
UPDATE billing.subscriptions s SET facts_authority = 'provider'
FROM billing.psp_import_basis b JOIN billing.psp_imports i ON i.merchant_id = b.merchant_id AND i.id = b.import_id
WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.import_id = sqlc.arg(import_id)::uuid
  AND s.merchant_id = b.merchant_id AND s.id = b.subscription_id
  AND s.row_version = b.row_version AND s.facts_authority = 'host' AND s.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM billing.psp_import_records r
      WHERE r.merchant_id = b.merchant_id AND r.import_id = b.import_id AND r.kind = 'subscription'
        AND r.state = 'held' AND billing.rail_subscription_key(i.rail, r.ref) = s.rail_subscription_key);

-- name: TakeProviderFacts :execrows
-- The provider's evidence now owns these subscriptions: a host book skips them.
UPDATE billing.subscriptions SET facts_authority = 'provider'
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND facts_authority = 'host';

-- name: CorrectSubscriptionStart :exec
-- A correction adopts the provider's start date (first_seen_at goes with an
-- unknown one).
UPDATE billing.subscriptions SET started_at = sqlc.arg(started_at)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- derive.grant_effect.mismatch (window direction): a live window that starts
-- before its grant or ends after it. Every writer copies the grant's dates or
-- narrows them, so the wider part has no grant behind it. A window outside
-- its grant altogether has no trustworthy dates and goes to an operator.
-- Terminated grants are derive.grant_effect.excess's. NULL customer_id =
-- merchant-wide.
-- name: ListAccessWindowsWiderThanGrant :many
SELECT pa.id AS access_id, pa.customer_id, pa.product_id, pa.grant_id,
       pa.starts_at, pa.ends_at, COALESCE(g.starts_at, g.first_seen_at)::timestamptz AS grant_starts_at, g.ends_at AS grant_ends_at,
       ((g.ends_at IS NULL OR pa.starts_at < g.ends_at) AND (pa.ends_at IS NULL OR COALESCE(g.starts_at, g.first_seen_at) < pa.ends_at))::boolean AS overlaps
FROM billing.product_access pa
JOIN billing.grants g ON g.merchant_id = pa.merchant_id AND g.customer_id = pa.customer_id AND g.id = pa.grant_id
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR pa.customer_id = sqlc.narg(customer_id)::uuid)
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(now)::timestamptz)
  AND (pa.starts_at < COALESCE(g.starts_at, g.first_seen_at) OR g.ends_at IS NOT NULL AND (pa.ends_at IS NULL OR pa.ends_at > g.ends_at))
  AND NOT EXISTS (
      SELECT 1 FROM billing.grants t
      WHERE t.merchant_id = g.merchant_id AND t.supersedes_id = g.id
        AND t.event IN ('revoke', 'expire', 'supersede'))
ORDER BY pa.created_at, pa.id
LIMIT sqlc.arg(row_limit)::int;
