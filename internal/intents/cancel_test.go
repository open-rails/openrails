package intents

import (
	"encoding/json"
	"testing"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestCancelableExcludesTypesWithLocalState(t *testing.T) {
	excluded := []string{
		subscriptions.TypeSubscriptionCollection,
		TypeInvoiceCollection,
		payments.TypeNMISale,
		TypeNMIRefund,
		TypeStripeRefund,
		subscriptions.TypeNMIUpgrade,
		"stripe_tier_change",
	}
	for _, typ := range excluded {
		for _, status := range []string{StatusPending, StatusFailedRetryable} {
			in := gen.BillingProviderIntent{Status: status, IntentType: typ}
			if Cancelable(in) {
				t.Errorf("Cancelable(%s, %s) = true, want false", typ, status)
			}
		}
	}
}

func TestCancelableExcludesEverySubmissionFence(t *testing.T) {
	fences := []string{
		"initial_submitted",
		"sale_submitted",
		"submitted_at",
		"refund_sent_at",
		"proration",
		"schedule_update",
		"qualified_receipt",
		"update",
		"schedule",
		"phases",
		"confirmation_submitted_at",
		"transaction_id",
		"stripe_payment_intent_id",
	}
	for _, fence := range fences {
		raw, err := json.Marshal(map[string]any{fence: "set"})
		if err != nil {
			t.Fatal(err)
		}
		in := gen.BillingProviderIntent{
			Status:         StatusPending,
			IntentType:     TypeNMIDeleteSubscription,
			ResultEvidence: raw,
		}
		if Cancelable(in) {
			t.Errorf("Cancelable with fence %q = true, want false", fence)
		}
	}
}

func TestCancelableAllowsUnfencedWaitingOperations(t *testing.T) {
	allowed := []string{
		TypeNMIDeleteSubscription,
		TypePlatformMethodDelete,
		subscriptions.TypeManualRebill,
	}
	for _, typ := range allowed {
		for _, status := range []string{StatusPending, StatusFailedRetryable} {
			in := gen.BillingProviderIntent{Status: status, IntentType: typ}
			if !Cancelable(in) {
				t.Errorf("Cancelable(%s, %s) = false, want true", typ, status)
			}
		}
	}
}
