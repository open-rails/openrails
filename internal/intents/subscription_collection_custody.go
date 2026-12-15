package intents

import (
	"encoding/json"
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
	_, paid, err := LoadCollectedReceipt(in)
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
	proof, notExecuted, err := LoadCollectionNonexecution(in)
	if err != nil {
		return err
	}
	if paid && (declined || stripeDeclined || notExecuted) {
		return errors.New("engine receipt contradicts retained refusal")
	}
	if in.Status == StatusSucceeded {
		if !paid {
			return errors.New("engine success has no qualified receipt")
		}
		return nil
	}
	if in.Status == StatusDiscarded || in.Status == StatusSuperseded {
		if paid || declined || stripeDeclined || in.SentAttempt != nil || EvidenceString(in, "submitted_at") != "" {
			return errors.New("submitted or settled engine operation cannot be discarded or superseded")
		}
		return nil
	}
	if in.Status != StatusFailedTerminal || paid {
		return errors.New("engine operation has no qualified terminal outcome")
	}
	var result struct {
		Declined           bool   `json:"declined"`
		ResponseCode       int    `json:"response_code"`
		NotExecuted        bool   `json:"not_executed"`
		NotExecutedCode    string `json:"not_executed_code"`
		OperatorResolution struct {
			Actor       string `json:"actor"`
			Reason      string `json:"reason"`
			NotExecuted bool   `json:"not_executed"`
		} `json:"operator_resolution"`
	}
	if err := json.Unmarshal(in.ResultEvidence, &result); err != nil {
		return err
	}
	if stripeDeclined {
		if !result.Declined || result.NotExecuted || result.ResponseCode != 0 || EvidenceString(in, "failure_code") != stripeRefusal.Code || EvidenceString(in, "stripe_payment_intent_id") != stripeRefusal.PaymentIntentID {
			return errors.New("Stripe decline projection contradicts custody")
		}
		return nil
	}
	if declined {
		if !result.Declined || result.NotExecuted || result.ResponseCode != refusal.ResponseCode {
			return errors.New("engine decline projection contradicts custody")
		}
		return nil
	}
	submitted := EvidenceString(in, "submitted_at") != ""
	unsentExpiry := result.NotExecutedCode == NonexecutionRenewalExpired && !submitted && in.SentAttempt == nil
	if !result.NotExecuted || result.Declined || (!validCollectionNonexecutionCode(result.NotExecutedCode) && !unsentExpiry) {
		return errors.New("engine nonexecution is unproven")
	}
	if submitted {
		code, _ := proof.Refusal()
		// An operator may release a submitted NMI renewal on an attested empty order.
		operator := result.OperatorResolution
		attested := in.Rail == "nmi" && result.NotExecutedCode == "not_executed" && operator.NotExecuted && operator.Actor != "" && operator.Reason != ""
		if (!notExecuted && !attested) || (notExecuted && code != result.NotExecutedCode) {
			return errors.New("fenced engine operation cannot be released without positive nonexecution")
		}
	}
	return nil
}
