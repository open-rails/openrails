package decline

import (
	"fmt"
	"slices"

	"github.com/open-rails/openrails/billing"
)

// defaultCascadeReasons is the canonical list of decline reasons eligible for
// cascading failover to a secondary PSP when no custom list is configured.
var defaultCascadeReasons = []billing.DeclineReason{
	// Gateway, processor, and merchant-account faults.
	billing.DeclineProcessingError,
	billing.DeclineCommunicationError,
	billing.DeclineIssuerUnavailable,
	billing.DeclineGatewayRejected,
	billing.DeclineMerchantConfig,
	billing.DeclineBrandNotAccepted,
	billing.DeclineCurrencyNotSupported,

	// Issuer soft and routing-sensitive declines.
	billing.DeclineDoNotHonor,
	billing.DeclineGeneric,
	billing.DeclineTryAgainLater,
	billing.DeclineRetryLater,
	billing.DeclineCallIssuer,
}

// DefaultCascadeReasons returns a fresh copy of the default failover-eligible
// decline reasons.
func DefaultCascadeReasons() []billing.DeclineReason {
	return slices.Clone(defaultCascadeReasons)
}

// IsHardBlockedForFailover reports a decline reason that must never cascade to
// another PSP: fraud or network stops, bad cardholder data, 3DS challenges,
// duplicate transactions, malformed requests, or expired payment pages.
func IsHardBlockedForFailover(r billing.DeclineReason) bool {
	switch r {
	// Fraud, compromise, and network stop orders.
	case billing.DeclineFraudulent,
		billing.DeclineSuspectedFraud,
		billing.DeclineSecurityViolation,
		billing.DeclineStolenCard,
		billing.DeclineLostCard,
		billing.DeclinePickupCard,
		billing.DeclineRestrictedCard,
		billing.DeclineBlockedByPSP,
		billing.DeclineStopRecurring:
		return true

	// Bad cardholder data or unsupported card/transaction type.
	case billing.DeclineIncorrectNumber,
		billing.DeclineNoSuchIssuer,
		billing.DeclineInvalidAccount,
		billing.DeclineExpiredCard,
		billing.DeclineInvalidExpiry,
		billing.DeclineIncorrectCVC,
		billing.DeclineIncorrectZip,
		billing.DeclineIncorrectAddress,
		billing.DeclineInvalidPIN,
		billing.DeclineUpdateCardholderData,
		billing.DeclineTransactionNotAllowed,
		billing.DeclineCardNotSupported:
		return true

	// 3DS challenge, deduplication, malformed request, or expired checkout.
	case billing.DeclineAuthenticationRequired,
		billing.DeclineDuplicateTransaction,
		billing.DeclineInvalidRequest,
		billing.DeclinePaymentPageExpired:
		return true

	default:
		return false
	}
}

// FailoverPolicy configures which classified declines may cascade to another
// PSP. Empty CascadeReasons falls back to DefaultCascadeReasons.
type FailoverPolicy struct {
	CascadeReasons           []billing.DeclineReason
	CascadeInsufficientFunds bool
}

// ValidateFailoverReasons refuses unrecognized, unknown, hard-blocked, or
// separately gated decline reasons so misconfiguration fails loudly.
func ValidateFailoverReasons(list []billing.DeclineReason) error {
	for _, r := range list {
		if r == "" || r == billing.DeclineUnknown {
			return fmt.Errorf("invalid failover decline reason %q: unknown decline reasons cannot be cascaded", r)
		}
		if IsHardBlockedForFailover(r) {
			return fmt.Errorf("invalid failover decline reason %q: hard-blocked for failover", r)
		}
		if r == billing.DeclineInsufficientFunds || r == billing.DeclineOverLimit {
			return fmt.Errorf("invalid failover decline reason %q: enable cascade_insufficient_funds instead", r)
		}
		if _, known := reasons[r]; !known {
			return fmt.Errorf("invalid failover decline reason %q: unrecognized decline reason", r)
		}
	}
	return nil
}

// ShouldCascade reports whether a declined payment verdict may cascade to a
// secondary PSP under policy. Network no-reattempt advice, non-recoverable
// actions, and hard-blocked reasons always refuse cascading.
func ShouldCascade(verdict Result, policy FailoverPolicy) bool {
	if verdict.NoReattempt || verdict.Action == NonRecoverable || IsHardBlockedForFailover(verdict.Reason) {
		return false
	}
	if verdict.Reason == billing.DeclineInsufficientFunds || verdict.Reason == billing.DeclineOverLimit {
		return policy.CascadeInsufficientFunds
	}
	allowed := policy.CascadeReasons
	if len(allowed) == 0 {
		allowed = defaultCascadeReasons
	}
	return slices.Contains(allowed, verdict.Reason)
}

// IsPSPHealthFailure reports whether verdict indicates a PSP availability,
// transport, processor, or merchant-account configuration failure that counts
// against the PSP's circuit breaker. Customer and issuer declines never count.
func IsPSPHealthFailure(verdict Result) bool {
	switch verdict.Reason {
	case billing.DeclineProcessingError,
		billing.DeclineCommunicationError,
		billing.DeclineIssuerUnavailable,
		billing.DeclineMerchantConfig:
		return true
	default:
		return false
	}
}
