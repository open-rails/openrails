package findings

import "time"

// thresholdHold quiets a rate or balance finding that crosses its line and
// back: one alert a day at most.
const thresholdHold = 24 * time.Hour

// Every finding type. A type raised anywhere is registered here
// (TestEveryRaisedTypeIsRegistered).
var registry = []Spec{
	// The books: postings the general ledger could not make.
	{Type: "books.account.opened_late", Label: "Ledger account opened after its books started", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPerson, Alert: AlertNone},
	{Type: "books.adjustment.unapplied", Label: "Provider adjustment not booked", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "books.credit.unapplied", Label: "Credit purchase not booked", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "books.credit.unbooked", Label: "Credit refund not booked", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "books.dispute.customer_credit", Label: "Won dispute left a customer credit", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPerson, Alert: AlertNone},
	{Type: "books.entry.missing", Label: "Payment missing its ledger entry", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "books.fee.unread", Label: "Stripe fees unread", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "books.line.unapplied", Label: "Invoice line not booked", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "books.payment.pruned", Label: "Booked payment pruned", Severity: SeverityHigh, Class: ClassIssue, Cause: "run", Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "books.payout.unread", Label: "Stripe payouts unread", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "books.reversal.misbalanced", Label: "Reversal misbalanced in the ledger", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "books.sign_breach", Label: "Ledger account crossed its sign rule", Severity: SeverityHigh, Class: ClassIssue, Cause: "account", Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "books.subscription.pruned", Label: "Recognising subscription pruned", Severity: SeverityHigh, Class: ClassIssue, Cause: "run", Resolver: ResolvedByPerson, Alert: AlertEmail},

	// Stored cards.
	{Type: "card.account_updater.unapplied", Label: "Card update could not be applied", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "card.account_updater.unauthorized", Label: "Card vault refused the account updater", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},

	// The catalog.
	{Type: "catalog.price.unmapped", Label: "Provider price maps to no price", Severity: SeverityHigh, Class: ClassIssue, Cause: "price", Resolver: ResolvedByRecovery, Alert: AlertEmail},

	// Consistency of OpenRails' own records and configuration.
	{Type: "consistency.dangling_billing_policy", Label: "Billing policy names nothing", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "consistency.dormant_usage", Label: "Usage catalog without an event store", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "consistency.duplicate_gateway_account", Label: "Two PSPs share one gateway account", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "consistency.duplicate.ownership", Label: "Customer holds a product twice", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "consistency.duplicate.provider_charge", Label: "Bill charged more than its total", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "consistency.ledger.unbooked", Label: "Provider event the ledger could not book", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "consistency.merchant_config.accounting_timezone", Label: "Accounting time zone invalid", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "consistency.merchant_config.not_served", Label: "Merchant configuration not served", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "consistency.merchant_config.undeclared_account", Label: "Configuration names an undeclared account", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "consistency.reference.source_reference", Label: "Access whose source is gone", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertWebhook},
	{Type: "consistency.refund_access", Label: "Refunded payment's access not revoked", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "consistency.stripe_payment_method_detached", Label: "Stripe card detached", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "consistency.stripe_webhook_endpoint", Label: "Stripe webhook endpoint not registered", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},

	// Derivations converge repairs; those it repairs as it sees them are a log.
	{Type: "derive.access.unjustified", Label: "Access without a source", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "derive.credit_refunding.mismatch", Label: "Refunded credit lot repaired", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPass, Alert: AlertNone},
	{Type: "derive.grant_effect.excess", Label: "Ended grant's access removed", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPass, Alert: AlertNone},
	{Type: "derive.grant_effect.mismatch", Label: "Access out of step with its grant", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "derive.grant_effect.missing", Label: "Grant's access restored", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPass, Alert: AlertNone},
	{Type: "derive.grant.excess", Label: "Grant of a refunded payment", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "derive.grant.missing", Label: "Paid without access", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "derive.subscription.missing", Label: "Subscription grant restored", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPass, Alert: AlertNone},
	{Type: "derive.wallet.missing", Label: "Wallet credit restored", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPass, Alert: AlertNone},

	// Lifecycle: OpenRails' own operation.
	{Type: "life.cadence.unknown", Label: "Price without a billing cadence", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.catalog.conflicts", Label: "Catalog file conflicts with console edits", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.ccbill.reactivation_unapplied", Label: "CCBill reactivation not applied", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.charge_after_cancel", Label: "Charged after cancellation", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.customer_action_rate.exceeded", Label: "Customer card removals past their rate", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.customer.messages_rate_limited", Label: "Customer messages rate-limited", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.customer.messages_sender_refused", Label: "Mail server refused the sender", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.decline.unmapped", Label: "Decline code without a meaning", Severity: SeverityLow, Class: ClassInfo, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertNone},
	// The hold alerts as itself (alertjob.HoldAlert).
	{Type: "life.destructive.hold", Label: "Destructive actions held", Severity: SeverityCritical, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertNone},
	{Type: "life.destructive_rate.tripped", Label: "Destructive actions past their ceiling", Severity: SeverityCritical, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.destructive_rate.warning", Label: "Destructive actions near their ceiling", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertWebhook, Hold: thresholdHold},
	{Type: "life.disputes.customer_review", Label: "Customer with disputes to review", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.disputes.response_waiting", Label: "Dispute responses waiting", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.disputes.threshold", Label: "Dispute rate past its program's threshold", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.disputes.unknown_charge", Label: "Dispute of an unknown charge", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.due_pass.refused", Label: "Renewal the due pass could not bill", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.dunning.funnel", Label: "Dunning funnel", Severity: SeverityLow, Class: ClassInfo, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertNone},
	{Type: "life.history.unknown_schedule", Label: "NMI history names an unknown schedule", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.history.unplaced", Label: "NMI transaction placed on no subscription", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.invoice.late_payment", Label: "Payment after its invoice closed", Severity: SeverityCritical, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.payment_page.unreachable", Label: "Payment page unreachable", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.payments.new_card_decline_spike", Label: "New-card declines spiked", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.payments.rebill_failure_spike", Label: "Rebill failures spiked", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.payments.system_errors", Label: "Provider system errors", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.price_migration.blocked", Label: "Price migration blocked", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.price_migration.stopped", Label: "Price migration stopped", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.provider_cancel.held", Label: "Provider cancellations held", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.provider_intent.abandoned", Label: "Provider operations abandoned", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.provider_intent.held_bulk", Label: "Provider operations held in bulk", Severity: SeverityCritical, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.provider_intent.stuck", Label: "Provider operations stuck", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.rebill.missed", Label: "NMI rebill missed", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.refund.unresolved", Label: "Refund outcome unknown", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.renewal.held", Label: "Renewals held past their allowance", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "life.sale.card_not_saved", Label: "Sale's card not saved", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.sale.released_unconfirmed", Label: "Sale released unconfirmed", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.sale.unresolved", Label: "Sale outcome unknown", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.solana.cranker_low_gas", Label: "Solana cranker low on gas", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertEmail, Hold: thresholdHold},
	{Type: "life.submission.unresolved", Label: "Renewal charge outcome unknown", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.subscription.price_mismatch", Label: "Provider bills other terms than the price", Severity: SeverityMedium, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.subscription.unattributed", Label: "Provider subscription with no customer", Severity: SeverityHigh, Class: ClassIssue, Cause: "cause", Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.terminal_outcome.held", Label: "Subscription endings held", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.tier_change.proration_unresolved", Label: "Upgrade proration unknown", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.tier_change.provider_update_stuck", Label: "Upgrade stuck at the provider", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertEmail},
	{Type: "life.unverified.backlog", Label: "Subscriptions awaiting a provider read", Severity: SeverityLow, Class: ClassInfo, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertNone},
	{Type: "life.unverified.unresolved", Label: "Subscriptions no provider read settles", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPass, Alert: AlertEmail},
	{Type: "life.webhook.replay_refused", Label: "Replayed provider webhook refused", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "life.webhooks.silent", Label: "Provider webhooks silent", Severity: SeverityHigh, Class: ClassIssue, Cause: CauseSubject, Resolver: ResolvedByPass, Alert: AlertEmail, Hold: thresholdHold},

	// Import findings of the host's legacy book, one per type until the
	// general import replaces them.
	{Type: "life.import.anchor_unconfirmed", Label: "Imported anchor unconfirmed", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.import.end_contradicted", Label: "Imported end contradicted", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.import.end_unknown", Label: "Imported subscriptions without an end", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.import.no_recurring_anchor", Label: "Imported subscriptions without an anchor", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.import.paid_through_refuted", Label: "Imported paid-through refuted", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.import.price_unknown", Label: "Imported subscriptions without a price", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.import.purchase_amount_unknown", Label: "Imported purchases without an amount", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.import.purchase_refused", Label: "Imported purchases refused", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.import.reported_attempt_corrected", Label: "Reported attempt corrected", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPerson, Alert: AlertNone},
	{Type: "life.import.runway_refuted", Label: "Imported runway refuted", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.import.schedule_unresolved", Label: "Imported schedules unresolved", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.import.start_unknown", Label: "Imported subscriptions without a start", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "life.import.transaction_reattributed", Label: "Imported transaction reattributed", Severity: SeverityMedium, Class: ClassInfo, Resolver: ResolvedByRecovery, Alert: AlertNone},
	{Type: "life.import.transaction_ref_refused", Label: "Imported transaction references refused", Severity: SeverityHigh, Class: ClassIssue, Resolver: ResolvedByPerson, Alert: AlertWebhook},
	{Type: "life.import.transaction_unverified", Label: "Imported transactions unverified", Severity: SeverityMedium, Class: ClassIssue, Resolver: ResolvedByRecovery, Alert: AlertWebhook},

	// Customer notices converge sends: a log.
	{Type: "notify.access_ended.missing", Label: "Access-ended notice sent", Severity: SeverityLow, Class: ClassInfo, Resolver: ResolvedByPass, Alert: AlertNone},

	// Proposals: each a change a person approves or dismisses; one alert per
	// type and PSP while any is open.
	{Type: "pull.bill.overpaid", Label: "One-off bill charged more than its total", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "pull.bill.settlement_conflict", Label: "Bill settled two ways", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "pull.bill.unresolved", Label: "Provider receipt on no schedule", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRecovery, Alert: AlertWebhook},
	{Type: "pull.cancellation.capped", Label: "Pass stopped at its cancellation budget", Severity: SeverityCritical, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "pull.charge.after_cancel", Label: "Provider charged after cancellation", Severity: SeverityCritical, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
	{Type: "pull.charge.after_cancellation", Label: "Provider charge after a final cancellation", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertEmail},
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
	{Type: "pull.subscription.paid_through", Label: "Provider states another paid-through", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByRead, Alert: AlertNone},
	{Type: "pull.subscription.provider_absent", Label: "Provider has no such subscription", Severity: SeverityHigh, Class: ClassProposal, Cause: CauseSubject, Resolver: ResolvedByPerson, Alert: AlertWebhook},
}
