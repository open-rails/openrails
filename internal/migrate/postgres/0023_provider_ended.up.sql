-- A cancel that ends a subscription at its provider before its paid period
-- ends is final: nothing is left there to resume.
ALTER TABLE billing.subscriptions ADD COLUMN provider_ended_at timestamptz;
ALTER TABLE billing.subscriptions ADD CONSTRAINT subscriptions_provider_ended_canceled_check CHECK (status = 'canceled' OR provider_ended_at IS NULL);
COMMENT ON COLUMN billing.subscriptions.provider_ended_at IS 'When OpenRails ended the subscription at its provider ahead of its paid period''s end: a Stripe subscription canceled while not paid up, or found delinquent when its cancel is sent, is ended at once, which stops the retries of its open invoice. Set, the cancel is final; access still runs to ended_at. NULL otherwise.';
