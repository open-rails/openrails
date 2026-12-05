package stripe

import (
	"testing"

	"github.com/google/uuid"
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
