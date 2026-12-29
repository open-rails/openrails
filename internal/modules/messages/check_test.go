package messages

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestCheck(t *testing.T) {
	on := true
	days14, days0, days61 := 14, 0, 61
	if err := Check(billing.MessageSettings{
		DefaultLocale: "pt-BR",
		Events: map[string]billing.MessageEventSettings{
			"subscription_renewed":          {Enabled: &on},
			"subscription_renewal_upcoming": {Enabled: &on, LeadDays: &days14},
		},
	}); err != nil {
		t.Fatal(err)
	}
	err := Check(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"invoice.paid": {Enabled: &on}}})
	if err == nil || !strings.Contains(err.Error(), "events.invoice.paid: not an event type") {
		t.Fatalf("got %v", err)
	}
	if err := Check(billing.MessageSettings{DefaultLocale: "not a locale!"}); err == nil || !strings.Contains(err.Error(), "default_locale:") {
		t.Fatalf("expected invalid default_locale error, got %v", err)
	}
	if err := Check(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_renewed": {LeadDays: &days14}}}); err == nil || !strings.Contains(err.Error(), "lead_days: only supported") {
		t.Fatalf("expected unsupported lead_days error, got %v", err)
	}
	for _, bad := range []*int{&days0, &days61} {
		if err := Check(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_renewal_upcoming": {LeadDays: bad}}}); err == nil || !strings.Contains(err.Error(), "lead_days: must be between") {
			t.Fatalf("lead_days=%d: expected range error, got %v", *bad, err)
		}
	}
}

func TestEnabled(t *testing.T) {
	off, on := false, true
	s := billing.MessageSettings{Events: map[string]billing.MessageEventSettings{
		"one_off_purchase_completed": {Enabled: &off}, "subscription_renewed": {Enabled: &on}, "refund_completed": {},
	}}
	for kind, want := range map[string]bool{
		"one_off_purchase_completed": false, "subscription_renewed": true, "refund_completed": true,
		"subscription_canceled": true, "access_renewal_required": true, "access_renewal_reminder": true, "usage_charged": false, "not_a_type": false,
	} {
		if got := Enabled(s, kind, models.NotificationData{}); got != want {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

func TestAnEndingConfirmsTheCancellationsItWasCausedBy(t *testing.T) {
	for reason, want := range map[string]bool{
		"user_cancel": true, "admin": true, "expired": true, "non_recoverable": true, "access_ended": true,
		"refund": false, "chargeback": false, "rail_cancel": false, "unknown": false, "": false,
	} {
		if got := Enabled(billing.MessageSettings{}, "subscription_ended", models.NotificationData{Reason: reason}); got != want {
			t.Errorf("subscription_ended %q: %v", reason, got)
		}
	}
	off, on := false, true
	refund := models.NotificationData{Reason: "refund"}
	if !Enabled(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_ended": {Enabled: &on}}}, "subscription_ended", refund) {
		t.Error("the merchant's enabled overrides the default")
	}
	if Enabled(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_ended": {Enabled: &off}}}, "subscription_ended", models.NotificationData{Reason: "admin"}) {
		t.Error("the merchant's enabled overrides the default")
	}
	if Enabled(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_ended": {Enabled: &off}}}, "subscription_ended", models.NotificationData{Reason: "access_ended"}) {
		t.Error("the merchant's enabled overrides the access_ended default")
	}
	ended := models.NotificationData{RetryStatus: billing.NotificationRetryStopped, RecoveryAction: billing.NotificationRecoveryResubscribe}
	if Enabled(billing.MessageSettings{}, "payment_method_failed", ended) {
		t.Error("the failure that ended a subscription is confirmed by the ending")
	}
	if !Enabled(billing.MessageSettings{}, "payment_method_failed", models.NotificationData{RecoveryAction: billing.NotificationRecoveryUpdatePaymentMethod}) {
		t.Error("a failure the customer can fix is sent")
	}
	if !Enabled(billing.MessageSettings{}, "subscription_renewal_upcoming", models.NotificationData{Reason: "annual"}) {
		t.Error("annual renewal reminder is on by default")
	}
	if Enabled(billing.MessageSettings{}, "subscription_renewal_upcoming", models.NotificationData{Reason: "upcoming"}) {
		t.Error("non-annual upcoming renewal reminder is off by default")
	}
	if Enabled(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_renewal_upcoming": {Enabled: &off}}}, "subscription_renewal_upcoming", models.NotificationData{Reason: "annual"}) {
		t.Error("merchant disabled overrides annual default")
	}
	if !Enabled(billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_renewal_upcoming": {Enabled: &on}}}, "subscription_renewal_upcoming", models.NotificationData{Reason: "upcoming"}) {
		t.Error("merchant enabled turns on non-annual reminders")
	}
}

func TestACheckoutDeclineSendsNoneByDefault(t *testing.T) {
	on := true
	for _, source := range []string{"customer_checkout", "customer_subscription_change"} {
		decline := models.NotificationData{Source: source, RecoveryAction: billing.NotificationRecoveryUpdatePaymentMethod}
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

func TestBillingUICustomerEventTypesMatchEventTypes(t *testing.T) {
	path := filepath.Join("..", "..", "..", "web", "billing-ui", "src", "lib", "billing-notification.ts")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	block := regexp.MustCompile(`(?s)const customerEventTypes = new Set\(\[(.*?)\]\)`).FindSubmatch(raw)
	if len(block) != 2 {
		t.Fatalf("customerEventTypes set not found in %s", path)
	}
	matches := regexp.MustCompile(`"([a-z0-9_]+)"`).FindAllSubmatch(block[1], -1)
	got := make([]string, 0, len(matches))
	for _, m := range matches {
		got = append(got, string(m[1]))
	}
	slices.Sort(got)
	want := EventTypes()
	if !slices.Equal(got, want) {
		t.Fatalf("billing-ui customerEventTypes mismatch:\ngot:  %v\nwant: %v", got, want)
	}
}
