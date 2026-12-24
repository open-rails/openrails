-- Incidents: one row per problem type, PSP and subject, a merchant's or the
-- deployment's (merchant_id NULL), with the items it is about. Every query
-- names its scope; a deployment's matches merchant_id IS NULL
-- (IS NOT DISTINCT FROM), so a lookup leads with an indexed type, id or
-- incident. internal/incidents raises, clears and closes them.

-- name: LockIncidentsForRaise :exec
-- Locks, in id order, the incident of a raise's identity and every incident
-- of its type holding one of its items open, before any item is touched.
SELECT i.id FROM billing.incidents i
WHERE i.id IN (
    SELECT id FROM billing.incidents
    WHERE type = sqlc.arg(type)::text AND subject = sqlc.arg(subject)::text
      AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid
    UNION
    SELECT incident_id FROM billing.incident_items
    WHERE type = sqlc.arg(type)::text AND key = ANY(sqlc.arg(keys)::text[]) AND cleared_at IS NULL
      AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid)
ORDER BY i.id
FOR UPDATE;

-- name: LockIncidents :exec
-- Locks incidents in id order, before any of their items.
SELECT id FROM billing.incidents
WHERE id = ANY(sqlc.arg(ids)::uuid[]) AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid
ORDER BY id
FOR UPDATE;

-- name: GetIncidentByIdentity :one
SELECT * FROM billing.incidents
WHERE type = sqlc.arg(type)::text AND subject = sqlc.arg(subject)::text
  AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid;

-- name: GetIncident :one
SELECT * FROM billing.incidents
WHERE id = sqlc.arg(id)::uuid AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid;

-- name: InsertIncident :one
-- A new incident's first episode; nothing when a racing raise inserted it.
INSERT INTO billing.incidents (merchant_id, type, rail, psp_id, subject, severity, state, needs_person,
    action, evidence, expires_at, last_seen_run, import_id)
VALUES (sqlc.narg(merchant_id)::uuid, sqlc.arg(type)::text,
    -- An incident on a PSP carries its rail (the psps FK checks they agree).
    (SELECT p.rail FROM billing.psps p WHERE p.merchant_id = sqlc.narg(merchant_id)::uuid AND p.id = sqlc.narg(psp_id)::uuid),
    sqlc.narg(psp_id)::uuid, sqlc.arg(subject)::text, sqlc.arg(severity)::text, 'open', sqlc.arg(needs_person)::boolean,
    sqlc.narg(action)::text, sqlc.narg(evidence)::jsonb, sqlc.narg(expires_at)::timestamptz, sqlc.narg(last_seen_run)::uuid,
    sqlc.narg(import_id)::uuid)
ON CONFLICT ON CONSTRAINT incidents_identity_key DO NOTHING
RETURNING *;

-- name: SeeIncident :one
-- A locked incident seen again, as internal/incidents decided: reopen starts
-- a new episode, unacknowledged and unsnoozed; wake clears acknowledgement
-- and snooze on an open episode when brand-new unseen items arrive. A graver
-- sighting also clears both. An open episode keeps its gravest severity and
-- needs a person once any sighting did.
UPDATE billing.incidents SET
    state = CASE WHEN sqlc.arg(reopen)::boolean THEN 'open' ELSE state END,
    episode = CASE WHEN sqlc.arg(reopen)::boolean THEN episode + 1 ELSE episode END,
    opened_at = CASE WHEN sqlc.arg(reopen)::boolean THEN now() ELSE opened_at END,
    resolved_at = CASE WHEN sqlc.arg(reopen)::boolean THEN NULL ELSE resolved_at END,
    resolved_by = CASE WHEN sqlc.arg(reopen)::boolean THEN NULL ELSE resolved_by END,
    reason = CASE WHEN sqlc.arg(reopen)::boolean THEN NULL ELSE reason END,
    expires_at = CASE WHEN sqlc.arg(reopen)::boolean THEN sqlc.narg(expires_at)::timestamptz ELSE expires_at END,
    items_dropped = CASE WHEN sqlc.arg(reopen)::boolean THEN 0 ELSE items_dropped END,
    acknowledged_at = CASE WHEN sqlc.arg(reopen)::boolean OR sqlc.arg(wake)::boolean OR sqlc.arg(graver)::boolean THEN NULL ELSE acknowledged_at END,
    acknowledged_by = CASE WHEN sqlc.arg(reopen)::boolean OR sqlc.arg(wake)::boolean OR sqlc.arg(graver)::boolean THEN NULL ELSE acknowledged_by END,
    snoozed_until = CASE WHEN sqlc.arg(reopen)::boolean OR sqlc.arg(graver)::boolean OR sqlc.arg(wake)::boolean THEN NULL ELSE snoozed_until END,
    severity = sqlc.arg(severity)::text,
    needs_person = sqlc.arg(needs_person)::boolean,
    action = CASE WHEN sqlc.arg(keep)::boolean THEN action ELSE sqlc.narg(action)::text END,
    evidence = CASE WHEN sqlc.arg(keep)::boolean THEN evidence ELSE sqlc.narg(evidence)::jsonb END,
    import_id = COALESCE(sqlc.narg(import_id)::uuid, import_id),
    last_seen_run = COALESCE(sqlc.narg(last_seen_run)::uuid, last_seen_run),
    last_seen_at = now(),
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid
RETURNING *;

-- name: ListIncidentItemKeys :many
-- Which of keys the incident already stores, and whether each is dismissed.
SELECT key, (dismissed_at IS NOT NULL)::boolean AS dismissed FROM billing.incident_items
WHERE incident_id = sqlc.arg(incident_id)::uuid AND key = ANY(sqlc.arg(keys)::text[]);

-- name: UpsertIncidentItem :exec
-- Records one item of a locked incident, open unless cleared. A dismissed
-- item stays dismissed and cleared: seen again it only stores what it was
-- seen with when kept (a provider fact), keeping why it was dismissed. A
-- cleared item seen open again starts afresh, its approval forgotten.
INSERT INTO billing.incident_items AS i (incident_id, merchant_id, type, key, body, last_seen_at, cleared_at)
VALUES (sqlc.arg(incident_id)::uuid, sqlc.narg(merchant_id)::uuid, sqlc.arg(type)::text, sqlc.arg(key)::text,
        sqlc.narg(body)::jsonb, now(), CASE WHEN sqlc.arg(cleared)::boolean THEN now() END)
ON CONFLICT (incident_id, key) DO UPDATE SET
    last_seen_at = now(),
    cleared_at = CASE
        WHEN i.dismissed_at IS NOT NULL THEN i.cleared_at
        WHEN sqlc.arg(cleared)::boolean THEN COALESCE(i.cleared_at, now())
    END,
    body = CASE
        WHEN i.dismissed_at IS NULL THEN COALESCE(EXCLUDED.body, i.body)
        WHEN sqlc.arg(kept)::boolean AND EXCLUDED.body IS NOT NULL
            THEN EXCLUDED.body || jsonb_strip_nulls(jsonb_build_object('dismissed_reason', i.body -> 'dismissed_reason'))
        ELSE i.body
    END,
    action = CASE WHEN i.cleared_at IS NULL OR i.dismissed_at IS NOT NULL OR sqlc.arg(cleared)::boolean THEN i.action END,
    acted_by = CASE WHEN i.cleared_at IS NULL OR i.dismissed_at IS NOT NULL OR sqlc.arg(cleared)::boolean THEN i.acted_by END,
    acted_at = CASE WHEN i.cleared_at IS NULL OR i.dismissed_at IS NOT NULL OR sqlc.arg(cleared)::boolean THEN i.acted_at END,
    intent_ids = CASE WHEN i.cleared_at IS NULL OR i.dismissed_at IS NOT NULL OR sqlc.arg(cleared)::boolean THEN i.intent_ids END,
    updated_at = now();

-- name: CountOpenIncidentItems :one
-- How many items a locked incident holds open: what its cap counts.
SELECT count(*)::int FROM billing.incident_items
WHERE incident_id = sqlc.arg(incident_id)::uuid AND cleared_at IS NULL;

-- name: CountDroppedIncidentItems :exec
-- A raise dropped new items past the cap.
UPDATE billing.incidents SET items_dropped = items_dropped + sqlc.arg(dropped)::bigint
WHERE id = sqlc.arg(id)::uuid;

-- name: LockIncidentKeys :exec
-- Serializes raises of an exclusive type's keys, sorted, so two first
-- raises of one key under different subjects cannot both keep it open.
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(scope)::text || ':' || k, 0))
FROM unnest(sqlc.arg(keys)::text[]) AS k ORDER BY k;

-- name: ClearItemsElsewhere :many
-- An exclusive type's item open on another of its incidents leaves it.
UPDATE billing.incident_items SET cleared_at = now(), updated_at = now()
WHERE type = sqlc.arg(type)::text AND key = ANY(sqlc.arg(keys)::text[]) AND incident_id <> sqlc.arg(incident_id)::uuid
  AND cleared_at IS NULL AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid
RETURNING *;

-- name: ListOpenItemsToClear :many
-- The open items of a type with these keys, of its incidents about subject
-- (any when null) whose subject begins with prefix; their incidents are
-- locked before they clear.
SELECT i.* FROM billing.incident_items i
JOIN billing.incidents n ON n.id = i.incident_id
WHERE i.type = sqlc.arg(type)::text AND i.key = ANY(sqlc.arg(keys)::text[]) AND i.cleared_at IS NULL
  AND i.merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid
  AND (sqlc.narg(subject)::text IS NULL OR n.subject = sqlc.narg(subject)::text)
  AND left(n.subject, length(sqlc.arg(prefix)::text)) = sqlc.arg(prefix)::text;

-- name: ClearSelectedItems :many
-- Clears only items still open and unchanged after their incidents were
-- locked: selected is each item's incident, key and last sighting. With
-- approved_wait, an item a person approved stays open until its work
-- finishes and every operation it queued succeeded (one gone counts as
-- done): its work clears it, or a person does.
UPDATE billing.incident_items s
SET cleared_at = now(), updated_at = now()
FROM jsonb_to_recordset(sqlc.arg(selected)::jsonb) AS selected (incident_id uuid, key text, last_seen_at timestamptz)
WHERE s.incident_id = selected.incident_id AND s.key = selected.key AND s.last_seen_at = selected.last_seen_at
  AND s.cleared_at IS NULL
  AND (NOT sqlc.arg(approved_wait)::boolean OR s.acted_by IS NULL OR (s.intent_ids IS NOT NULL AND NOT EXISTS (
      SELECT 1 FROM billing.actions p
      WHERE p.merchant_id = s.merchant_id AND p.id = ANY(s.intent_ids) AND p.status <> 'succeeded')))
RETURNING s.*;

-- name: ClearIncidentItems :many
-- The open items of incidents that closed clear with them.
UPDATE billing.incident_items SET cleared_at = now(), updated_at = now()
WHERE incident_id = ANY(sqlc.arg(ids)::uuid[]) AND cleared_at IS NULL
RETURNING *;

-- name: SettleIncidents :many
-- Locked incidents whose items a statement just raised or cleared: an open or
-- dismissed one with no open item left resolves. Returns those it resolved.
UPDATE billing.incidents n
SET state = 'resolved', resolved_at = now(), updated_at = now()
FROM (SELECT id, state FROM billing.incidents WHERE id = ANY(sqlc.arg(ids)::uuid[])) o
WHERE n.id = o.id AND n.state <> 'resolved'
  AND NOT EXISTS (SELECT 1 FROM billing.incident_items i WHERE i.incident_id = n.id AND i.cleared_at IS NULL)
RETURNING sqlc.embed(n), o.state AS previous_state;

-- name: ResolveIncidentOf :many
-- A cause that no longer holds: its incident resolves, open or dismissed
-- (ClearIncidentItems clears its items), unless it holds an item a person
-- approved whose work has not all succeeded: that work, or a person, clears
-- it. Returns each with its state before.
UPDATE billing.incidents n
SET state = 'resolved', resolved_at = now(), updated_at = now()
FROM (SELECT f.id, f.state FROM billing.incidents f
      WHERE f.type = sqlc.arg(type)::text AND f.subject = sqlc.arg(subject)::text
        AND f.merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid AND f.psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid
        AND NOT EXISTS (
            SELECT 1 FROM billing.incident_items i
            WHERE i.incident_id = f.id AND i.cleared_at IS NULL AND i.acted_by IS NOT NULL
              AND (i.intent_ids IS NULL OR EXISTS (
                  SELECT 1 FROM billing.actions p
                  WHERE p.merchant_id = i.merchant_id AND p.id = ANY(i.intent_ids) AND p.status <> 'succeeded')))
      FOR UPDATE) o
WHERE n.id = o.id AND n.state <> 'resolved'
RETURNING sqlc.embed(n), o.state AS previous_state;

-- name: CloseIncident :one
-- Resolves or dismisses one incident as a person's, or as OpenRails' when no
-- one is named, at at (now when null). Resolving takes an open or dismissed
-- one; dismissing an open one. OpenRails resolves none holding an item a
-- person approved whose work has not all succeeded.
UPDATE billing.incidents n
SET state = sqlc.arg(state)::text,
    resolved_at = CASE WHEN n.state = 'open' THEN coalesce(sqlc.narg(at)::timestamptz, now()) ELSE n.resolved_at END,
    resolved_by = sqlc.narg(resolved_by)::text, reason = sqlc.narg(reason)::text,
    updated_at = now()
WHERE n.id = sqlc.arg(id)::uuid AND n.merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid
  AND (n.state = 'open' OR (sqlc.arg(state)::text = 'resolved' AND n.state = 'dismissed'))
  AND (sqlc.narg(resolved_by)::text IS NOT NULL OR sqlc.arg(state)::text <> 'resolved' OR NOT EXISTS (
      SELECT 1 FROM billing.incident_items i
      WHERE i.incident_id = n.id AND i.cleared_at IS NULL AND i.acted_by IS NOT NULL
        AND (i.intent_ids IS NULL OR EXISTS (
            SELECT 1 FROM billing.actions p
            WHERE p.merchant_id = i.merchant_id AND p.id = ANY(i.intent_ids) AND p.status <> 'succeeded'))))
RETURNING *;

-- name: AttributeIncidentClose :exec
-- Who resolved incidents this transaction resolved, and why: a person who
-- cleared their last item, or OpenRails (no one) with its reason.
UPDATE billing.incidents
SET resolved_by = sqlc.narg(resolved_by)::text, reason = sqlc.narg(reason)::text
WHERE id = ANY(sqlc.arg(ids)::uuid[]) AND state = 'resolved' AND resolved_at = now() AND resolved_by IS NULL;

-- name: AcknowledgeIncidents :many
-- A person acknowledges open incidents: they are being handled.
UPDATE billing.incidents
SET acknowledged_at = now(), acknowledged_by = sqlc.arg(actor)::text, updated_at = now()
WHERE id = ANY(sqlc.arg(ids)::uuid[]) AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid AND state = 'open'
RETURNING *;

-- name: SnoozeIncidents :many
-- A person snoozes open incidents until a time (none wakes them).
UPDATE billing.incidents
SET snoozed_until = sqlc.narg(until)::timestamptz,
    updated_at = now()
WHERE id = ANY(sqlc.arg(ids)::uuid[]) AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid AND state = 'open'
RETURNING *;

-- name: DismissIncidentItem :many
-- A person dismisses one open item: it clears as theirs, with why in its
-- body, and its key seen again raises nothing.
UPDATE billing.incident_items
SET cleared_at = now(), dismissed_at = now(), dismissed_by = sqlc.arg(actor)::text, updated_at = now(),
    body = COALESCE(body, '{}'::jsonb) || jsonb_build_object('dismissed_reason', sqlc.arg(reason)::text)
WHERE incident_id = sqlc.arg(incident_id)::uuid AND key = sqlc.arg(key)::text AND cleared_at IS NULL
  AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid
RETURNING *;

-- name: ListIncidents :many
-- A merchant's incidents, open unless a state is named, snoozed ones only
-- when asked, most severe first, then oldest; keyset-paged. needs_person
-- keeps the open ones that need a person; acknowledged, those a person did
-- or did not acknowledge.
SELECT * FROM billing.incidents n
WHERE n.merchant_id = sqlc.arg(merchant_id)::uuid
  AND n.state = COALESCE(sqlc.narg(state)::text, 'open')
  AND (sqlc.narg(type)::text IS NULL OR n.type = sqlc.narg(type)::text OR (right(sqlc.narg(type)::text, 2) = '.*' AND n.type LIKE left(sqlc.narg(type)::text, -1) || '%'))
  AND (sqlc.narg(exclude_types)::text[] IS NULL OR NOT (n.type = ANY(sqlc.narg(exclude_types)::text[])))
  AND (sqlc.narg(severity)::text IS NULL OR n.severity = sqlc.narg(severity)::text)
  AND (sqlc.narg(psp_id)::uuid IS NULL OR n.psp_id = sqlc.narg(psp_id)::uuid)
  AND (sqlc.arg(include_snoozed)::boolean OR n.state <> 'open' OR n.snoozed_until IS NULL OR n.snoozed_until <= sqlc.arg(now)::timestamptz)
  AND (NOT sqlc.arg(needs_person)::boolean OR (n.state = 'open' AND n.needs_person))
  AND (sqlc.narg(acknowledged)::boolean IS NULL OR (n.acknowledged_at IS NOT NULL) = sqlc.narg(acknowledged)::boolean)
  AND (sqlc.narg(after_rank)::int IS NULL
       OR (CASE n.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END, n.created_at, n.id)
          > (sqlc.narg(after_rank)::int, sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY CASE n.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END, n.created_at, n.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListDeploymentIncidents :many
-- ListIncidents for the deployment's incidents.
SELECT * FROM billing.incidents n
WHERE n.merchant_id IS NULL
  AND n.state = COALESCE(sqlc.narg(state)::text, 'open')
  AND (sqlc.narg(type)::text IS NULL OR n.type = sqlc.narg(type)::text OR (right(sqlc.narg(type)::text, 2) = '.*' AND n.type LIKE left(sqlc.narg(type)::text, -1) || '%'))
  AND (sqlc.narg(severity)::text IS NULL OR n.severity = sqlc.narg(severity)::text)
  AND (sqlc.arg(include_snoozed)::boolean OR n.state <> 'open' OR n.snoozed_until IS NULL OR n.snoozed_until <= sqlc.arg(now)::timestamptz)
  AND (NOT sqlc.arg(needs_person)::boolean OR (n.state = 'open' AND n.needs_person))
  AND (sqlc.narg(acknowledged)::boolean IS NULL OR (n.acknowledged_at IS NOT NULL) = sqlc.narg(acknowledged)::boolean)
  AND (sqlc.narg(after_rank)::int IS NULL
       OR (CASE n.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END, n.created_at, n.id)
          > (sqlc.narg(after_rank)::int, sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY CASE n.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END, n.created_at, n.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListIncidentsByIDs :many
-- Named incidents of one scope, open or closed, in the list's order.
SELECT * FROM billing.incidents n
WHERE n.id = ANY(sqlc.arg(ids)::uuid[]) AND n.merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid
  AND (sqlc.narg(exclude_types)::text[] IS NULL OR NOT (n.type = ANY(sqlc.narg(exclude_types)::text[])))
ORDER BY CASE n.severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END, n.created_at, n.id;

-- name: TallyIncidentItems :many
-- How many items each incident holds open, and the one it holds open last
-- seen, else the one last seen.
SELECT i.id::uuid AS incident_id,
    (SELECT count(*) FROM billing.incident_items s WHERE s.incident_id = i.id AND s.cleared_at IS NULL)::bigint AS open_items,
    COALESCE(
      (SELECT s.key FROM billing.incident_items s WHERE s.incident_id = i.id AND s.cleared_at IS NULL
        ORDER BY s.last_seen_at DESC, s.key LIMIT 1),
      (SELECT s.key FROM billing.incident_items s WHERE s.incident_id = i.id
        ORDER BY s.last_seen_at DESC, s.key LIMIT 1),
      '')::text AS last_key
FROM unnest(sqlc.arg(ids)::uuid[]) AS i (id);

-- name: ListIncidentItems :many
-- An incident's items, the open ones unless include_cleared, in key order
-- after a cursor.
SELECT * FROM billing.incident_items
WHERE incident_id = sqlc.arg(incident_id)::uuid
  AND (sqlc.arg(include_cleared)::boolean OR cleared_at IS NULL)
  AND key > sqlc.arg(after)::text
ORDER BY key
LIMIT sqlc.arg(row_limit)::int;

-- name: GetOpenIncidentItem :one
SELECT * FROM billing.incident_items
WHERE incident_id = sqlc.arg(incident_id)::uuid AND key = sqlc.arg(key)::text AND cleared_at IS NULL;

-- name: GetIncidentItemOfType :one
-- An item of a merchant's type by its key, on whichever incident holds it: an
-- open one, else the one last seen.
SELECT * FROM billing.incident_items
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND type = sqlc.arg(type)::text AND key = sqlc.arg(key)::text
ORDER BY cleared_at IS NULL DESC, last_seen_at DESC
LIMIT 1;

-- name: IncidentItemRecorded :one
-- Whether an item was ever raised on an incident of the merchant's type.
SELECT EXISTS (SELECT 1 FROM billing.incident_items
    WHERE type = sqlc.arg(type)::text AND key = sqlc.arg(key)::text AND merchant_id = sqlc.arg(merchant_id)::uuid)::boolean AS recorded;

-- name: ListRuleIncidents :many
-- The subjects of a merchant's incidents of a type a rule raised (their
-- subject begins with its prefix), open or dismissed: the rule holds them to
-- its clear level, and resolves them once it no longer holds.
SELECT n.subject FROM billing.incidents n
WHERE n.merchant_id = sqlc.arg(merchant_id)::uuid AND n.type = sqlc.arg(type)::text AND n.state <> 'resolved'
  AND left(n.subject, length(sqlc.arg(prefix)::text)) = sqlc.arg(prefix)::text
ORDER BY n.subject;

-- name: CountOpenIncidents :many
-- CROSS-MERCHANT: open incidents, every merchant's and the deployment's, by
-- type and severity: the operator's export.
SELECT type, severity, count(*)::bigint AS open
FROM billing.incidents
WHERE state = 'open'
GROUP BY type, severity
ORDER BY type, severity;

-- name: ListOpenItemsOnPSP :many
-- The open items of a merchant's type on one PSP, of its incidents whose
-- subject begins with prefix, each with its incident's subject.
SELECT sqlc.embed(i), n.subject FROM billing.incident_items i
JOIN billing.incidents n ON n.id = i.incident_id
WHERE n.merchant_id = sqlc.arg(merchant_id)::uuid AND n.type = sqlc.arg(type)::text AND n.psp_id = sqlc.arg(psp_id)::uuid
  AND left(n.subject, length(sqlc.arg(prefix)::text)) = sqlc.arg(prefix)::text
  AND i.cleared_at IS NULL
ORDER BY i.key;

-- name: IncidentGroup :one
-- The open incidents of a type on a PSP that need a person: how many, and the
-- gravest severity among them ('' when none). A grouped type's notice.
SELECT count(*)::bigint AS open,
    COALESCE((array_agg(severity ORDER BY CASE severity WHEN 'critical' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 ELSE 3 END))[1], '')::text AS severity
FROM billing.incidents
WHERE type = sqlc.arg(type)::text AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid
  AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND state = 'open' AND needs_person;

-- name: LockNotice :exec
-- Serializes reads of one notice and any group changes through commit.
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(key)::text, 0));

-- name: GetIncidentNoticeGroup :one
SELECT * FROM billing.incident_notice_groups
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND type = sqlc.arg(type)::text
  AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid;

-- name: SetIncidentNoticeGroup :exec
INSERT INTO billing.incident_notice_groups (merchant_id, type, psp_id, cycle, opened_at, open, withdrawn_through)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(type)::text, sqlc.narg(psp_id)::uuid, sqlc.arg(cycle)::bigint,
        sqlc.arg(opened_at)::timestamptz, sqlc.arg(open)::boolean, 0)
ON CONFLICT (merchant_id, type, psp_id) DO UPDATE
SET cycle = EXCLUDED.cycle, opened_at = EXCLUDED.opened_at, open = EXCLUDED.open;

-- name: RecordIncidentGroupWithdrawals :exec
UPDATE billing.incident_notice_groups SET withdrawn_through = sqlc.arg(through)::bigint
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND withdrawn_through < sqlc.arg(through)::bigint;

-- name: RecordIncidentNoticeAudience :exec
-- Who holds the incident's current notice open, at which destination.
UPDATE billing.incidents SET notice_endpoint = sqlc.narg(endpoint)::text, notice_recipients = sqlc.narg(recipients)::text[]
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: RecordIncidentGroupNoticeAudience :exec
-- Who holds the group's current notice open, at which destination.
UPDATE billing.incident_notice_groups SET notice_endpoint = sqlc.narg(endpoint)::text, notice_recipients = sqlc.narg(recipients)::text[]
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: ListToldIncidents :many
-- The merchant's open incidents needing a person, with the notice group of
-- a grouped type's.
SELECT i.id, i.type, i.episode, i.severity, g.id AS group_id, g.cycle AS group_cycle
FROM billing.incidents i
LEFT JOIN billing.incident_notice_groups g ON g.merchant_id = i.merchant_id AND g.type = i.type
    AND g.psp_id IS NOT DISTINCT FROM i.psp_id AND g.open
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.state = 'open' AND i.needs_person;

-- name: NoticeClock :one
-- The database's clock now: a notice change's sequence, read under its lock.
SELECT clock_timestamp()::timestamptz AS now;

-- name: ListSettledImportItems :many
-- The open items of the merchant's import.review incidents whose
-- subscription's import record no longer holds the state its incident names
-- (conflict:, else unresolved).
SELECT i.* FROM billing.incident_items i
JOIN billing.incidents n ON n.id = i.incident_id
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.type = 'import.review' AND i.cleared_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM billing.import_records r
      WHERE r.merchant_id = i.merchant_id AND r.kind = 'subscription' AND r.object_id IS NOT NULL
        AND 'subscription:' || r.object_id::text = i.key
        AND r.state = CASE WHEN left(n.subject, 9) = 'conflict:' THEN 'conflict' ELSE 'unresolved' END);

-- name: ActOnIncidentItem :one
-- A person approved an action on an open item of a locked incident: who,
-- when, and the provider operations it queued (none when it completed).
UPDATE billing.incident_items
SET action = sqlc.arg(action)::text, acted_by = sqlc.arg(actor)::text, acted_at = now(),
    intent_ids = sqlc.narg(intent_ids)::uuid[], updated_at = now()
WHERE incident_id = sqlc.arg(incident_id)::uuid AND key = sqlc.arg(key)::text AND cleared_at IS NULL
  AND merchant_id = sqlc.arg(merchant_id)::uuid
RETURNING *;

-- name: ListItemsOfIntent :many
-- The open items whose approved action queued a provider operation.
SELECT * FROM billing.incident_items
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND intent_ids @> ARRAY[sqlc.arg(intent_id)::uuid] AND cleared_at IS NULL;

-- name: IntentStatuses :many
-- The statuses of the merchant's operations ids names.
SELECT id, status FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ShareIntentStatuses :many
-- IntentStatuses, each row locked against its outcome until the transaction
-- ends: an outcome recorded before is seen, one recorded after waits.
SELECT id, status FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY id
FOR SHARE;

-- name: DowngradeBackgroundOrphans :many
-- Reclassifies locked open customer.unlinked orphan.unplaced incidents that
-- hold only kept transaction items (no live subscription, price, event, or
-- placement_error) to low severity and needs_person = false. Returns each
-- row with its prior severity and needs_person so callers can update notices.
UPDATE billing.incidents n
SET severity = 'low', needs_person = false, updated_at = now()
FROM (
    SELECT f.id, f.severity, f.needs_person
    FROM billing.incidents f
    WHERE f.id = ANY(sqlc.arg(ids)::uuid[])
      AND f.merchant_id = sqlc.arg(merchant_id)::uuid
      AND f.type = 'orphan.unplaced'
      AND f.state = 'open'
      AND left(f.subject, 18) = 'customer.unlinked:'
      AND (f.severity <> 'low' OR f.needs_person)
      AND EXISTS (
          SELECT 1 FROM billing.incident_items r
          WHERE r.incident_id = f.id AND r.cleared_at IS NULL
      )
      AND NOT EXISTS (
          SELECT 1 FROM billing.incident_items r
          WHERE r.incident_id = f.id AND r.cleared_at IS NULL
            AND (COALESCE(r.body->>'orphan', '') <> 'transaction' OR r.body ? 'placement_error')
      )
) o
WHERE n.id = o.id
RETURNING sqlc.embed(n), o.severity AS previous_severity, o.needs_person AS previous_needs_person;

-- name: ListOpenChargeAfterCancelIncidents :many
-- CROSS-MERCHANT: open merchant pull.charge.after_cancel incidents,
-- keyset-paged by id.
SELECT *
FROM billing.incidents
WHERE type = 'pull.charge.after_cancel'
  AND state = 'open'
  AND merchant_id IS NOT NULL
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListOpenUnprovenBillIncidents :many
-- CROSS-MERCHANT: open merchant pull.bill.unresolved incidents whose error
-- reports an unproven schedule version, keyset-paged by id.
SELECT id, merchant_id::uuid AS merchant_id, evidence
FROM billing.incidents
WHERE type = 'pull.bill.unresolved'
  AND state = 'open'
  AND merchant_id IS NOT NULL
  AND evidence->>'error' = sqlc.arg(error_text)::text
  AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;
