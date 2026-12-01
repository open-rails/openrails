-- The client network a customer-present card attempt came from, for the
-- card-testing signals: a keyed hash of its IPv6 /64 or IPv4 /24, never the
-- address. Its key is the merchant's for the attempt's UTC day, held in the
-- abuse state and gone within two days.
ALTER TABLE billing.payment_attempts ADD COLUMN client_network text CHECK (client_network ~ '^[A-Za-z0-9_-]{22}$');
COMMENT ON COLUMN billing.payment_attempts.client_network IS 'A keyed hash (HMAC-SHA256, its first 16 bytes in unpadded base64url) of the client network the customer attempted from: an IPv6 /64, an IPv4 /24. Its key is the merchant''s for the attempt''s UTC day, kept in the abuse state (never here) and gone within two days: equal hashes on one day are one network; no address can be read back. NULL when no customer was present or the address was unknown.';
