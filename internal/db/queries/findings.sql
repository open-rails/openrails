-- Findings are incidents: one row per cause, keyed by (merchant, finding_type,
-- psp_id, cause_key), the records it affects in finding_subjects, and an
-- episode per opening. internal/findings raises, clears and resolves them,
-- keeps subject_count and closes a finding with its last record.

-- name: LockFindings :exec
-- Locks findings in id order, before any of their records.
SELECT id FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(finding_ids)::uuid[])
ORDER BY id
FOR UPDATE;

-- name: LockObservationFindings :exec
-- Locks, in id order, the finding of an observation's cause and every finding
-- of its type holding its record open, before Raise touches any record.
SELECT f.id FROM billing.reconciliation_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.id IN (
    SELECT id FROM billing.reconciliation_findings
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
      AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND cause_key = sqlc.arg(cause_key)::text
    UNION
    SELECT finding_id FROM billing.finding_subjects
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
      AND subject_key = sqlc.arg(subject_key)::text AND cleared_at IS NULL)
ORDER BY f.id
FOR UPDATE;

-- name: ClearSelectedFindingSubjects :many
-- Clear only records still open and unchanged after their findings were locked.
UPDATE billing.finding_subjects s
SET cleared_at = now(), updated_at = now()
FROM unnest(sqlc.arg(finding_ids)::uuid[], sqlc.arg(subject_keys)::text[], sqlc.arg(last_seen_ats)::timestamptz[]) AS selected (finding_id, subject_key, last_seen_at)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.finding_id = selected.finding_id
  AND s.subject_key = selected.subject_key AND s.last_seen_at = selected.last_seen_at AND s.cleared_at IS NULL
RETURNING s.*;

-- name: UpsertReconciliationFinding :one
-- Opens, or observes again, the finding of a cause. A closed finding opens a
-- new episode whose alert is pending (the sweep sends it after the digest
-- window);
-- a dismissed or foreign proposal stays so while its evidence is unchanged.
-- An aggregate finding keeps the gravest status of its episode, so one record
-- repaired as it was seen never closes the others; a finding of one subject
-- takes the status it is seen with.
INSERT INTO billing.reconciliation_findings AS f (
    merchant_id, finding_type, cause_key, last_subject_key, severity, status,
    recommended_action, evidence, resolved_at, resolution,
    first_seen_run, last_seen_run, psp_id, rail, change, source, evidence_digest, import_id, alert_pending_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(finding_type)::text, sqlc.arg(cause_key)::text, sqlc.arg(subject_key)::text,
    sqlc.arg(severity)::text, sqlc.arg(status)::text, sqlc.narg(recommended_action)::text,
    sqlc.narg(evidence)::jsonb,
    CASE WHEN sqlc.arg(status)::text = 'auto_fixed' THEN now() END,
    CASE WHEN sqlc.arg(status)::text = 'auto_fixed' THEN 'enforced' END,
    sqlc.narg(run_id)::uuid, sqlc.narg(run_id)::uuid, sqlc.narg(psp_id)::uuid,
    -- A finding on a PSP carries its rail (the psps FK checks they agree).
    (SELECT p.rail FROM billing.psps p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.narg(psp_id)::uuid),
    sqlc.narg(change)::jsonb, sqlc.narg(source)::text, sqlc.narg(evidence_digest)::text, sqlc.narg(import_id)::uuid,
    CASE WHEN sqlc.arg(status)::text = 'requires_review' THEN now() END
)
ON CONFLICT (merchant_id, finding_type, psp_id, cause_key) DO UPDATE SET
    import_id = COALESCE(EXCLUDED.import_id, f.import_id),
    -- An open aggregate keeps the gravest severity of its episode.
    severity = CASE
        WHEN f.status IN ('reconcile_required', 'requires_review') AND sqlc.arg(aggregate)::boolean
             AND array_position(ARRAY['critical', 'high', 'medium', 'low'], f.severity) < array_position(ARRAY['critical', 'high', 'medium', 'low'], EXCLUDED.severity) THEN f.severity
        ELSE EXCLUDED.severity
    END,
    status = CASE
        WHEN f.status = 'ignored' AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') THEN f.status
        WHEN f.status IN ('reconcile_required', 'requires_review') AND sqlc.arg(aggregate)::boolean
            THEN CASE WHEN EXCLUDED.status = 'requires_review' THEN 'requires_review' ELSE f.status END
        ELSE EXCLUDED.status
    END,
    recommended_action = EXCLUDED.recommended_action,
    evidence = CASE
        WHEN f.status = 'ignored' AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest) THEN f.evidence
        ELSE EXCLUDED.evidence
    END,
    change = CASE
        WHEN f.status = 'ignored' AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest) THEN f.change
        ELSE EXCLUDED.change
    END,
    evidence_digest = CASE
        WHEN f.status = 'ignored' AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest) THEN f.evidence_digest
        ELSE EXCLUDED.evidence_digest
    END,
    source = COALESCE(EXCLUDED.source, f.source),
    -- Seen as repaired: a closed finding, or one of one subject, closes as
    -- enforced; an open aggregate stays open.
    resolved_at = CASE
        WHEN f.status = 'ignored' AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') THEN f.resolved_at
        WHEN EXCLUDED.status = 'auto_fixed' AND NOT (f.status IN ('reconcile_required', 'requires_review') AND sqlc.arg(aggregate)::boolean) THEN now()
    END,
    resolution = CASE
        WHEN f.status = 'ignored' AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') THEN f.resolution
        WHEN EXCLUDED.status = 'auto_fixed' AND NOT (f.status IN ('reconcile_required', 'requires_review') AND sqlc.arg(aggregate)::boolean) THEN 'enforced'
    END,
    -- The previous resolver and approval run belong to the episode they closed.
    resolved_by = CASE
        WHEN f.status = 'ignored' AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') THEN f.resolved_by
    END,
    approval_run_id = NULL,
    -- A closed finding seen open again is a new episode: unacknowledged,
    -- unalerted, its alert pending.
    episode = CASE
        WHEN f.status NOT IN ('reconcile_required', 'requires_review', 'ignored') AND EXCLUDED.status IN ('reconcile_required', 'requires_review') THEN f.episode + 1
        WHEN f.status = 'ignored' AND NOT (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') AND EXCLUDED.status IN ('reconcile_required', 'requires_review') THEN f.episode + 1
        ELSE f.episode
    END,
    opened_at = CASE
        WHEN f.status NOT IN ('reconcile_required', 'requires_review', 'ignored') AND EXCLUDED.status IN ('reconcile_required', 'requires_review') THEN now()
        WHEN f.status = 'ignored' AND NOT (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') AND EXCLUDED.status IN ('reconcile_required', 'requires_review') THEN now()
        ELSE f.opened_at
    END,
    previous_resolved_at = CASE
        WHEN f.status NOT IN ('reconcile_required', 'requires_review') AND NOT (f.status = 'ignored' AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign'))
             AND EXCLUDED.status IN ('reconcile_required', 'requires_review') THEN f.resolved_at
        ELSE f.previous_resolved_at
    END,
    -- An episode alerts when it opens needing a person, when it comes to need
    -- one before it alerted, and again when it grows graver than it alerted.
    alert_pending_at = CASE
        WHEN f.status = 'ignored' AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') THEN f.alert_pending_at
        WHEN EXCLUDED.status <> 'requires_review' THEN f.alert_pending_at
        WHEN f.status NOT IN ('reconcile_required', 'requires_review') THEN now()
        WHEN f.status = 'reconcile_required' AND f.notified_episode IS DISTINCT FROM f.episode THEN COALESCE(f.alert_pending_at, now())
        WHEN f.notified_episode = f.episode
             AND array_position(ARRAY['critical', 'high', 'medium', 'low'], EXCLUDED.severity) < array_position(ARRAY['critical', 'high', 'medium', 'low'], COALESCE(f.notified_severity, 'low')) THEN COALESCE(f.alert_pending_at, now())
        ELSE f.alert_pending_at
    END,
    last_subject_key = EXCLUDED.last_subject_key,
    last_seen_run = COALESCE(EXCLUDED.last_seen_run, f.last_seen_run),
    last_seen_at = now(),
    updated_at = now()
-- A finding an import raised is the import's: a writer naming none leaves it
-- (defer_to_pull), and gets no row back.
WHERE NOT (sqlc.arg(defer_to_pull)::boolean AND f.import_id IS NOT NULL)
RETURNING *;

-- name: UpsertFindingSubject :exec
-- Records one affected record of a finding, open or cleared as its finding
-- is. A record seen again is open again. The caller locks all affected findings
-- in id order before touching records, then recounts (RecountFindingSubjects).
INSERT INTO billing.finding_subjects AS s (merchant_id, finding_id, finding_type, subject_key, last_seen_at, cleared_at, evidence)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(finding_id)::uuid, sqlc.arg(finding_type)::text, sqlc.arg(subject_key)::text, now(),
        CASE WHEN sqlc.arg(cleared)::boolean THEN now() END, sqlc.narg(evidence)::jsonb)
ON CONFLICT (merchant_id, finding_id, subject_key) DO UPDATE SET
    last_seen_at = now(),
    cleared_at = CASE WHEN sqlc.arg(cleared)::boolean THEN COALESCE(s.cleared_at, now()) END,
    dismissed_at = CASE WHEN sqlc.arg(cleared)::boolean THEN s.dismissed_at END,
    dismissed_by = CASE WHEN sqlc.arg(cleared)::boolean THEN s.dismissed_by END,
    evidence = COALESCE(EXCLUDED.evidence, s.evidence),
    updated_at = now();

-- name: ListFindingSubjectToClear :many
-- Select open records of this type and key to clear after locking their findings.
SELECT * FROM billing.finding_subjects
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND subject_key = sqlc.arg(subject_key)::text AND cleared_at IS NULL;

-- name: ListFindingSubjectsToClear :many
-- Select open records of one type and the given keys to clear.
SELECT * FROM billing.finding_subjects
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND subject_key = ANY(sqlc.arg(subject_keys)::text[]) AND cleared_at IS NULL;

-- name: ClearFindingSubjectOf :many
-- One record of one finding clears.
UPDATE billing.finding_subjects SET cleared_at = now(), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid
  AND subject_key = sqlc.arg(subject_key)::text AND cleared_at IS NULL
RETURNING *;

-- name: ClearClosedFindingSubjects :many
-- The open records of findings that closed clear with them.
UPDATE billing.finding_subjects SET cleared_at = now(), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = ANY(sqlc.arg(finding_ids)::uuid[]) AND cleared_at IS NULL
RETURNING *;

-- name: ShiftFindingSubjectCounts :exec
-- Moves each finding's open-record count by its delta; an open finding whose
-- count reaches zero closes (auto_vanished). The caller already holds all
-- affected finding locks, taken in id order before touching records.
UPDATE billing.reconciliation_findings f
   SET subject_count = f.subject_count + d.delta,
       status = CASE WHEN f.subject_count + d.delta = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN 'fixed' ELSE f.status END,
       resolution = CASE WHEN f.subject_count + d.delta = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN 'auto_vanished' ELSE f.resolution END,
       resolved_at = CASE WHEN f.subject_count + d.delta = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN now() ELSE f.resolved_at END,
       alert_pending_at = CASE WHEN f.subject_count + d.delta = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN NULL ELSE f.alert_pending_at END,
       updated_at = now()
  FROM unnest(sqlc.arg(finding_ids)::uuid[], sqlc.arg(deltas)::int[]) AS d (finding_id, delta)
 WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.id = d.finding_id AND d.delta <> 0;

-- name: RecountFindingSubjects :exec
-- Sets each finding's open-record count from its records. The caller holds
-- findings' row locks, taken in id order before touching records, so this
-- snapshot sees every committed record write; an open finding at zero closes.
UPDATE billing.reconciliation_findings f
   SET subject_count = c.n,
       status = CASE WHEN c.n = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN 'fixed' ELSE f.status END,
       resolution = CASE WHEN c.n = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN 'auto_vanished' ELSE f.resolution END,
       resolved_at = CASE WHEN c.n = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN now() ELSE f.resolved_at END,
       alert_pending_at = CASE WHEN c.n = 0 AND f.status IN ('reconcile_required', 'requires_review') THEN NULL ELSE f.alert_pending_at END,
       updated_at = now()
  FROM (SELECT i.id, (SELECT count(*) FROM billing.finding_subjects s
                       WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.finding_id = i.id AND s.cleared_at IS NULL)::int AS n
          FROM unnest(sqlc.arg(finding_ids)::uuid[]) AS i (id)) c
 WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.id = c.id AND f.subject_count <> c.n;

-- name: AttributeFindingClose :exec
-- A person cleared the last record of findings this transaction closed: the
-- close is theirs.
UPDATE billing.reconciliation_findings
   SET resolution = 'admin_fixed', resolved_by = sqlc.arg(resolved_by)::text, operator_notes = sqlc.narg(operator_notes)::text
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(finding_ids)::uuid[])
   AND status = 'fixed' AND resolution = 'auto_vanished' AND resolved_at = now();

-- name: ResolveFindingCause :many
-- A cause that no longer holds closes with every record it holds
-- (findings.Closed clears them); its next episode alerts again.
UPDATE billing.reconciliation_findings
   SET status = 'fixed', resolution = 'auto_vanished', resolved_at = now(), alert_pending_at = NULL, updated_at = now()
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
   AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND cause_key = sqlc.arg(cause_key)::text
   AND status IN ('reconcile_required', 'requires_review')
RETURNING id;

-- name: ListFindingSubjects :many
-- A finding's affected records, the open ones unless include_cleared, in key
-- order after a cursor.
SELECT * FROM billing.finding_subjects
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid
  AND (sqlc.arg(include_cleared)::boolean OR cleared_at IS NULL)
  AND subject_key > sqlc.arg(after)::text
ORDER BY subject_key
LIMIT sqlc.arg(row_limit)::int;

-- name: AcknowledgeFindings :many
-- A person acknowledges the current episode of open findings: they leave the
-- bell and alert no more this episode. A new episode needs its own.
UPDATE billing.reconciliation_findings
   SET acknowledged_episode = episode, acknowledged_at = sqlc.arg(now)::timestamptz, acknowledged_by = sqlc.arg(actor)::text,
       updated_at = sqlc.arg(now)::timestamptz
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
   AND status IN ('reconcile_required', 'requires_review')
RETURNING *;

-- name: SnoozeFindings :many
-- A person snoozes the current episode of open findings until a time (none
-- wakes it): hidden from the bell and the queue until then, unless it grows
-- graver or a new episode opens. An alert not yet sent waits for the end
-- (the sweep reschedules it).
UPDATE billing.reconciliation_findings
   SET snoozed_until = sqlc.narg(until)::timestamptz, snoozed_episode = episode, snoozed_severity = severity,
       snoozed_by = sqlc.arg(actor)::text,
       updated_at = sqlc.arg(now)::timestamptz
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
   AND status IN ('reconcile_required', 'requires_review')
RETURNING *;

-- name: CountFindingsNeedingAttention :one
-- What the bell counts: open findings of the given (issue) types that need a
-- person, unacknowledged and not snoozed at now.
SELECT count(*)::bigint AS total,
       count(*) FILTER (WHERE f.severity IN ('critical', 'high'))::bigint AS urgent
FROM billing.reconciliation_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.status = 'requires_review'
  AND f.finding_type = ANY(sqlc.arg(finding_types)::text[])
  AND f.acknowledged_episode IS DISTINCT FROM f.episode
  AND NOT COALESCE(f.snoozed_until > sqlc.arg(now)::timestamptz AND f.snoozed_episode = f.episode
           AND (f.snoozed_severity IS NULL
                OR array_position(ARRAY['critical', 'high', 'medium', 'low'], f.severity) >= array_position(ARRAY['critical', 'high', 'medium', 'low'], f.snoozed_severity)), false);

-- name: ListDueFindingAlerts :many
-- CROSS-MERCHANT: findings whose alert has been pending for the digest
-- window, oldest first.
SELECT merchant_id, id FROM billing.reconciliation_findings
WHERE alert_pending_at <= now() - make_interval(secs => sqlc.arg(window_seconds)::double precision)
ORDER BY alert_pending_at, merchant_id, id
LIMIT sqlc.arg(row_limit)::int;

-- name: GetDueFindingAlert :one
SELECT * FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND alert_pending_at <= now() - make_interval(secs => sqlc.arg(window_seconds)::double precision);

-- name: LockPendingFindingAlertGroup :many
-- Lock the pending group in the same order as raisers lock findings.
SELECT * FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND alert_pending_at IS NOT NULL
ORDER BY id
FOR UPDATE SKIP LOCKED;

-- name: ListCurrentFindingAlertBatch :many
SELECT * FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
  AND status = 'requires_review' AND notified_episode = episode
  AND acknowledged_episode IS DISTINCT FROM episode
  AND NOT COALESCE(snoozed_until > sqlc.arg(now)::timestamptz AND snoozed_episode = episode
           AND (snoozed_severity IS NULL
                OR array_position(ARRAY['critical', 'high', 'medium', 'low'], severity) >= array_position(ARRAY['critical', 'high', 'medium', 'low'], snoozed_severity)), false)
ORDER BY id;

-- name: LockDueFindingAlert :one
SELECT * FROM billing.reconciliation_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND alert_pending_at <= now() - make_interval(secs => sqlc.arg(window_seconds)::double precision)
FOR UPDATE SKIP LOCKED;

-- name: SettleFindingAlert :exec
-- The sweep's decision on a due alert: claim the episode (and its severity)
-- as alerted, carry a flapped episode's acknowledgement, and keep it pending
-- (until a snooze's end) or settle it.
UPDATE billing.reconciliation_findings
   SET alert_pending_at = sqlc.narg(pending_at)::timestamptz,
       notified_episode = CASE WHEN sqlc.arg(claim)::boolean THEN episode ELSE notified_episode END,
       notified_severity = CASE WHEN sqlc.arg(claim)::boolean THEN severity ELSE notified_severity END,
       notified_at = CASE WHEN sqlc.arg(sent)::boolean THEN sqlc.arg(now)::timestamptz ELSE notified_at END,
       acknowledged_episode = CASE WHEN sqlc.arg(carry_ack)::boolean THEN episode ELSE acknowledged_episode END
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: ListFindingQueue :many
-- The operator work list: open findings of the given types (a class's)
-- unless a status is named, snoozed ones only when asked, most severe first,
-- then oldest; keyset-paged.
SELECT * FROM billing.reconciliation_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid
  AND f.finding_type = ANY(sqlc.arg(finding_types)::text[])
  AND (CASE
         WHEN sqlc.narg(status)::text IS NULL THEN f.status IN ('reconcile_required', 'requires_review')
         ELSE f.status = sqlc.narg(status)::text
       END)
  AND (sqlc.narg(severity)::text IS NULL OR f.severity = sqlc.narg(severity)::text)
  AND (sqlc.narg(psp_id)::uuid IS NULL OR f.psp_id = sqlc.narg(psp_id)::uuid)
  AND (sqlc.arg(include_snoozed)::boolean
       OR NOT COALESCE(f.snoozed_until > sqlc.arg(now)::timestamptz AND f.snoozed_episode = f.episode
               AND (f.snoozed_severity IS NULL
                    OR array_position(ARRAY['critical', 'high', 'medium', 'low'], f.severity) >= array_position(ARRAY['critical', 'high', 'medium', 'low'], f.snoozed_severity)), false))
  AND (sqlc.narg(after_rank)::int IS NULL
       OR (CASE f.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END, f.created_at, f.id)
          > (sqlc.narg(after_rank)::int, sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY CASE f.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END,
         f.created_at, f.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListOpenFindingSubjectKeys :many
-- The open records of a type: a threshold check holds those it already
-- raised to its lower clear line.
SELECT subject_key FROM billing.finding_subjects
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text AND cleared_at IS NULL
ORDER BY subject_key;

-- name: GetOpenFindingSubject :one
SELECT * FROM billing.finding_subjects
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid
  AND subject_key = sqlc.arg(subject_key)::text AND cleared_at IS NULL;

-- name: GetFindingSubjectByType :one
-- A record of a type by its key, on whichever of the type's findings holds it:
-- an open one, else the one last seen.
SELECT * FROM billing.finding_subjects
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND subject_key = sqlc.arg(subject_key)::text
ORDER BY cleared_at IS NULL DESC, last_seen_at DESC
LIMIT 1;

-- name: FindingSubjectRecorded :one
-- Whether a record was ever raised on a finding of the type, open or cleared.
SELECT EXISTS (SELECT 1 FROM billing.finding_subjects
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
      AND subject_key = sqlc.arg(subject_key)::text)::boolean AS recorded;

-- name: ClearFindingSubjectElsewhere :many
-- A record of a named cause has one cause: it clears from the type's other
-- findings when raised on one.
UPDATE billing.finding_subjects SET cleared_at = now(), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND subject_key = sqlc.arg(subject_key)::text AND finding_id <> sqlc.arg(finding_id)::uuid AND cleared_at IS NULL
RETURNING *;

-- name: ListOpenFindingSubjectsOnPSP :many
-- The open records of a type's findings on one PSP.
SELECT s.subject_key FROM billing.finding_subjects s
JOIN billing.reconciliation_findings f ON f.merchant_id = s.merchant_id AND f.id = s.finding_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.finding_type = sqlc.arg(finding_type)::text
  AND f.psp_id = sqlc.arg(psp_id)::uuid AND s.cleared_at IS NULL
ORDER BY s.subject_key;

-- name: ListSettledImportRecords :many
-- Select records of the merchant's import findings whose subscription's import
-- record no longer holds the state the finding names (unresolved, conflict).
SELECT fs.* FROM billing.finding_subjects fs
WHERE fs.merchant_id = sqlc.arg(merchant_id)::uuid
  AND fs.finding_type IN ('import.subscription.unreadable', 'import.subscription.conflict')
  AND fs.cleared_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM billing.import_records r
      WHERE r.merchant_id = fs.merchant_id AND r.kind = 'subscription' AND r.object_id IS NOT NULL
        AND 'subscription:' || r.object_id::text = fs.subject_key
        AND r.state = CASE fs.finding_type WHEN 'import.subscription.unreadable' THEN 'unresolved' ELSE 'conflict' END);

-- name: DismissFindingSubject :many
-- A person dismisses one open record of a finding: it clears as theirs.
-- Only proposals stay dismissed when seen again (SeeDismissedFindingSubject).
UPDATE billing.finding_subjects
SET cleared_at = now(), dismissed_at = now(), dismissed_by = sqlc.arg(dismissed_by)::text, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid
  AND subject_key = sqlc.arg(subject_key)::text AND cleared_at IS NULL
RETURNING *;

-- name: SeeDismissedFindingSubject :many
-- A proposal record a person dismissed, of the cause's finding, seen again:
-- it and its finding are seen now, so the dismissal outlives the finding's
-- retention while its subject persists. Raise calls this only for proposals.
-- No row: the subject is not dismissed.
WITH seen AS (
    UPDATE billing.finding_subjects s SET last_seen_at = now()
    FROM billing.reconciliation_findings f
    WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.finding_type = sqlc.arg(finding_type)::text
      AND f.psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND f.cause_key = sqlc.arg(cause_key)::text
      AND s.merchant_id = f.merchant_id AND s.finding_id = f.id
      AND s.subject_key = sqlc.arg(subject_key)::text AND s.dismissed_at IS NOT NULL
    RETURNING s.finding_id
)
UPDATE billing.reconciliation_findings f SET last_seen_at = GREATEST(f.last_seen_at, now())
FROM seen
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.id = seen.finding_id
RETURNING f.*;
