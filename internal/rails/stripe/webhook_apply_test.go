package stripe

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestStripeOperationID(t *testing.T) {
	id := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b")
	for _, raw := range []string{"pin_" + id.String(), " pin_" + id.String() + " "} {
		if got := parseOperationID(map[string]string{"order_attempt_id": raw}); got != id {
			t.Errorf("parseOperationID(%q) = %v; want %v", raw, got, id)
		}
	}
	for _, raw := range []string{"", id.String(), "in_" + id.String(), "cat_" + id.String(), "iat_" + id.String(), "oat_" + id.String(), "pin_" + uuid.Nil.String(), "pin_not-a-uuid"} {
		if got := parseOperationID(map[string]string{"order_attempt_id": raw}); got != uuid.Nil {
			t.Errorf("parseOperationID(%q) = %v; want nil", raw, got)
		}
	}
	if got := parseOperationID(nil); got != uuid.Nil {
		t.Errorf("parseOperationID(nil) = %v; want nil", got)
	}
}

func TestVerifyBillChargeExtractsCardSnapshot(t *testing.T) {
	rawCharge := json.RawMessage(`{
		"id": "ch_card_snap",
		"customer": "cus_1",
		"status": "succeeded",
		"currency": "usd",
		"captured": true,
		"paid": true,
		"amount": 1000,
		"amount_captured": 1000,
		"payment_intent": "pi_card_snap",
		"payment_method": "pm_card_snap",
		"payment_method_details": {
			"card": {
				"brand": "visa",
				"last4": "4242"
			}
		}
	}`)
	verified, err := verifyBillCharge(rawCharge, StripeBillPayment{
		ID:              "inpay_1",
		ChargeID:        "ch_card_snap",
		PaymentIntentID: "pi_card_snap",
		Currency:        "USD",
		Amount:          1000,
	})
	require.NoError(t, err)
	require.Equal(t, "pm_card_snap", verified.PaymentMethodRef)
	require.Equal(t, "visa", verified.CardBrand)
	require.Equal(t, "4242", verified.CardLast4)

	idx := newStripeChargeIndex([]json.RawMessage{rawCharge})
	indexed, ok := idx.lookupCharge("ch_card_snap", "pi_card_snap", "USD", 1000)
	require.True(t, ok)
	require.Equal(t, "pm_card_snap", indexed.PaymentMethod)
	require.Equal(t, "visa", indexed.CardBrand)
	require.Equal(t, "4242", indexed.CardLast4)
}
