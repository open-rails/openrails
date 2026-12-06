-- Retire billing.merchants.rebills_held: writes = 'limited' already holds
-- automated renewals, retries, and scheduled collections while letting
-- customers check out, pay, and cancel.

-- Preserve the hold for any merchant that had writes = 'full' with
-- rebills_held = true so upgrading never silently releases held renewals.
UPDATE billing.merchants
SET writes = 'limited',
    updated_at = now()
WHERE writes = 'full' AND rebills_held = true;

-- Unlink any staged actions or reads blocked on the retired rebills hold so no
-- row stays permanently orphaned; pulling next_attempt_at back by 2 hours
-- ensures the first OperationWakes pass after boot immediately re-evaluates
-- them (re-parking on hold.controls/limited or readonly, or running if full).
UPDATE billing.actions
SET blocked_by = NULL,
    next_attempt_at = LEAST(next_attempt_at, now() - interval '2 hours'),
    updated_at = now()
WHERE blocked_by IN (
    SELECT id FROM billing.incidents
    WHERE type = 'hold.controls' AND subject = 'rebills'
);

UPDATE billing.psp_reads
SET blocked_by = NULL,
    due_at = LEAST(due_at, now()),
    updated_at = now()
WHERE blocked_by IN (
    SELECT id FROM billing.incidents
    WHERE type = 'hold.controls' AND subject = 'rebills'
);

-- Clear open items and resolve open hold.controls/rebills incidents.
UPDATE billing.incident_items
SET cleared_at = now(),
    updated_at = now()
WHERE cleared_at IS NULL
  AND incident_id IN (
      SELECT id FROM billing.incidents
      WHERE type = 'hold.controls' AND subject = 'rebills' AND state = 'open'
  );

UPDATE billing.incidents
SET state = 'resolved',
    resolved_at = now(),
    resolved_by = NULL,
    reason = 'rebills_held control retired; use writes = limited to hold automated renewals',
    updated_at = now()
WHERE type = 'hold.controls' AND subject = 'rebills' AND state = 'open';

ALTER TABLE billing.merchants
    DROP COLUMN rebills_held;

COMMENT ON TABLE billing.merchants IS 'The businesses OpenRails bills for, one row per merchant: its public name (slug), status, the AuthKit group that holds its staff permissions and its operator safety switches. A new merchant is readonly, its destructive actions disarmed and its catalog from a file until an operator changes them; each change is in merchant_config_changes.';
COMMENT ON COLUMN billing.merchants.writes IS 'Provider writes: full runs all provider writes; limited runs customer- and staff-initiated writes while holding automated renewals, retries, and scheduled collections; readonly sends nothing.';
