-- A customer's own sign-in at its merchant. A standalone server's accounts
-- are every merchant's to sign in with: one names a merchant's customer only
-- once that customer signed in there itself, never for a row a merchant made.
ALTER TABLE billing.customers ADD COLUMN signed_in_at timestamptz;
COMMENT ON COLUMN billing.customers.signed_in_at IS 'When the customer first signed in here with a credential its issuer gave it: never a merchant''s assertion, a pay URL or a host''s mapping. NULL until then. A standalone server names a customer from its own accounts only once it is set. An archive never carries it.';
