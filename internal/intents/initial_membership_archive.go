package intents

import (
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// ValidateInitialMembershipTerminal revalidates retained immutable custody. A
// future schedule and a free initial phase never stand in for collected money.
func ValidateInitialMembershipTerminal(in gen.BillingAction) error {
	p, err := subscriptions.DecodeInitialMembershipPayload(in)
	if err != nil {
		return err
	}
	if len(in.ResultEvidence) == 0 {
		return errors.New("initial terminal evidence is required")
	}
	evidence, err := ParseActionOutcome(in)
	if err != nil {
		return err
	}
	refusal, refused, err := LoadInitialMembershipRefusal(in)
	if err != nil {
		return err
	}
	// A Successor upgrade completed before upgrades kept their membership
	// landed on its successor; one completed since, on its membership.
	landed := evidence.SubscriptionID == p.Terms.SubscriptionID || evidence.SubscriptionID == p.Terms.Membership()
	switch in.Status {
	case StatusSucceeded:
		if refused || !evidence.InitialSubmitted || !landed || evidence.ProviderSubscriptionID != "" || evidence.Declined || evidence.NotExecuted || evidence.RequestRefused || (p.Terms.Amount > 0) != evidence.HasReceipt {
			return errors.New("initial terminal result contradicts accepted payment custody")
		}
		if evidence.HasReceipt && evidence.TransactionID != evidence.Receipt.TransactionID() || !evidence.HasReceipt && evidence.TransactionID != "" {
			return errors.New("initial terminal result has another payment")
		}
		if evidence.Status != "success" || evidence.DelayedStart != "" {
			return errors.New("initial immediate result has another phase")
		}
	case StatusFailedTerminal:
		if !refused {
			return errors.New("initial terminal refusal has no bound custody")
		}
		expectedStripeFailure, _ := refusal.Outcome().Evidence["failure_code"].(string)
		declined := refusal.data.Kind == "provider_declined" || refusal.data.Kind == "stripe_canceled"
		submittedExpected := declined || refusal.data.Kind == "not_dispatched" || refusal.data.Kind == "stripe_unconfirmed"
		if evidence.StripePaymentIntentID != refusal.data.StripePaymentIntentID || evidence.FailureCode != expectedStripeFailure || evidence.HasReceipt || evidence.RequestRefused || evidence.Declined != declined || evidence.NotExecuted == declined || evidence.InitialSubmitted != submittedExpected || evidence.ResponseCode != refusal.data.ResponseCode || evidence.LocalizationID != refusal.data.LocalizationID || evidence.SubscriptionID != uuid.Nil || evidence.ProviderSubscriptionID != "" || evidence.TransactionID != "" {
			return errors.New("initial refusal contradicts provider custody or its submission fence")
		}
	default:
		return errors.New("initial archive requires a terminal enrollment decision")
	}
	return nil
}
