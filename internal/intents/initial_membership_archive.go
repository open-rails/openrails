package intents

import (
	"encoding/json"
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
	schedule, scheduled, err := LoadNMIEnrollmentReceipt(in)
	if err != nil {
		return err
	}
	receipt, paid, err := LoadCollectedReceipt(in)
	if err != nil {
		return err
	}
	refusal, refused, err := LoadInitialMembershipRefusal(in)
	if err != nil {
		return err
	}
	var evidence struct {
		SubscriptionID         uuid.UUID `json:"subscription_id"`
		ProviderSubscriptionID string    `json:"provider_subscription_id"`
		TransactionID          string    `json:"transaction_id"`
		Status                 string    `json:"status"`
		DelayedStart           string    `json:"delayed_start"`
		Submitted              bool      `json:"initial_submitted"`
		Declined               bool      `json:"declined"`
		NotExecuted            bool      `json:"not_executed"`
		RequestRefused         bool      `json:"request_refused"`
		ResponseCode           int       `json:"response_code"`
		LocalizationID         string    `json:"localization_id"`
		StripePaymentIntentID  string    `json:"stripe_payment_intent_id"`
		StripeFailureCode      string    `json:"failure_code"`
	}
	if err := json.Unmarshal(in.ResultEvidence, &evidence); err != nil {
		return err
	}
	// A Successor upgrade completed before upgrades kept their membership
	// landed on its successor; one completed since, on its membership.
	landed := evidence.SubscriptionID == p.Terms.SubscriptionID || evidence.SubscriptionID == p.Terms.Membership()
	switch in.Status {
	case StatusSucceeded:
		if refused || (p.NativeSchedule != nil) != scheduled || !evidence.Submitted || !landed || evidence.ProviderSubscriptionID != schedule.SubscriptionID() || evidence.Declined || evidence.NotExecuted || evidence.RequestRefused || (p.Terms.Amount > 0) != paid {
			return errors.New("initial terminal result contradicts accepted schedule and payment custody")
		}
		if paid && evidence.TransactionID != receipt.TransactionID() || !paid && evidence.TransactionID != "" {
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
		if evidence.StripePaymentIntentID != refusal.data.StripePaymentIntentID || evidence.StripeFailureCode != expectedStripeFailure || scheduled || paid || evidence.RequestRefused || evidence.Declined != declined || evidence.NotExecuted == declined || evidence.Submitted != submittedExpected || evidence.ResponseCode != refusal.data.ResponseCode || evidence.LocalizationID != refusal.data.LocalizationID || evidence.SubscriptionID != uuid.Nil || evidence.ProviderSubscriptionID != "" || evidence.TransactionID != "" {
			return errors.New("initial refusal contradicts provider custody or its submission fence")
		}
	default:
		return errors.New("initial archive requires a terminal enrollment decision")
	}
	return nil
}
