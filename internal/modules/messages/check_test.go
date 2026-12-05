package messages

import (
	"strings"
	"testing"

	"github.com/open-rails/openrails/billing"
)

func TestCheck(t *testing.T) {
	on := true
	if err := Check(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_renewed": {Enabled: &on}}}); err != nil {
		t.Fatal(err)
	}
	err := Check(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"invoice.paid": {Enabled: &on}}})
	if err == nil || !strings.Contains(err.Error(), "events.invoice.paid: not an event type") {
		t.Fatalf("got %v", err)
	}
}

func TestEnabled(t *testing.T) {
	off, on := false, true
	s := billing.MessageSettings{Events: map[string]billing.MessageEventSettings{
		"one_off_purchase_completed": {Enabled: &off}, "subscription_renewed": {Enabled: &on}, "refund_completed": {},
	}}
	for kind, want := range map[string]bool{
		"one_off_purchase_completed": false, "subscription_renewed": true, "refund_completed": true,
		"subscription_canceled": true, "usage_charged": false, "not_a_type": false,
	} {
		if got := Enabled(s, kind, billing.NotificationData{}); got != want {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

func TestAnEndingConfirmsTheCancellationsItWasCausedBy(t *testing.T) {
	for reason, want := range map[string]bool{
		"user_cancel": true, "admin": true, "expired": true, "non_recoverable": true,
		"refund": false, "chargeback": false, "rail_cancel": false, "access_ended": false, "unknown": false, "": false,
	} {
		if got := Enabled(billing.MessageSettings{}, "subscription_ended", billing.NotificationData{Reason: reason}); got != want {
			t.Errorf("subscription_ended %q: %v", reason, got)
		}
	}
	off, on := false, true
	refund := billing.NotificationData{Reason: "refund"}
	if !Enabled(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_ended": {Enabled: &on}}}, "subscription_ended", refund) {
		t.Error("the merchant's enabled overrides the default")
	}
	if Enabled(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_ended": {Enabled: &off}}}, "subscription_ended", billing.NotificationData{Reason: "admin"}) {
		t.Error("the merchant's enabled overrides the default")
	}
	ended := billing.NotificationData{RetryStatus: billing.NotificationRetryStopped, RecoveryAction: billing.NotificationRecoveryResubscribe}
	if Enabled(billing.MessageSettings{}, "payment_method_failed", ended) {
		t.Error("the failure that ended a subscription is confirmed by the ending")
	}
	if !Enabled(billing.MessageSettings{}, "payment_method_failed", billing.NotificationData{RecoveryAction: billing.NotificationRecoveryUpdatePaymentMethod}) {
		t.Error("a failure the customer can fix is sent")
	}
}

func TestACheckoutDeclineSendsNoneByDefault(t *testing.T) {
	on := true
	for _, source := range []string{"customer_checkout", "customer_subscription_change"} {
		decline := billing.NotificationData{Source: source, RecoveryAction: billing.NotificationRecoveryUpdatePaymentMethod}
		for _, kind := range []string{"payment_method_failed", "payment_method_update_required", "payment_authentication_required", "invoice_collection_stopped"} {
			if Enabled(billing.MessageSettings{}, kind, decline) {
				t.Errorf("%s from %s: the checkout page told the customer", kind, source)
			}
		}
		if !Enabled(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"payment_method_failed": {Enabled: &on}}}, "payment_method_failed", decline) {
			t.Errorf("%s: the merchant's enabled overrides the default", source)
		}
	}
}
