package notice

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

// Each fact maps to its notice's exact key; an update and a resolution name
// the notice their case's fact published.
func TestFactsMapToTheirNotices(t *testing.T) {
	sub, invoice, prod, fact, fact2 := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	onSub := models.NotificationData{SubscriptionID: billing.SubscriptionID(sub)}
	onInvoice := models.NotificationData{InvoiceID: billing.InvoiceID(invoice)}
	ends := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	onProduct := models.NotificationData{ProductID: billing.ProductID(prod), EndedAt: &ends, NoticeID: fact.String()}
	onProduct2 := models.NotificationData{ProductID: billing.ProductID(prod), EndedAt: &ends, NoticeID: fact2.String()}
	onProductNoID := models.NotificationData{ProductID: billing.ProductID(prod), EndedAt: &ends}
	subKey := "subscription:" + sub.String() + ":"
	renewalKey := "product:" + prod.String() + ":access_renewal_required:" + fact.String()
	reminderKey := "product:" + prod.String() + ":access_renewal_reminder:" + fact.String()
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
		{"access renewal resolution", Resolved, AccessRenewal(prod, AccessRenewalRequired, ends, fact.String()).Data(), Change{Key: renewalKey, Kind: AccessRenewalRequired, Withdrawn: true}, true},
		{"access renewal without notice id", AccessRenewalRequired, onProductNoID, Change{}, false},
		{"access renewal resolution without notice id", Resolved, models.NotificationData{NoticeKind: AccessRenewalRequired, ProductID: billing.ProductID(prod), EndedAt: &ends}, Change{Key: "", Kind: AccessRenewalRequired, Withdrawn: true}, false},
		{"access renewal without product", AccessRenewalRequired, models.NotificationData{NoticeID: fact.String(), EndedAt: &ends}, Change{}, false},
		{"access renewal without deadline", AccessRenewalRequired, models.NotificationData{ProductID: billing.ProductID(prod), NoticeID: fact.String()}, Change{}, false},
		{"access renewal reminder", AccessRenewalReminder, onProduct, Change{Key: reminderKey, Kind: AccessRenewalReminder}, true},
		{"access renewal reminder resolution", Resolved, AccessRenewal(prod, AccessRenewalReminder, ends, fact.String()).Data(), Change{Key: reminderKey, Kind: AccessRenewalReminder, Withdrawn: true}, true},
		{"access renewal reminder without notice id", AccessRenewalReminder, onProductNoID, Change{}, false},
		{"access renewal reminder without product", AccessRenewalReminder, models.NotificationData{NoticeID: fact.String(), EndedAt: &ends}, Change{}, false},
		{"downgrade", "subscription_renewed", models.NotificationData{SubscriptionID: onSub.SubscriptionID, DowngradeApplied: true}, Change{Key: "event:" + fact.String(), Kind: "subscription_renewed"}, true},
		{"renewal", "subscription_renewed", onSub, Change{}, false},
		{"receipt", "subscription_started", onSub, Change{}, false},
	} {
		got, ok := Of(c.eventType, c.data, "ntf_"+fact.String())
		if ok != c.ok || ok && got != c.want {
			t.Errorf("%s: %+v %v, want %+v %v", c.name, got, ok, c.want, c.ok)
		}
	}
	// A second offer at the same deadline gets a distinct notice key so
	// destinations email it, and resolving the first targets only the first.
	first, ok1 := Of(AccessRenewalRequired, onProduct, "ntf_"+fact.String())
	second, ok2 := Of(AccessRenewalRequired, onProduct2, "ntf_"+fact2.String())
	if !ok1 || !ok2 || first.Key == second.Key {
		t.Fatalf("expected distinct keys for distinct offers at same deadline: %+v vs %+v", first, second)
	}
	ref := AccessRenewal(prod, AccessRenewalRequired, ends, fact.String())
	res, okRes := Of(Resolved, ref.Data(), "ntf_"+uuid.NewString())
	if !okRes || !res.Withdrawn || res.Key != first.Key || res.Key != ref.Key() {
		t.Fatalf("resolution key must match original fact key: res=%+v first=%+v ref=%s", res, first, ref.Key())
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
