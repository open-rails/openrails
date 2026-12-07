-- A recurring price may deliver a fixed credit_grant lot per settled cycle
-- (funding_source = 'recurring'), with its own expires_after_days independent
-- of the billing cycle.

ALTER TABLE billing.wallet_grants DROP CONSTRAINT wallet_grants_funding_source_check;
ALTER TABLE billing.wallet_grants ADD CONSTRAINT wallet_grants_funding_source_check CHECK (
    funding_source IN ('purchase', 'recurring', 'grant', 'promotion', 'import')
);

ALTER TABLE billing.wallet_grants DROP CONSTRAINT wallet_grants_funding_check;
ALTER TABLE billing.wallet_grants ADD CONSTRAINT wallet_grants_funding_check CHECK (
    (funding_source IN ('purchase', 'recurring')) = (paid_amount > 0) OR funding_source = 'import'
);

COMMENT ON COLUMN billing.wallet_grants.funding_source IS 'purchase and recurring were paid (a one-off invoice line, or a recurring price''s cycle); grant and promotion were given; import came from another system and may declare what was paid.';
