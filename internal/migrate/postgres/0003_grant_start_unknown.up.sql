-- An imported comp whose source recorded no start. starts_at then holds when
-- OpenRails first recorded it, so access and every interval reader keep one
-- instant; reads show no start.
ALTER TABLE billing.grants ADD COLUMN start_known boolean NOT NULL DEFAULT true;
ALTER TABLE billing.grants ADD CONSTRAINT grants_start_known_check CHECK (start_known OR import_as_of IS NOT NULL);
COMMENT ON COLUMN billing.grants.start_known IS 'false: the import that declared this comp recorded no start. starts_at is then when OpenRails first recorded it (its first import''s as_of): access runs from there, reads show no start and access tenure through it is unknown. Nothing fills it in.';
