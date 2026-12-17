package intents

import (
	"errors"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// NonexecutionRenewalExpired records an unsent scheduled renewal retry's expiry.
const NonexecutionRenewalExpired = "renewal_elapsed"

// ValidateSubscriptionCollectionTerminal retains the accepted obligation and
// terminal evidence through archive/reload. Generic terminal statuses,
// disappeared provider searches and expired leases are not retry authority.
func ValidateSubscriptionCollectionTerminal(in gen.BillingAction) error {
	if _, err := subscriptions.DecodeSubscriptionCollectionPayload(in); err != nil {
		return err
	}
	parsed, err := ParseActionOutcome(in)
	if err != nil {
		return err
	}
	refusal, declined, err := loadRebillDecline(in)
	if err != nil {
		return err
	}
	stripeRefusal, stripeDeclined, err := LoadStripeRecurringDecline(in)
	if err != nil {
		return err
	}
	if parsed.HasReceipt && (declined || stripeDeclined || parsed.HasNonexecution) {
		return errors.New("engine receipt contradicts retained refusal")
	}
	if in.Status == StatusSucceeded {
		if !parsed.HasReceipt {
			return errors.New("engine success has no qualified receipt")
		}
		return nil
	}
	if in.Status == StatusDiscarded || in.Status == StatusSuperseded {
		if parsed.HasReceipt || declined || stripeDeclined || in.SentAttempt != nil || parsed.SubmittedAt != "" {
			return errors.New("submitted or settled engine operation cannot be discarded or superseded")
		}
		return nil
	}
	if in.Status != StatusFailedTerminal || parsed.HasReceipt || len(in.ResultEvidence) == 0 {
		return errors.New("engine operation has no qualified terminal outcome")
	}
	if stripeDeclined {
		if !parsed.Declined || parsed.NotExecuted || parsed.ResponseCode != 0 || parsed.FailureCode != stripeRefusal.Code || parsed.StripePaymentIntentID != stripeRefusal.PaymentIntentID {
			return errors.New("Stripe decline projection contradicts custody")
		}
		return nil
	}
	if declined {
		if !parsed.Declined || parsed.NotExecuted || parsed.ResponseCode != refusal.ResponseCode {
			return errors.New("engine decline projection contradicts custody")
		}
		return nil
	}
	submitted := parsed.SubmittedAt != ""
	unsentExpiry := parsed.NotExecutedCode == NonexecutionRenewalExpired && !submitted && in.SentAttempt == nil
	if !parsed.NotExecuted || parsed.Declined || (!validCollectionNonexecutionCode(parsed.NotExecutedCode) && !unsentExpiry) {
		return errors.New("engine nonexecution is unproven")
	}
	if submitted {
		code, _ := parsed.Nonexecution.Refusal()
		// An operator may release a submitted NMI renewal on an attested empty order.
		operator := parsed.OperatorResolution
		attested := in.Rail == "nmi" && parsed.NotExecutedCode == "not_executed" && operator.NotExecuted && operator.Actor != "" && operator.Reason != ""
		if (!parsed.HasNonexecution && !attested) || (parsed.HasNonexecution && code != parsed.NotExecutedCode) {
			return errors.New("fenced engine operation cannot be released without positive nonexecution")
		}
	}
	return nil
}
