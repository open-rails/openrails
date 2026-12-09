package notificationinbox

import (
	"slices"
	"testing"

	"github.com/google/uuid"
)

func TestWakeParamsAndNormalizeEndpoints(t *testing.T) {
	if _, ok := wakeParams(uuid.Nil, "issuer:https://one.example"); ok {
		t.Fatal("wakeParams with nil merchant must return false")
	}
	if _, ok := wakeParams(uuid.New()); ok {
		t.Fatal("wakeParams with no endpoints must return false")
	}
	if _, ok := wakeParams(uuid.New(), "", ""); ok {
		t.Fatal("wakeParams with only blank endpoints must return false")
	}
	if params, ok := wakeParams(uuid.New(), "issuer:https://one.example"); !ok || params == nil {
		t.Fatal("wakeParams with valid merchant and endpoint must return params")
	}
	got := normalizeEndpoints([]string{"issuer:https://one.example", "", "issuer:https://one.example", "default"})
	if !slices.Equal(got, []string{"issuer:https://one.example", "default"}) {
		t.Fatalf("normalizeEndpoints = %v, want [issuer:https://one.example default]", got)
	}
}
