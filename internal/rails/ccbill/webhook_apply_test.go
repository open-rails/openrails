package ccbill

import (
	"testing"

	"github.com/google/uuid"
)

func TestCCBillOperationID(t *testing.T) {
	id := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b")
	for _, raw := range []string{"pin_" + id.String(), " pin_" + id.String() + " "} {
		if got, ok := ccbillReservation(raw); !ok || got != id {
			t.Errorf("ccbillReservation(%q) = %v, %v; want %v", raw, got, ok, id)
		}
	}
	for _, raw := range []string{"", id.String(), "in_" + id.String(), "cat_" + id.String(), "iat_" + id.String(), "oat_" + id.String(), "pin_" + uuid.Nil.String(), "pin_not-a-uuid"} {
		if got, ok := ccbillReservation(raw); ok {
			t.Errorf("ccbillReservation(%q) = %v; want refused", raw, got)
		}
	}
}
