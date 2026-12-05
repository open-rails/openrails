package messages

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/open-rails/helpers/notify"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

// A published notice's data is its message without the recipient, in the
// shape a receiving inbox decodes: the words, the keyed fields with their
// types, the action and the merchant's brand. It names no contact and
// greets no one: the receiver holds the customer's.
func TestAPublishedNoticeCarriesItsMessageWithoutTheRecipient(t *testing.T) {
	m := alpha(models.NotificationPaymentMethodFailed, billing.NotificationData{Currency: "USD", Amount: amount(9_990_000), ProductName: "Pro"})
	raw, err := json.Marshal(contentOf(m, "alpha", false))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["title"] != m.Title || got["body"] != m.Body || got["locale"] != "en" || got["brand"] != "alpha" || got["livemode"] != false {
		t.Errorf("words: %s", raw)
	}
	if link, _ := got["link"].(map[string]any); link["label"] != "Update your payment method" || link["url"] != "https://alpha.example/billing" {
		t.Errorf("link: %s", raw)
	}
	fields, _ := got["fields"].([]any)
	want := map[string]map[string]any{
		"amount":       {"key": "amount", "value": "9.99 USD", "type": "data"},
		"product_name": {"key": "product_name", "value": "Pro", "type": "data"},
	}
	for _, f := range fields {
		field := f.(map[string]any)
		if w, ok := want[field["key"].(string)]; ok {
			for k, v := range w {
				if field[k] != v {
					t.Errorf("field %v: %s = %v, want %v", field["key"], k, field[k], v)
				}
			}
			delete(want, field["key"].(string))
		}
	}
	if len(want) > 0 {
		t.Errorf("fields lack %v: %s", want, raw)
	}
	if strings.Contains(string(raw), "customer_name") || strings.HasPrefix(m.Body, "Hi ") || got["to"] != nil {
		t.Errorf("the recipient's contact is published: %s", raw)
	}
}

// A fact that changes an ongoing notice is published by default even where
// no message is sent; the merchant's setting decides either way.
func TestAPublishingDestinationTellsOngoingNoticesTheMessagesLeaveOut(t *testing.T) {
	chargeback := billing.NotificationData{Reason: "chargeback", AccessEnded: true}
	if Enabled(billing.MessageSettings{}, "subscription_ended", chargeback) {
		t.Error("a chargeback's ending sends no message by default")
	}
	if !Published(billing.MessageSettings{}, "subscription_ended", chargeback, true) {
		t.Error("an access-ended notice is published by default")
	}
	if !Published(billing.MessageSettings{}, "one_off_purchase_completed", billing.NotificationData{}, false) {
		t.Error("a receipt is published by default, as it is sent")
	}
	off := false
	settings := billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_ended": {Enabled: &off}}}
	if Published(settings, "subscription_ended", chargeback, true) {
		t.Error("a type the merchant turned off is not published")
	}
}

// The direct destination sends a published notice's message as composed:
// its words, fields and link survive the data.
func TestADirectSendIsTheComposedMessage(t *testing.T) {
	m := alpha(models.NotificationOneOffPurchaseCompleted, billing.NotificationData{Currency: "USD", Amount: amount(10_000_000), ProductName: "Pass", InvoiceNumber: 7})
	raw, err := json.Marshal(contentOf(m, "alpha", true))
	if err != nil {
		t.Fatal(err)
	}
	c, err := contentFromData(notify.Publication{Kind: m.Category, Data: raw})
	if err != nil || !c.Livemode {
		t.Fatal(c.Livemode, err)
	}
	got := c.message(m.Category)
	got.To, got.From, got.ID = m.To, m.From, m.ID
	if !reflect.DeepEqual(got, m) {
		t.Errorf("sent\n%+v\nwant\n%+v", got, m)
	}
}
