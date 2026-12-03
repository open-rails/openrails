package findings

import "time"

// thresholdHold quiets a rate or balance finding that crosses its line and
// back: one alert a day at most.
const thresholdHold = 24 * time.Hour

// Every finding type. A type raised anywhere is registered here
// (TestEveryRaisedTypeIsRegistered).
var registry = []Spec{
	// Stored cards.
	{Type: "card.account_updater.unapplied", Label: "Card update could not be applied", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "card.account_updater.unauthorized", Label: "Card vault refused the account updater", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "card.vault.card_gone", Label: "Card vault no longer holds a card", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},

	// The catalog. An unmapped price's orphans (blocks.KindPriceUnmapped) are
	// its records: the subscriptions billing it, or the price alone.
	{Type: "catalog.price.unmapped", Label: "Provider price maps to no price", Severity: SeverityMedium, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertEmail, Kept: true},

	// Consistency of OpenRails' own records and configuration.
	{Type: "consistency.dangling_billing_policy", Label: "Billing policy names nothing", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "consistency.dormant_usage", Label: "Metered prices without an event store", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "consistency.duplicate_gateway_account", Label: "Two PSPs share one gateway account", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "consistency.duplicate.ownership", Label: "Customer holds a product twice", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "consistency.duplicate.provider_charge", Label: "Bill charged more than its total", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "consistency.ledger.unbooked", Label: "Provider event the ledger could not book", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "consistency.merchant_config.accounting_timezone", Label: "Accounting time zone invalid", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "consistency.merchant_config.ignored_field", Label: "Configuration declares a field OpenRails does not read", Severity: SeverityLow, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "consistency.merchant_config.not_served", Label: "Merchant configuration not served", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "consistency.merchant_config.undeclared_account", Label: "Configuration names an undeclared account", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "consistency.reference.source_reference", Label: "Access whose source is gone", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertWebhook},
	{Type: "consistency.refund_access", Label: "Refunded payment's access not revoked", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "consistency.stripe_payment_method_detached", Label: "Stripe card detached", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "consistency.subscription.duplicate", Label: "Customer billed twice for one product", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "consistency.stripe_webhook_endpoint", Label: "Stripe webhook endpoint not registered", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},

	// Credit balances.
	{Type: "credits.dispute_credit", Label: "Won dispute left a customer credit", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPerson, Alert: AlertNone},

	// Derivations converge repairs; those it repairs as it sees them are a log.
	{Type: "derive.access.unjustified", Label: "Access without a source", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "derive.grant_effect.mismatch", Label: "Access out of step with its grant", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "derive.grant.excess", Label: "Grant of a refunded payment", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "derive.grant.missing", Label: "Paid without access", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "derive.subscription.missing", Label: "Subscription grant restored", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPass, Alert: AlertNone},

	// Lifecycle: OpenRails' own operation.
	{Type: "life.alerts.undeliverable", Label: "Alerts cannot be delivered", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseType, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	// One per cause work waits on (blocks.Cause, its key the cause key):
	// releasing the cause closes it. A trip alerts through its hold's own
	// alert.
	{Type: "life.block.breaker", Label: "Destructive actions tripped their breaker", Severity: SeverityCritical, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertNone},
	{Type: "life.block.destructive", Label: "Work waits for the merchant's destructive arming", Severity: SeverityHigh, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.block.psp_credentials", Label: "Work waits for a PSP's credentials", Severity: SeverityHigh, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.block.solana_plan_owner", Label: "Solana renewals wait for the key that owns their plan", Severity: SeverityHigh, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.block.rebills", Label: "Charges wait for the merchant's rebills", Severity: SeverityHigh, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.block.writes", Label: "Provider work waits for the merchant's writes", Severity: SeverityHigh, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertEmail, Hold: thresholdHold},
	// The processes running OpenRails on the database disagree
	// (replicaset): on what the merchant's provider writes depend on, which
	// then wait and make it critical, or on their version.
	{Type: "life.replica_set", Label: "Replicas disagree", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.cadence.unknown", Label: "Price without a billing cadence", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.catalog.conflicts", Label: "Catalog file conflicts with console edits", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.ccbill.reactivation_unapplied", Label: "CCBill reactivation not applied", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.charge_after_cancel", Label: "Charged after cancellation", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.customer.messages_rate_limited", Label: "Customer messages rate-limited", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.customer.messages_sender_refused", Label: "Mail server refused the sender", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.customer.messages_send_failing", Label: "Customer messages keep failing to send", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.customer.messages_no_sender", Label: "Customer messages have no sender", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.decline.unmapped", Label: "Decline code without a meaning", Severity: SeverityLow, Class: ClassInfo, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertNone},
	// A breaker trip, one per trip; it alerts as itself (alertjob.HoldAlert).
	{Type: "life.checkout_session.late_payment", Label: "Payment after its checkout closed", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.disputes.customer_review", Label: "Customer with disputes to review", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.disputes.response_waiting", Label: "Payment protection waiting", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.disputes.threshold", Label: "Dispute rate past its program's threshold", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.due_pass.refused", Label: "Renewal the due pass could not bill", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.dunning.funnel", Label: "Dunning funnel", Severity: SeverityLow, Class: ClassInfo, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertNone},
	{Type: "life.history.unknown_schedule", Label: "NMI history names an unknown schedule", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.history.unplaced", Label: "NMI transaction placed on no subscription", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.invoice.late_payment", Label: "Payment after its invoice closed", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.operation.fenced_outcome", Label: "Provider answer reached a finished operation", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.payment_page.unreachable", Label: "Payment page unreachable", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.payments.new_card_decline_spike", Label: "New-card declines spiked", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.payments.rebill_failure_spike", Label: "Rebill failures spiked", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.payments.system_errors", Label: "Provider system errors", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.price_migration.blocked", Label: "Price migration blocked", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.provider_intent.abandoned", Label: "Provider operations abandoned", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.provider_intent.stuck", Label: "Provider operations stuck", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.rebill.missed", Label: "NMI rebill missed", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.refund.unresolved", Label: "Refund outcome unknown", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.renewal.held", Label: "Renewals held past their allowance", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "life.renewal.vault_missing", Label: "Renewal card missing at NMI", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.sale.card_not_saved", Label: "Sale's card not saved", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.sale.released_unconfirmed", Label: "Sale released unconfirmed", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.sale.unresolved", Label: "Sale outcome unknown", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.sale.vault_missing", Label: "Saved card missing at NMI", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.solana.cranker_low_gas", Label: "Solana cranker low on gas", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.submission.unresolved", Label: "Renewal charge outcome unknown", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.schedule.off_cadence", Label: "Provider bills off its accepted schedule", Severity: SeverityMedium, Class: ClassIssue, Cause: "subscription", Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.schedule.unresolved", Label: "Provider schedules with unproven terms", Severity: SeverityMedium, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRead, Alert: AlertWebhook},
	{Type: "life.subscription.price_mismatch", Label: "Provider bills other terms than the price", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.subscription.unattributed", Label: "Provider subscription naming no plan or customer", Severity: SeverityHigh, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertEmail},
	// Orphans (blocks.Keep) of causes one of many alike: one finding per
	// cause, alerting once per PSP while one is open.
	{Type: "life.charge.unknown", Label: "Provider events on an unknown charge", Severity: SeverityHigh, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertEmail, Group: true, Kept: true},
	{Type: "life.customer.unlinked", Label: "Provider customer linked to no customer", Severity: SeverityHigh, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertEmail, Group: true, Kept: true},
	{Type: "life.subscription.unknown", Label: "Provider events on an unknown subscription", Severity: SeverityHigh, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertEmail, Group: true, Kept: true},
	{Type: "life.terminal_outcome.held", Label: "Subscription endings held", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.tier_change.proration_unresolved", Label: "Upgrade proration unknown", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.tier_change.provider_update_stuck", Label: "Upgrade stuck at the provider", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.unverified.backlog", Label: "Subscriptions awaiting a provider read", Severity: SeverityLow, Class: ClassInfo, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertNone},
	{Type: "life.unverified.unresolved", Label: "Subscriptions no provider read settles", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "life.webhook.replay_refused", Label: "Replayed provider webhook refused", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.webhooks.silent", Label: "Provider webhooks silent", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertEmail, Hold: thresholdHold},

	// Imports: a cause many imported subscriptions share, each a record.
	{Type: "import.access.shortened", Label: "Imported access ended at its paid-through", Severity: SeverityLow, Class: ClassInfo, Cause: "read", Resolver: ResolvedByPass, Alert: AlertNone},
	{Type: "import.reads.awaiting", Label: "Imported subscriptions awaiting a provider read", Severity: SeverityLow, Class: ClassInfo, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertNone},
	{Type: "import.subscription.conflict", Label: "Book ends subscriptions the provider holds live", Severity: SeverityMedium, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRead, Alert: AlertWebhook},
	{Type: "import.subscription.unreadable", Label: "Imported subscriptions no read can place", Severity: SeverityMedium, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRead, Alert: AlertWebhook},

	// Customer notices converge sends: a log.
	{Type: "notify.access_ended.missing", Label: "Access-ended notice sent", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPass, Alert: AlertNone},

	// Proposals: each a change a person approves or dismisses; one alert per
	// type and PSP while any is open, and another for a graver one.
	{Type: "pull.bill.overpaid", Label: "One-off bill charged more than its total", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "pull.bill.unresolved", Label: "Provider receipt on no schedule", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "pull.cancellation.capped", Label: "Pass stopped at its cancellation budget", Severity: SeverityCritical, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "pull.charge.after_cancel", Label: "Provider charged after cancellation", Severity: SeverityCritical, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "pull.charge.missing", Label: "Provider charge not recorded", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertEmail},
	{Type: "pull.charge.unconfirmed", Label: "CCBill rebill unconfirmed", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertWebhook},
	{Type: "pull.dispute.chargeback", Label: "Chargeback on a live subscription", Severity: SeverityCritical, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertEmail},
	{Type: "pull.payment_method.mismatch", Label: "Card differs at the provider", Severity: SeverityMedium, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertNone},
	{Type: "pull.refund.missing", Label: "Provider refund not recorded", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertEmail},
	{Type: "pull.reversal.unlinked", Label: "Reversal of an unknown sale", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertWebhook},
	{Type: "pull.subscription.dead", Label: "Subscription ended at the provider", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertWebhook},
	{Type: "pull.subscription.drift", Label: "Provider schedule bills other terms", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertWebhook},
	{Type: "pull.subscription.duplicate", Label: "Customer billed twice at the provider", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertEmail},
	{Type: "pull.subscription.evidence_stale", Label: "Cancellation withheld on old evidence", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "pull.subscription.facts", Label: "Provider states other subscription facts", Severity: SeverityMedium, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertNone},
	{Type: "pull.subscription.mismatch", Label: "Subscription status differs at the provider", Severity: SeverityMedium, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertWebhook},
	{Type: "pull.subscription.missing", Label: "Provider bills an unknown subscription", Severity: SeverityCritical, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertEmail},
	{Type: "pull.subscription.orphaned_schedule", Label: "Provider schedule outlives its subscription", Severity: SeverityMedium, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertWebhook},
	{Type: "pull.subscription.provider_absent", Label: "Provider has no such subscription", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertWebhook},
}
