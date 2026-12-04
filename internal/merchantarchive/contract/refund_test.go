package contract

import (
	"testing"

	"github.com/open-rails/openrails/internal/intents"
)

// A refund OpenRails queued names why, and moves whether its evidence was
// slimmed or a failed prune kept all of it.
func TestRetainedRefund(t *testing.T) {
	const payload = `{"original_payment_id":"01a236c1-2125-7548-9365-6da16ba0a9b9","reservation_id":"01a236c1-21f5-7541-9439-890d8a941964","amount_cents":500,"currency":"USD","reason":"paid after the checkout closed","refund_reason":"duplicate","revoke_access":false,"provider_target":"pi_1"}`
	for _, rail := range []string{"nmi", "stripe"} {
		for field, raw := range map[string]string{
			"payload":         payload,
			"result_evidence": `{"provider_refund_id":"re_1","refund_status":"succeeded"}`,
		} {
			if err := validateJSON(intentJSONField(intents.TypeRefund, rail, field), raw); err != nil {
				t.Errorf("%s %s: %v", rail, field, err)
			}
		}
		if err := validateJSON(intentJSONField(intents.TypeRefund, rail, "result_evidence"), `{"destructive_no_effect":true,"status_code":400}`); err != nil {
			t.Errorf("%s released: %v", rail, err)
		}
		if err := validateJSON(intentJSONField(intents.TypeRefund, rail, "payload"), `{"original_payment_id":"01a236c1-2125-7548-9365-6da16ba0a9b9","refund_reason":"because"}`); err == nil {
			t.Errorf("%s accepted an unknown refund reason", rail)
		}
	}
	for _, raw := range []string{
		`{"rail_subscription_id":"0778899001122334455","amount":"10.00","results":"1","raw_status":"0","timesRebilled":0,"refundsIssued":1,"voidsIssued":0,"chargebacksIssued":0}`,
		`{"rail_subscription_id":"0778899001122334455","raw_status":"2","timesRebilled":1,"destructive_no_effect":true}`,
		`{"rail_subscription_id":"0778899001122334455","refund_sent_at":"2026-12-03T10:00:00Z","refund_confirmed_at":"2026-12-03T10:00:01Z","provider_reference":"refunded-in-admin"}`,
	} {
		if err := validateJSON(intentJSONField(intents.TypeRefund, "ccbill", "result_evidence"), raw); err != nil {
			t.Errorf("ccbill refund evidence %s: %v", raw, err)
		}
	}
	if err := validateJSON(intentJSONField(intents.TypeRefund, "ccbill", "payload"), payload); err != nil {
		t.Errorf("ccbill refund payload: %v", err)
	}
	if err := validateJSON("provider_intents.payload", payload); err == nil {
		t.Error("an untyped operation retained a refund's payload")
	}
}
