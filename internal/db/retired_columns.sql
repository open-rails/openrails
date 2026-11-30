-- Columns the code no longer reads, ahead of the migration that drops them.
-- sqlc reads the migrations and then this file, so no generated model or *
-- names them while a database still has them. The migration that drops a
-- column removes it here.
ALTER TABLE billing.payments DROP COLUMN credit_grant_snapshot;
