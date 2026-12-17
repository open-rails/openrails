package reconcile

import "time"

// FirstPeriodStrategy selects how an undated subscription's first period is
// decided from a provider read.
type FirstPeriodStrategy uint8

const (
	FirstPeriodNone FirstPeriodStrategy = iota
	FirstPeriodStripe
	FirstPeriodCCBill
	FirstPeriodNMISchedule
)

// ProviderTraits captures per-provider reconciliation semantics that the
// generic capability flags alone cannot express.
type ProviderTraits struct {
	// AbsenceMeansCanceled: the provider's subscription listing only contains
	// LIVE subscriptions, so a local-live subscription that is absent remotely
	// is dead at the rail (guarded by the circuit breaker).
	AbsenceMeansCanceled bool
	// PaymentMethodsExhaustive: the vault listing is the complete roster, so a
	// local payment method missing from it no longer exists at the rail.
	PaymentMethodsExhaustive bool
	// BillsOnlyWhenPulled: the rail never bills on its own; OpenRails pulls
	// each renewal, so a rail subscription left live after a local cancel
	// charges nothing.
	BillsOnlyWhenPulled bool
	// BlocksRemoteMaterialization: remote-only subscriptions on this rail
	// cannot be auto-materialized without their accepted purchase and verified
	// settlement receipt.
	BlocksRemoteMaterialization bool
	// RecoversUsagePayments: observed receipts of usage invoices are qualified
	// through the canonical usage-payment writer before subscription diffing.
	RecoversUsagePayments bool
	// RosterAdvanceNeedsChargeEvidence: a future billing boundary on the roster
	// cannot advance a period without charge evidence when the bulk transaction
	// report omits schedule identity.
	RosterAdvanceNeedsChargeEvidence bool
	// ProviderOwnsPastDueRetries: the provider runs its own dunning retries, so
	// a remote past_due subscription stays past_due regardless of local age.
	ProviderOwnsPastDueRetries bool
	// SupportsResumeDecision: a missed cycle while OpenRails was not collecting
	// can resume on the schedule's current period.
	SupportsResumeDecision bool
	// FirstPeriod selects how undated subscriptions resolve their first period.
	FirstPeriod FirstPeriodStrategy
	// CorrelatesByScheduleVaultOrder: transactions correlate via NMI's
	// schedule/order/vault rules rather than direct subscription ID lookup.
	CorrelatesByScheduleVaultOrder bool
	// VaultChargeRequiresRecurring: a remote subscription's vault-matched
	// charges must be marked recurring and have a single subscription on the
	// vault.
	VaultChargeRequiresRecurring bool
	// ChecksScheduleTermsDrift: compare live remote schedule terms (amount,
	// vault, paused) against local subscription terms.
	ChecksScheduleTermsDrift bool
	// UsesPaymentIntentAliases: charges may alias local PaymentIntent rows and
	// refunds may look up the original payment by PaymentIntent. A fetcher
	// without a PaymentAliasResolver holds such a charge for review.
	UsesPaymentIntentAliases bool
	// RailRefundRule: a refund is recorded only through the fetcher's
	// RefundDiffer; without one it is held for review.
	RailRefundRule bool
	// UnsignedCallbacks: the provider signs no callback, so every read
	// confirms the rebills callbacks reported (CallbackRebillConfirmer); a
	// fetcher that cannot fails the pass.
	UnsignedCallbacks bool
	// IgnoresWonDisputes: a dispute whose raw status is "won" is not reported
	// as an active chargeback finding.
	IgnoresWonDisputes bool
	// ChecksLapseInDoubt: a local cancel/lapse contradicted by an active roster
	// entry is flagged as a lapse in doubt.
	ChecksLapseInDoubt bool
	// StoppedRebillingOnlyRawStatuses: raw statuses on a canceled remote
	// subscription that indicate rebilling stopped while paid access remains.
	StoppedRebillingOnlyRawStatuses []string
	// SettlesFullRead: full subscription reads settle unknown terms, history,
	// and cards on the rail.
	SettlesFullRead bool
	// LinksBackfillReversals: pulled refunds and chargebacks are linked to
	// local charges inline during subscription payment backfill.
	LinksBackfillReversals bool
	// DeclinesRequireProviderBill: schedule decline attempts are only placed
	// when accompanied by a ProviderBill (e.g. Stripe invoice).
	DeclinesRequireProviderBill bool
	// RenewalDeadline is how long past period end a renewal may go unseen
	// before it is overdue (zero defaults to PeriodGrace).
	RenewalDeadline time.Duration
}

// TraitsFor returns the reconciliation traits for provider p.
func TraitsFor(p Provider) ProviderTraits {
	switch p {
	case ProviderNMI:
		return ProviderTraits{
			AbsenceMeansCanceled:             true,
			PaymentMethodsExhaustive:         true,
			RecoversUsagePayments:            true,
			RosterAdvanceNeedsChargeEvidence: true,
			SupportsResumeDecision:           true,
			FirstPeriod:                      FirstPeriodNMISchedule,
			CorrelatesByScheduleVaultOrder:   true,
			VaultChargeRequiresRecurring:     true,
			ChecksScheduleTermsDrift:         true,
			RailRefundRule:                   true,
			SettlesFullRead:                  true,
			LinksBackfillReversals:           true,
			RenewalDeadline:                  NMIRebillDeadline,
		}
	case ProviderStripe:
		return ProviderTraits{
			ProviderOwnsPastDueRetries:  true,
			FirstPeriod:                 FirstPeriodStripe,
			UsesPaymentIntentAliases:    true,
			IgnoresWonDisputes:          true,
			DeclinesRequireProviderBill: true,
		}
	case ProviderCCBill:
		return ProviderTraits{
			FirstPeriod:                     FirstPeriodCCBill,
			ChecksLapseInDoubt:              true,
			UnsignedCallbacks:               true,
			StoppedRebillingOnlyRawStatuses: []string{"CANCELLATION", "1"},
		}
	case ProviderSolana:
		return ProviderTraits{
			BillsOnlyWhenPulled:         true,
			BlocksRemoteMaterialization: true,
		}
	default:
		return ProviderTraits{}
	}
}
