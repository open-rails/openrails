ALTER TABLE billing.subscription_changes
    DROP CONSTRAINT subscription_changes_price_migration_blocked_check,
    ADD CONSTRAINT subscription_changes_price_migration_blocked_check CHECK (
        kind <> 'price_migration_blocked' OR (
            price_migration_id IS NOT NULL
            AND from_price_id IS NOT NULL
            AND decision IN (
                'rail_requires_user_action',
                'target_price_missing_rail_config',
                'rail_push_failed',
                'price_change_currency_mismatch',
                'price_change_target_archived',
                'calendar_change_unsupported',
                'nmi_interval_mismatch',
                'nmi_amount_not_cent_representable',
                'nmi_named_plan',
                'nmi_plan_payments_unknown',
                'nmi_schedule_missing',
                'subscription_item_cadence_mismatch'
            )
        )
    );
