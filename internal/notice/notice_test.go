package notice

import (
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

// Each fact maps to its notice's exact key; an update and a resolution name
// the notice their case's fact published.
func TestFactsMapToTheirNotices(t *testing.T) {
	sub, invoice, prod, fact := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	onSub := models.NotificationData{SubscriptionID: billing.SubscriptionID(sub)}
	onInvoice := models.NotificationData{InvoiceID: billing.InvoiceID(invoice)}
	onProduct := models.NotificationData{ProductID: billing.ProductID(prod)}
	subKey := "subscription:" + sub.String() + ":"
	renewalKey := AccessRenewalKey(prod)
	reminderKey := AccessRenewalReminderKey(prod)
	for _, c := range []struct {
		name, eventType string
		data            models.NotificationData
		want            Change
		ok              bool
	}{
		{"failure", PaymentFailed, onSub, Change{Key: subKey + PaymentFailed, Kind: PaymentFailed}, true},
		{"invoice failure", PaymentFailed, onInvoice, Change{Key: "invoice:" + invoice.String() + ":" + PaymentFailed, Kind: PaymentFailed}, true},
		{"checkout failure", PaymentFailed, models.NotificationData{SubscriptionID: onSub.SubscriptionID, Source: "customer_checkout"}, Change{}, false},
		{"update", Updated, models.NotificationData{SubscriptionID: onSub.SubscriptionID, NoticeKind: UpdateMethod}, Change{Key: subKey + UpdateMethod, Kind: UpdateMethod}, true},
		{"update of no notice", Updated, models.NotificationData{SubscriptionID: onSub.SubscriptionID, NoticeKind: "subscription_started"}, Change{}, false},
		{"resolution", Resolved, Subscription(sub, AccessEnded).Data(), Change{Key: subKey + AccessEnded, Kind: AccessEnded, Withdrawn: true}, true},
		{"resolution of nothing", Resolved, models.NotificationData{NoticeKind: PaymentFailed}, Change{Key: "", Kind: PaymentFailed, Withdrawn: true}, false},
		{"access kept", AccessEnded, onSub, Change{}, false},
		{"access ended", AccessEnded, models.NotificationData{SubscriptionID: onSub.SubscriptionID, AccessEnded: true}, Change{Key: subKey + AccessEnded, Kind: AccessEnded}, true},
		{"access renewal", AccessRenewalRequired, onProduct, Change{Key: renewalKey, Kind: AccessRenewalRequired}, true},
		{"access renewal update", Updated, models.NotificationData{ProductID: billing.ProductID(prod), NoticeKind: AccessRenewalRequired}, Change{Key: renewalKey, Kind: AccessRenewalRequired}, true},
		{"access renewal resolution", Resolved, Product(prod, AccessRenewalRequired).Data(), Change{Key: renewalKey, Kind: AccessRenewalRequired, Withdrawn: true}, true},
		{"access renewal without product", AccessRenewalRequired, models.NotificationData{}, Change{Key: "event:" + fact.String(), Kind: AccessRenewalRequired}, true},
		{"access renewal reminder", AccessRenewalReminder, onProduct, Change{Key: reminderKey, Kind: AccessRenewalReminder}, true},
		{"access renewal reminder update", Updated, models.NotificationData{ProductID: billing.ProductID(prod), NoticeKind: AccessRenewalReminder}, Change{Key: reminderKey, Kind: AccessRenewalReminder}, true},
		{"access renewal reminder resolution", Resolved, Product(prod, AccessRenewalReminder).Data(), Change{Key: reminderKey, Kind: AccessRenewalReminder, Withdrawn: true}, true},
		{"access renewal reminder without product", AccessRenewalReminder, models.NotificationData{}, Change{Key: "event:" + fact.String(), Kind: AccessRenewalReminder}, true},
		{"downgrade", "subscription_renewed", models.NotificationData{SubscriptionID: onSub.SubscriptionID, DowngradeApplied: true}, Change{Key: "event:" + fact.String(), Kind: "subscription_renewed"}, true},
		{"renewal", "subscription_renewed", onSub, Change{}, false},
		{"receipt", "subscription_started", onSub, Change{}, false},
	} {
		got, ok := Of(c.eventType, c.data, "ntf_"+fact.String())
		if ok != c.ok || ok && got != c.want {
			t.Errorf("%s: %+v %v, want %+v %v", c.name, got, ok, c.want, c.ok)
		}
	}
	if !IsNoticeFact(Updated) || !IsNoticeFact(Resolved) || IsNoticeFact(PaymentFailed) {
		t.Error("only updates and resolutions are notice facts")
	}
	receipt := OneTime("one_off_purchase_completed", "ntf_"+fact.String())
	if receipt != (Change{Key: "event:" + fact.String(), Kind: "one_off_purchase_completed"}) || receipt.Ongoing() {
		t.Errorf("a receipt is told once under its fact's key: %+v", receipt)
	}
	if c, _ := Of(PaymentFailed, onSub, "ntf_"+fact.String()); !c.Ongoing() {
		t.Errorf("a payment issue is ongoing: %+v", c)
	}
	if c, _ := Of(AccessRenewalRequired, onProduct, "ntf_"+fact.String()); !c.Ongoing() {
		t.Errorf("access renewal required is ongoing: %+v", c)
	}
	if c, _ := Of(AccessRenewalReminder, onProduct, "ntf_"+fact.String()); !c.Ongoing() {
		t.Errorf("access renewal reminder is ongoing: %+v", c)
	}
}
