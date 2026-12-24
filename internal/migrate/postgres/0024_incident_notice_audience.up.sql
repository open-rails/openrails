ALTER TABLE billing.incidents
    ADD COLUMN notice_endpoint text,
    ADD COLUMN notice_recipients text[];
COMMENT ON COLUMN billing.incidents.notice_endpoint IS 'The merchant notice destination (name and configuration digest) its current episode''s notice was last delivered to; NULL when none holds it open.';
COMMENT ON COLUMN billing.incidents.notice_recipients IS 'The operators at notice_endpoint holding its current episode''s open notice, withdrawn from them when it closes or they leave the roster.';

ALTER TABLE billing.incident_notice_groups
    ADD COLUMN notice_endpoint text,
    ADD COLUMN notice_recipients text[];
COMMENT ON COLUMN billing.incident_notice_groups.notice_endpoint IS 'The notice destination (name and configuration digest) the group''s current cycle was last delivered to; NULL when none holds it open.';
COMMENT ON COLUMN billing.incident_notice_groups.notice_recipients IS 'The operators at notice_endpoint holding the group''s open notice, withdrawn from them when it closes or they leave the roster.';
