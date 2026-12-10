ALTER TABLE billing.psps
    ADD COLUMN live_posture_proof text CHECK (live_posture_proof ~ '^[0-9a-f]{64}$');

COMMENT ON COLUMN billing.psps.live_posture_proof IS
    'Digest of the NMI posture key last proven live. Cleared when NMI answers otherwise.';
