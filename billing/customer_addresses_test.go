package billing

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

func TestAddressIDRoundTrip(t *testing.T) {
	u := uuid.New()
	id := AddressID(u)
	if id.IsZero() {
		t.Fatal("non-nil AddressID reported zero")
	}
	want := "adr_" + u.String()
	if id.String() != want {
		t.Fatalf("String() = %q, want %q", id.String(), want)
	}
	parsed, err := ParseAddressID(want)
	if err != nil {
		t.Fatalf("ParseAddressID(%q): %v", want, err)
	}
	if parsed != id {
		t.Fatalf("parsed = %v, want %v", parsed, id)
	}
	raw, err := json.Marshal(id)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var back AddressID
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if back != id {
		t.Fatalf("round-trip = %v, want %v", back, id)
	}

	// Zero id marshals to "" and unmarshals cleanly.
	var zero AddressID
	if !zero.IsZero() || zero.String() != "" {
		t.Fatalf("zero id: IsZero=%v String=%q", zero.IsZero(), zero.String())
	}
	if parsedZero, err := ParseAddressID(""); err != nil || !parsedZero.IsZero() {
		t.Fatalf("ParseAddressID(\"\") = %v, %v", parsedZero, err)
	}

	// Wrong prefix and bare UUID are refused.
	for _, bad := range []string{u.String(), "pm_" + u.String(), "adr_not-a-uuid", "adr_" + uuid.Nil.String()} {
		if _, err := ParseAddressID(bad); err == nil {
			t.Errorf("ParseAddressID(%q) succeeded, want error", bad)
		}
	}
}
