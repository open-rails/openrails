package webhooks

import (
	"testing"

	"github.com/google/uuid"
)

// A provider echoes the attempt id it was given.
func TestProviderAttemptID(t *testing.T) {
	id := uuid.MustParse("0193a1b2-c3d4-7e5f-8a6b-7c8d9e0f1a2b")
	for _, raw := range []string{"cat_" + id.String(), " cat_" + id.String() + " "} {
		if got, ok := ccbillReservation(raw); !ok || got != id {
			t.Errorf("ccbillReservation(%q) = %v, %v; want %v", raw, got, ok, id)
		}
		if got := parseCollectionAttemptID(map[string]string{"order_attempt_id": raw}); got != id {
			t.Errorf("parseCollectionAttemptID(%q) = %v; want %v", raw, got, id)
		}
	}
	for _, raw := range []string{"", id.String(), "in_" + id.String(), "iat_" + id.String(), "oat_" + id.String(), "cat_" + uuid.Nil.String(), "cat_not-a-uuid"} {
		if got, ok := ccbillReservation(raw); ok {
			t.Errorf("ccbillReservation(%q) = %v; want refused", raw, got)
		}
		if got := parseCollectionAttemptID(map[string]string{"order_attempt_id": raw}); got != uuid.Nil {
			t.Errorf("parseCollectionAttemptID(%q) = %v; want nil", raw, got)
		}
	}
	if got := parseCollectionAttemptID(nil); got != uuid.Nil {
		t.Errorf("parseCollectionAttemptID(nil) = %v; want nil", got)
	}
}
