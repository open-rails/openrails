package contract

import "testing"

// A refund OpenRails queued names why, and moves whether its evidence was
// slimmed or a failed prune kept all of it.
func TestRetainedRefund(t *testing.T) {
	const payload = `{"original_payment_id":"01a236c1-2125-7548-9365-6da16ba0a9b9","reservation_id":"01a236c1-21f5-7541-9439-890d8a941964","amount_cents":500,"currency":"USD","reason":"paid after the checkout closed","refund_reason":"duplicate","revoke_access":false,"provider_target":"pi_1"}`
	for _, typ := range []string{"nmi_refund", "stripe_refund"} {
		for field, raw := range map[string]string{
			"payload":         payload,
			"result_evidence": `{"provider_refund_id":"re_1","refund_status":"succeeded"}`,
		} {
			if err := validateJSON("provider_intents."+typ+"."+field, raw); err != nil {
				t.Errorf("%s %s: %v", typ, field, err)
			}
		}
		if err := validateJSON("provider_intents."+typ+".result_evidence", `{"destructive_no_effect":true,"status_code":400}`); err != nil {
			t.Errorf("%s released: %v", typ, err)
		}
		if err := validateJSON("provider_intents."+typ+".payload", `{"original_payment_id":"01a236c1-2125-7548-9365-6da16ba0a9b9","refund_reason":"because"}`); err == nil {
			t.Errorf("%s accepted an unknown refund reason", typ)
		}
	}
	if err := validateJSON("provider_intents.payload", payload); err == nil {
		t.Error("an untyped operation retained a refund's payload")
	}
}
