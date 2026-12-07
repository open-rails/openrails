package network_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/network"
)

func TestSchemaName(t *testing.T) {
	if got := network.SchemaName(""); got != "billing_network" {
		t.Fatalf("SchemaName(\"\") = %q, want billing_network", got)
	}
	if got := network.SchemaName("billing"); got != "billing_network" {
		t.Fatalf("SchemaName(\"billing\") = %q, want billing_network", got)
	}
	if got := network.SchemaName("custom_core"); got != "custom_core_network" {
		t.Fatalf("SchemaName(\"custom_core\") = %q, want custom_core_network", got)
	}
}

func TestPrefixedIDs(t *testing.T) {
	u := uuid.New()

	prf := network.ProfileID(u)
	if !strings.HasPrefix(prf.String(), "prf_") {
		t.Fatalf("ProfileID.String() = %q, want prf_ prefix", prf.String())
	}
	parsedPrf, err := network.ParseProfileID(prf.String())
	if err != nil || parsedPrf != prf {
		t.Fatalf("ParseProfileID(%q) = %v, %v", prf.String(), parsedPrf, err)
	}
	if _, err := network.ParseProfileID("nadr_" + u.String()); err == nil {
		t.Fatalf("ParseProfileID accepted wrong prefix")
	}

	adr := network.AddressID(u)
	if !strings.HasPrefix(adr.String(), "nadr_") {
		t.Fatalf("AddressID.String() = %q, want nadr_ prefix", adr.String())
	}
	parsedAdr, err := network.ParseAddressID(adr.String())
	if err != nil || parsedAdr != adr {
		t.Fatalf("ParseAddressID(%q) = %v, %v", adr.String(), parsedAdr, err)
	}

	pm := network.PaymentMethodID(u)
	if !strings.HasPrefix(pm.String(), "npm_") {
		t.Fatalf("PaymentMethodID.String() = %q, want npm_ prefix", pm.String())
	}
	parsedPM, err := network.ParsePaymentMethodID(pm.String())
	if err != nil || parsedPM != pm {
		t.Fatalf("ParsePaymentMethodID(%q) = %v, %v", pm.String(), parsedPM, err)
	}

	lk := network.LinkID(u)
	if !strings.HasPrefix(lk.String(), "nlk_") {
		t.Fatalf("LinkID.String() = %q, want nlk_ prefix", lk.String())
	}
	parsedLk, err := network.ParseLinkID(lk.String())
	if err != nil || parsedLk != lk {
		t.Fatalf("ParseLinkID(%q) = %v, %v", lk.String(), parsedLk, err)
	}

	// Zero values round-trip as empty string.
	zeroPrf, err := network.ParseProfileID("")
	if err != nil || !zeroPrf.IsZero() || zeroPrf.String() != "" {
		t.Fatalf("zero ProfileID round-trip failed: %v, %v", zeroPrf, err)
	}
}

func TestPaymentMethodRedactsVaultTokenRef(t *testing.T) {
	secret := "tok_secret_vault_ref_987654321"
	pm := network.PaymentMethod{
		ID:             network.PaymentMethodID(uuid.New()),
		ProfileID:      network.ProfileID(uuid.New()),
		VaultNamespace: "/network/profiles/test",
		VaultTokenRef:  secret,
		CardBrand:      "visa",
		CardLast4:      "4242",
		CardExpMonth:   12,
		CardExpYear:    2030,
		Status:         network.PaymentMethodStatusActive,
		CreatedAt:      time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC),
	}

	raw, err := json.Marshal(pm)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "vault_token_ref") || strings.Contains(string(raw), "VaultTokenRef") {
		t.Fatalf("VaultTokenRef leaked into JSON: %s", raw)
	}
	if strings.Contains(pm.String(), secret) || strings.Contains(pm.GoString(), secret) {
		t.Fatalf("VaultTokenRef leaked into String/GoString")
	}

	// UnmarshalJSON must ignore any vault_token_ref supplied on the wire.
	var decoded network.PaymentMethod
	injected := `{"id":"` + pm.ID.String() + `","profile_id":"` + pm.ProfileID.String() + `","vault_namespace":"/ns","vault_token_ref":"injected","VaultTokenRef":"injected","status":"active"}`
	if err := json.Unmarshal([]byte(injected), &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded.VaultTokenRef != "" {
		t.Fatalf("UnmarshalJSON populated VaultTokenRef: %q", decoded.VaultTokenRef)
	}
}

func TestNormalizeAddress(t *testing.T) {
	str := func(s string) *string { return &s }

	norm, err := network.NormalizeAddress(billing.BillingAddress{
		Line1:      str("  123 Market St  "),
		Line2:      str("   "),
		City:       str(" San Francisco "),
		State:      str(" CA "),
		PostalCode: str(" 94105 "),
		Country:    str(" us "),
	})
	if err != nil {
		t.Fatalf("NormalizeAddress valid: %v", err)
	}
	if norm.Line1 == nil || *norm.Line1 != "123 Market St" {
		t.Fatalf("Line1 = %v, want 123 Market St", norm.Line1)
	}
	if norm.Line2 != nil {
		t.Fatalf("Line2 = %v, want nil for whitespace", norm.Line2)
	}
	if norm.Country == nil || *norm.Country != "US" {
		t.Fatalf("Country = %v, want US", norm.Country)
	}

	if _, err := network.NormalizeAddress(billing.BillingAddress{
		Line1:   str("   "),
		Country: str("US"),
	}); !errors.Is(err, network.ErrInvalid) {
		t.Fatalf("empty line1 error = %v, want ErrInvalid", err)
	}

	for _, bad := range []string{"", "U", "USA", "12", "U1"} {
		if _, err := network.NormalizeAddress(billing.BillingAddress{
			Line1:   str("123 Main"),
			Country: str(bad),
		}); !errors.Is(err, network.ErrInvalid) {
			t.Fatalf("country %q error = %v, want ErrInvalid", bad, err)
		}
	}
}
