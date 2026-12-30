ALTER TABLE billing.merchant_config_changes
    DROP CONSTRAINT merchant_config_changes_object_type_check,
    ADD CONSTRAINT merchant_config_changes_object_type_check
        CHECK (object_type IN ('product', 'price', 'meter', 'allowance', 'grant', 'merchant', 'messages', 'psp', 'custodian', 'controls', 'customer', 'discount', 'discount_code', 'tax_provider', 'shipping_rate', 'shipping_provider', 'held_mail'));
