package contract

import (
	"encoding/json"
	"maps"
	"testing"
)

// A CCBill FlexForm collection keeps the page it opened, the FlexForm and
// customer it named, its billing interval and the provider price it sold.
func TestCCBillCollectionState(t *testing.T) {
	page := map[string]any{"return_url": "https://alpha.example/paid",
		"checkout_url":                "https://sandbox-api.ccbill.com/wap-frontflex/flexforms/critical-flex?clientAccnum=999999&reservationId=pin_01a211d7-a76c-7291-9740-dfd33f683597",
		"flex_id":                     "critical-flex",
		"recurring_billing_option_id": "",
		"username":                    "alice",
		"interval_hours":              "720",
		"price_id":                    "01a211d7-a76c-7291-9740-dfd33f683595",
	}
	state := func(set map[string]any) string {
		t.Helper()
		s := maps.Clone(page)
		maps.Copy(s, set)
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	attempt := func(raw string) []*string {
		return row(t, "provider_intents", map[string]string{"checkout_session_id": "01a211d7-a76c-7291-9740-dfd33f683596", "amount": "10000000", "currency": "USD",
			"customer_id": "01a211d7-a76c-7291-9740-dfd33f683598", "psp_id": "01a211d7-a76c-7291-9740-dfd33f683599",
			"rail": "ccbill", "intent_type": "ccbill_flexform", "status": "succeeded", "rail_state": raw})
	}
	for _, set := range []map[string]any{nil, {"recurring_billing_option_id": "8765"}, {"interval_hours": "1"}} {
		if err := ValidateValues(profile(t, "provider_intents"), attempt(state(set))); err != nil {
			t.Errorf("%v: %v", set, err)
		}
	}
	for _, set := range []map[string]any{
		{"interval_hours": 720},
		{"interval_hours": "0720"},
		{"interval_hours": "0"},
		{"interval_hours": "-720"},
		{"interval_hours": "720.5"},
		{"interval_hours": ""},
		{"interval_hours": "99999999999"},
		// The collection names the price row it sold, not its catalog spelling.
		{"price_id": "ccbill-member:ccbill-monthly:v1"},
		{"price_id": "critical-flex"},
		{"flex_id": 42},
		{"username": "4111111111111111"},
		{"recurring_billing_option_id": "sk_live_example"},
		{"email": "alice@example.com"},
	} {
		if ValidateValues(profile(t, "provider_intents"), attempt(state(set))) == nil {
			t.Errorf("accepted %v", set)
		}
	}
}
