-- Findings are incidents: one row per cause, keyed by (merchant, finding_type,
-- psp_id, cause_key), the records it affects in operator_finding_records, and an
-- episode per opening. A finding is open while resolved_at is NULL; its count
-- and latest record are read from its records. internal/findings raises,
-- clears and resolves them and closes a finding with its last record.

-- name: LockFindings :exec
-- Locks findings in id order, before any of their records.
SELECT id FROM billing.operator_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(finding_ids)::uuid[])
ORDER BY id
FOR UPDATE;

-- name: LockObservationFindings :exec
-- Locks, in id order, the finding of an observation's cause and every finding
-- of its type holding its record open, before Raise touches any record.
SELECT f.id FROM billing.operator_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.id IN (
    SELECT id FROM billing.operator_findings
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
      AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND cause_key = sqlc.arg(cause_key)::text
    UNION
    SELECT finding_id FROM billing.operator_finding_records
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
      AND subject_key = sqlc.arg(subject_key)::text AND cleared_at IS NULL)
ORDER BY f.id
FOR UPDATE;

-- name: ClearSelectedFindingSubjects :many
-- Clear only records still open and unchanged after their findings were locked.
UPDATE billing.operator_finding_records s
SET cleared_at = now(), updated_at = now()
FROM unnest(sqlc.arg(finding_ids)::uuid[], sqlc.arg(subject_keys)::text[], sqlc.arg(last_seen_ats)::timestamptz[]) AS selected (finding_id, subject_key, last_seen_at)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.finding_id = selected.finding_id
  AND s.subject_key = selected.subject_key AND s.last_seen_at = selected.last_seen_at AND s.cleared_at IS NULL
RETURNING s.*;

-- name: UpsertReconciliationFinding :one
-- Opens, or observes again, the finding of a cause. A closed finding opens a
-- new episode whose alert is pending (the sweep sends it after the digest
-- window); a dismissed or foreign proposal stays so while its evidence is
-- unchanged (muted below). An aggregate finding keeps the gravest severity of
-- its episode and needs a person once any record did, so one record repaired
-- as it was seen never closes the others; a finding of one subject takes what
-- it is seen with. status is requires_review, reconcile_required or auto_fixed
-- (repaired as it was seen).
INSERT INTO billing.operator_findings AS f (
    merchant_id, finding_type, cause_key, severity, requires_review,
    recommended_action, evidence, resolved_at, resolution,
    last_seen_run, psp_id, rail, change, source, evidence_digest, import_id, alert_pending_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(finding_type)::text, sqlc.arg(cause_key)::text,
    sqlc.arg(severity)::text, sqlc.arg(status)::text = 'requires_review', sqlc.narg(recommended_action)::text,
    sqlc.narg(evidence)::jsonb,
    CASE WHEN sqlc.arg(status)::text = 'auto_fixed' THEN now() END,
    CASE WHEN sqlc.arg(status)::text = 'auto_fixed' THEN 'enforced' END,
    sqlc.narg(run_id)::uuid, sqlc.narg(psp_id)::uuid,
    -- A finding on a PSP carries its rail (the psps FK checks they agree).
    (SELECT p.rail FROM billing.psps p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.narg(psp_id)::uuid),
    sqlc.narg(change)::jsonb, sqlc.narg(source)::text, sqlc.narg(evidence_digest)::text, sqlc.narg(import_id)::uuid,
    CASE WHEN sqlc.arg(status)::text = 'requires_review' THEN now() END
)
ON CONFLICT (merchant_id, finding_type, psp_id, cause_key) DO UPDATE SET
    import_id = COALESCE(EXCLUDED.import_id, f.import_id),
    -- An open aggregate keeps the gravest severity of its episode.
    severity = CASE
        WHEN f.resolved_at IS NULL AND sqlc.arg(aggregate)::boolean
             AND array_position(ARRAY['critical', 'high', 'medium', 'low'], f.severity) < array_position(ARRAY['critical', 'high', 'medium', 'low'], EXCLUDED.severity) THEN f.severity
        ELSE EXCLUDED.severity
    END,
    requires_review = CASE
        WHEN f.resolution IN ('dismissed', 'foreign') AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') THEN f.requires_review
        WHEN f.resolved_at IS NULL AND sqlc.arg(aggregate)::boolean THEN f.requires_review OR EXCLUDED.requires_review
        ELSE EXCLUDED.requires_review
    END,
    recommended_action = EXCLUDED.recommended_action,
    evidence = CASE
        WHEN f.resolution IN ('dismissed', 'foreign') AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest) THEN f.evidence
        ELSE EXCLUDED.evidence
    END,
    change = CASE
        WHEN f.resolution IN ('dismissed', 'foreign') AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest) THEN f.change
        ELSE EXCLUDED.change
    END,
    evidence_digest = CASE
        WHEN f.resolution IN ('dismissed', 'foreign') AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest) THEN f.evidence_digest
        ELSE EXCLUDED.evidence_digest
    END,
    source = COALESCE(EXCLUDED.source, f.source),
    -- Seen as repaired: a closed finding, or one of one subject, closes as
    -- enforced; an open aggregate stays open.
    resolved_at = CASE
        WHEN f.resolution IN ('dismissed', 'foreign') AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') THEN f.resolved_at
        WHEN sqlc.arg(status)::text = 'auto_fixed' AND NOT (f.resolved_at IS NULL AND sqlc.arg(aggregate)::boolean) THEN now()
    END,
    resolution = CASE
        WHEN f.resolution IN ('dismissed', 'foreign') AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') THEN f.resolution
        WHEN sqlc.arg(status)::text = 'auto_fixed' AND NOT (f.resolved_at IS NULL AND sqlc.arg(aggregate)::boolean) THEN 'enforced'
    END,
    -- The previous resolver and approval run belong to the episode they closed.
    resolved_by = CASE
        WHEN f.resolution IN ('dismissed', 'foreign') AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') THEN f.resolved_by
    END,
    approval_run_id = NULL,
    -- A closed finding seen open again is a new episode: unacknowledged,
    -- unalerted, its alert pending.
    episode = CASE
        WHEN f.resolved_at IS NOT NULL AND sqlc.arg(status)::text <> 'auto_fixed'
             AND NOT (f.resolution IN ('dismissed', 'foreign') AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign')) THEN f.episode + 1
        ELSE f.episode
    END,
    opened_at = CASE
        WHEN f.resolved_at IS NOT NULL AND sqlc.arg(status)::text <> 'auto_fixed'
             AND NOT (f.resolution IN ('dismissed', 'foreign') AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign')) THEN now()
        ELSE f.opened_at
    END,
    previous_resolved_at = CASE
        WHEN f.resolved_at IS NOT NULL AND sqlc.arg(status)::text <> 'auto_fixed'
             AND NOT (f.resolution IN ('dismissed', 'foreign') AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign')) THEN f.resolved_at
        ELSE f.previous_resolved_at
    END,
    -- An episode alerts when it opens needing a person, when it comes to need
    -- one before it alerted, and again when it grows graver than it alerted.
    alert_pending_at = CASE
        WHEN f.resolution IN ('dismissed', 'foreign') AND (EXCLUDED.evidence_digest IS NULL OR f.evidence_digest IS NOT DISTINCT FROM EXCLUDED.evidence_digest OR f.resolution = 'foreign') THEN f.alert_pending_at
        WHEN sqlc.arg(status)::text <> 'requires_review' THEN f.alert_pending_at
        WHEN f.resolved_at IS NOT NULL THEN now()
        WHEN NOT f.requires_review AND f.notified_episode IS DISTINCT FROM f.episode THEN COALESCE(f.alert_pending_at, now())
        WHEN f.notified_episode = f.episode
             AND array_position(ARRAY['critical', 'high', 'medium', 'low'], EXCLUDED.severity) < array_position(ARRAY['critical', 'high', 'medium', 'low'], COALESCE(f.notified_severity, 'low')) THEN COALESCE(f.alert_pending_at, now())
        ELSE f.alert_pending_at
    END,
    last_seen_run = COALESCE(EXCLUDED.last_seen_run, f.last_seen_run),
    last_seen_at = now(),
    updated_at = now()
RETURNING *;

-- name: UpsertFindingSubject :exec
-- Records one affected record of a finding, open or cleared as its finding
-- is. A record seen again is open again. The caller locks all affected findings
-- in id order before touching records, then settles them (SettleFindings).
INSERT INTO billing.operator_finding_records AS s (merchant_id, finding_id, finding_type, subject_key, last_seen_at, cleared_at, evidence)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(finding_id)::uuid, sqlc.arg(finding_type)::text, sqlc.arg(subject_key)::text, now(),
        CASE WHEN sqlc.arg(cleared)::boolean THEN now() END, sqlc.narg(evidence)::jsonb)
ON CONFLICT (merchant_id, finding_id, subject_key) DO UPDATE SET
    last_seen_at = now(),
    cleared_at = CASE WHEN sqlc.arg(cleared)::boolean THEN COALESCE(s.cleared_at, now()) END,
    evidence = COALESCE(EXCLUDED.evidence, s.evidence),
    updated_at = now();

-- name: ListFindingSubjectToClear :many
-- Select open records of this type and key to clear after locking their findings.
SELECT * FROM billing.operator_finding_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND subject_key = sqlc.arg(subject_key)::text AND cleared_at IS NULL;

-- name: ListFindingSubjectsToClear :many
-- Select open records of one type and the given keys to clear.
SELECT * FROM billing.operator_finding_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND subject_key = ANY(sqlc.arg(subject_keys)::text[]) AND cleared_at IS NULL;

-- name: ClearFindingSubjectOf :many
-- One record of one finding clears.
UPDATE billing.operator_finding_records SET cleared_at = now(), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid
  AND subject_key = sqlc.arg(subject_key)::text AND cleared_at IS NULL
RETURNING *;

-- name: ClearClosedFindingSubjects :many
-- The open records of findings that closed clear with them.
UPDATE billing.operator_finding_records SET cleared_at = now(), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = ANY(sqlc.arg(finding_ids)::uuid[]) AND cleared_at IS NULL
RETURNING *;

-- name: SettleFindings :exec
-- The findings whose records a statement just raised or cleared are touched,
-- and an open one with no open record left closes (auto_vanished). The
-- caller holds their locks, taken in id order before touching records, so
-- this snapshot sees every committed record write.
UPDATE billing.operator_findings f
   SET resolution = CASE WHEN f.resolved_at IS NULL AND NOT c.held THEN 'auto_vanished' ELSE f.resolution END,
       resolved_at = CASE WHEN f.resolved_at IS NULL AND NOT c.held THEN now() ELSE f.resolved_at END,
       alert_pending_at = CASE WHEN f.resolved_at IS NULL AND NOT c.held THEN NULL ELSE f.alert_pending_at END,
       updated_at = now()
  FROM (SELECT i.id, EXISTS (SELECT 1 FROM billing.operator_finding_records s
                WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.finding_id = i.id AND s.cleared_at IS NULL) AS held
          FROM unnest(sqlc.arg(finding_ids)::uuid[]) AS i (id)) c
 WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.id = c.id;

-- name: TallyFindingRecords :many
-- What each finding's records say now: how many are open, and the record it
-- holds open last seen, else the one last seen.
SELECT i.id AS finding_id,
    (SELECT count(*) FROM billing.operator_finding_records s
      WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.finding_id = i.id AND s.cleared_at IS NULL)::bigint AS open_records,
    COALESCE(
      (SELECT s.subject_key FROM billing.operator_finding_records s
        WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.finding_id = i.id AND s.cleared_at IS NULL
        ORDER BY s.last_seen_at DESC, s.subject_key LIMIT 1),
      (SELECT s.subject_key FROM billing.operator_finding_records s
        WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.finding_id = i.id
        ORDER BY s.last_seen_at DESC, s.subject_key LIMIT 1),
      '')::text AS last_subject_key
FROM unnest(sqlc.arg(finding_ids)::uuid[]) AS i (id);

-- name: AttributeFindingClose :exec
-- A person cleared the last record of findings this transaction closed: the
-- close is theirs.
UPDATE billing.operator_findings
   SET resolution = 'admin_fixed', resolved_by = sqlc.arg(resolved_by)::text, operator_notes = sqlc.narg(operator_notes)::text
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(finding_ids)::uuid[])
   AND resolution = 'auto_vanished' AND resolved_at = now();

-- name: ResolveFindingCause :many
-- A cause that no longer holds closes with every record it holds
-- (findings.Closed clears them); its next episode alerts again.
UPDATE billing.operator_findings
   SET resolution = 'auto_vanished', resolved_at = now(), alert_pending_at = NULL, updated_at = now()
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
   AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND cause_key = sqlc.arg(cause_key)::text
   AND resolved_at IS NULL
RETURNING id;

-- name: ListFindingSubjects :many
-- A finding's affected records, the open ones unless include_cleared, in key
-- order after a cursor.
SELECT * FROM billing.operator_finding_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid
  AND (sqlc.arg(include_cleared)::boolean OR cleared_at IS NULL)
  AND subject_key > sqlc.arg(after)::text
ORDER BY subject_key
LIMIT sqlc.arg(row_limit)::int;

-- name: AcknowledgeFindings :many
-- A person acknowledges the current episode of open findings: they leave the
-- bell and alert no more this episode. A new episode needs its own.
UPDATE billing.operator_findings
   SET acknowledged_episode = episode, acknowledged_at = sqlc.arg(now)::timestamptz, acknowledged_by = sqlc.arg(actor)::text,
       updated_at = sqlc.arg(now)::timestamptz
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
   AND resolved_at IS NULL
RETURNING *;

-- name: SnoozeFindings :many
-- A person snoozes the current episode of open findings until a time (none
-- wakes it): hidden from the bell and the queue until then, unless it grows
-- graver or a new episode opens. An alert not yet sent waits for the end
-- (the sweep reschedules it).
UPDATE billing.operator_findings
   SET snoozed_until = sqlc.narg(until)::timestamptz, snoozed_episode = episode, snoozed_severity = severity,
       snoozed_by = sqlc.arg(actor)::text,
       updated_at = sqlc.arg(now)::timestamptz
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
   AND resolved_at IS NULL
RETURNING *;

-- name: CountFindingsNeedingAttention :one
-- What the bell counts: open findings of the given (issue) types that need a
-- person, unacknowledged and not snoozed at now.
SELECT count(*)::bigint AS total,
       count(*) FILTER (WHERE f.severity IN ('critical', 'high'))::bigint AS urgent
FROM billing.operator_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.resolved_at IS NULL AND f.requires_review
  AND f.finding_type = ANY(sqlc.arg(finding_types)::text[])
  AND f.acknowledged_episode IS DISTINCT FROM f.episode
  AND NOT COALESCE(f.snoozed_until > sqlc.arg(now)::timestamptz AND f.snoozed_episode = f.episode
           AND (f.snoozed_severity IS NULL
                OR array_position(ARRAY['critical', 'high', 'medium', 'low'], f.severity) >= array_position(ARRAY['critical', 'high', 'medium', 'low'], f.snoozed_severity)), false);

-- name: ListDueFindingAlerts :many
-- CROSS-MERCHANT: findings whose alert has been pending for the digest
-- window, gravest first (a group alerts at its gravest), then oldest.
SELECT merchant_id, id FROM billing.operator_findings
WHERE alert_pending_at <= now() - make_interval(secs => sqlc.arg(window_seconds)::double precision)
ORDER BY array_position(ARRAY['critical', 'high', 'medium', 'low'], severity), alert_pending_at, merchant_id, id
LIMIT sqlc.arg(row_limit)::int;

-- name: LockDueFindingAlert :one
SELECT * FROM billing.operator_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND alert_pending_at <= now() - make_interval(secs => sqlc.arg(window_seconds)::double precision)
FOR UPDATE SKIP LOCKED;

-- name: SettleFindingAlert :exec
-- The sweep's decision on a due alert: claim the episode (and its severity)
-- as alerted, carry a flapped episode's acknowledgement, and keep it pending
-- (until a snooze's end) or settle it.
UPDATE billing.operator_findings
   SET alert_pending_at = sqlc.narg(pending_at)::timestamptz,
       notified_episode = CASE WHEN sqlc.arg(claim)::boolean THEN episode ELSE notified_episode END,
       notified_severity = CASE WHEN sqlc.arg(claim)::boolean THEN severity ELSE notified_severity END,
       notified_at = CASE WHEN sqlc.arg(sent)::boolean THEN sqlc.arg(now)::timestamptz ELSE notified_at END,
       acknowledged_episode = CASE WHEN sqlc.arg(carry_ack)::boolean THEN episode ELSE acknowledged_episode END
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: GetFindingGroupAlertSeverity :one
-- The gravest severity another open finding of the type on the PSP claimed
-- its episode at, '' when none did: findings of one subject alert once per
-- group while one stays open, and again for a graver one.
SELECT COALESCE((SELECT notified_severity FROM billing.operator_findings
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
      AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND id <> sqlc.arg(id)::uuid
      AND resolved_at IS NULL AND notified_episode = episode
    ORDER BY array_position(ARRAY['critical', 'high', 'medium', 'low'], notified_severity)
    LIMIT 1), '')::text AS severity;

-- name: ListOpenFindingGroup :many
-- The open findings of a type on a PSP, the alerting one first, then oldest:
-- the digest of a group alert.
SELECT cause_key, count(*) OVER ()::bigint AS total FROM billing.operator_findings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND resolved_at IS NULL
ORDER BY id = sqlc.arg(id)::uuid DESC, opened_at, id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListFindingQueue :many
-- The operator work list: open findings of the given types (a class's)
-- unless a status is named, snoozed ones only when asked, most severe first,
-- then oldest; keyset-paged. A status is read from the finding's open state
-- and resolution (findings.Status); each branch names the column its index
-- holds, so a plan for a known status uses it.
SELECT * FROM billing.operator_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid
  AND f.finding_type = ANY(sqlc.arg(finding_types)::text[])
  AND (CASE COALESCE(sqlc.narg(status)::text, 'open')
         WHEN 'open' THEN f.resolved_at IS NULL
         WHEN 'requires_review' THEN f.resolved_at IS NULL AND f.requires_review
         WHEN 'reconcile_required' THEN f.resolved_at IS NULL AND NOT f.requires_review
         WHEN 'auto_fixed' THEN f.resolution = 'enforced'
         WHEN 'ignored' THEN f.resolution IN ('dismissed', 'foreign')
         WHEN 'fixed' THEN f.resolution NOT IN ('enforced', 'dismissed', 'foreign')
         ELSE false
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
SELECT subject_key FROM billing.operator_finding_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text AND cleared_at IS NULL
ORDER BY subject_key;

-- name: GetOpenFindingSubject :one
SELECT * FROM billing.operator_finding_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid
  AND subject_key = sqlc.arg(subject_key)::text AND cleared_at IS NULL;

-- name: GetFindingSubjectByType :one
-- A record of a type by its key, on whichever of the type's findings holds it:
-- an open one, else the one last seen.
SELECT * FROM billing.operator_finding_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND subject_key = sqlc.arg(subject_key)::text
ORDER BY cleared_at IS NULL DESC, last_seen_at DESC
LIMIT 1;

-- name: FindingSubjectRecorded :one
-- Whether a record was ever raised on a finding of the type, open or cleared.
SELECT EXISTS (SELECT 1 FROM billing.operator_finding_records
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
      AND subject_key = sqlc.arg(subject_key)::text)::boolean AS recorded;

-- name: ClearFindingSubjectElsewhere :many
-- A record of a named cause has one cause: it clears from the type's other
-- findings when raised on one.
UPDATE billing.operator_finding_records SET cleared_at = now(), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND subject_key = sqlc.arg(subject_key)::text AND finding_id <> sqlc.arg(finding_id)::uuid AND cleared_at IS NULL
RETURNING *;

-- name: ListOpenFindingSubjectsOnPSP :many
-- The open records of a type's findings on one PSP.
SELECT s.subject_key FROM billing.operator_finding_records s
JOIN billing.operator_findings f ON f.merchant_id = s.merchant_id AND f.id = s.finding_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.finding_type = sqlc.arg(finding_type)::text
  AND f.psp_id = sqlc.arg(psp_id)::uuid AND s.cleared_at IS NULL
ORDER BY s.subject_key;

-- name: ListSettledImportRecords :many
-- Select records of the merchant's import findings whose subscription's import
-- record no longer holds the state the finding names (unresolved, conflict).
SELECT fs.* FROM billing.operator_finding_records fs
WHERE fs.merchant_id = sqlc.arg(merchant_id)::uuid
  AND fs.finding_type IN ('import.subscription.unreadable', 'import.subscription.conflict')
  AND fs.cleared_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM billing.import_records r
      WHERE r.merchant_id = fs.merchant_id AND r.kind = 'subscription' AND r.object_id IS NOT NULL
        AND 'subscription:' || r.object_id::text = fs.subject_key
        AND r.state = CASE fs.finding_type WHEN 'import.subscription.unreadable' THEN 'unresolved' ELSE 'conflict' END);

-- name: DismissFindingSubject :many
-- A person dismisses one open record of a finding: it clears as theirs, with
-- why in its evidence when they said, and its subject seen again raises
-- nothing (SeeDismissedFindingSubject).
UPDATE billing.operator_finding_records
SET cleared_at = now(), dismissed_at = now(), dismissed_by = sqlc.arg(dismissed_by)::text, updated_at = now(),
    evidence = CASE WHEN sqlc.arg(notes)::text = '' THEN evidence
        ELSE COALESCE(evidence, '{}'::jsonb) || jsonb_build_object('dismissed_notes', sqlc.arg(notes)::text) END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_id = sqlc.arg(finding_id)::uuid
  AND subject_key = sqlc.arg(subject_key)::text AND cleared_at IS NULL
RETURNING *;

-- name: SeeDismissedFindingSubject :many
-- A record a person dismissed, of the cause's finding, seen again: it and its
-- finding are seen now, so the dismissal outlives the finding's retention
-- while its subject persists; evidence, given, is stored on it (a kept
-- provider fact). No row: the subject is not dismissed.
WITH seen AS (
    UPDATE billing.operator_finding_records s SET last_seen_at = now(),
        evidence = CASE WHEN sqlc.narg(evidence)::jsonb IS NULL THEN s.evidence
            ELSE sqlc.narg(evidence)::jsonb || jsonb_strip_nulls(jsonb_build_object('dismissed_notes', s.evidence->'dismissed_notes')) END
    FROM billing.operator_findings f
    WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.finding_type = sqlc.arg(finding_type)::text
      AND f.psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND f.cause_key = sqlc.arg(cause_key)::text
      AND s.merchant_id = f.merchant_id AND s.finding_id = f.id
      AND s.subject_key = sqlc.arg(subject_key)::text AND s.dismissed_at IS NOT NULL
    RETURNING s.finding_id
)
UPDATE billing.operator_findings f SET last_seen_at = GREATEST(f.last_seen_at, now())
FROM seen
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.id = seen.finding_id
RETURNING f.*;
