package service

import (
	"strings"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

func TestValidateCreateCustomerAddress(t *testing.T) {
	label := "  Home  "
	phone := "  +14155551234  "
	got, err := validateCreateCustomerAddress(billing.CreateCustomerAddressParams{
		Label:         &label,
		RecipientName: "  Ada Lovelace  ",
		Phone:         &phone,
		Address: billing.PostalAddress{
			Line1:      "  123 Analytical Engine Way  ",
			Line2:      "  Apt 4B  ",
			City:       "  London  ",
			State:      "  LDN  ",
			PostalCode: "  SW1A 1AA  ",
			Country:    "gb",
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.label == nil || *got.label != "Home" {
		t.Fatalf("label = %v, want Home", got.label)
	}
	if got.recipientName != "Ada Lovelace" {
		t.Fatalf("recipientName = %q", got.recipientName)
	}
	if got.phone == nil || *got.phone != "+14155551234" {
		t.Fatalf("phone = %v", got.phone)
	}
	if got.address.Country != "GB" || got.address.Line1 != "123 Analytical Engine Way" || got.address.Line2 != "Apt 4B" {
		t.Fatalf("address = %+v", got.address)
	}

	// Blank optional label/phone normalize to nil.
	blank := "   "
	gotBlank, err := validateCreateCustomerAddress(billing.CreateCustomerAddressParams{
		Label:         &blank,
		RecipientName: "Ada",
		Phone:         &blank,
		Address:       billing.PostalAddress{Line1: "123 Main", Country: "US"},
	})
	if err != nil {
		t.Fatalf("unexpected error for blank optionals: %v", err)
	}
	if gotBlank.label != nil || gotBlank.phone != nil {
		t.Fatalf("expected nil label/phone, got %v / %v", gotBlank.label, gotBlank.phone)
	}

	// Invalid cases.
	pan := "4111111111111111"
	tooLongLabel := strings.Repeat("a", 81)
	cases := []struct {
		name string
		in   billing.CreateCustomerAddressParams
	}{
		{"missing recipient", billing.CreateCustomerAddressParams{Address: billing.PostalAddress{Line1: "123 Main", Country: "US"}}},
		{"missing line1", billing.CreateCustomerAddressParams{RecipientName: "Ada", Address: billing.PostalAddress{Country: "US"}}},
		{"bad country", billing.CreateCustomerAddressParams{RecipientName: "Ada", Address: billing.PostalAddress{Line1: "123 Main", Country: "USA"}}},
		{"label too long", billing.CreateCustomerAddressParams{Label: &tooLongLabel, RecipientName: "Ada", Address: billing.PostalAddress{Line1: "123 Main", Country: "US"}}},
		{"pan in line1", billing.CreateCustomerAddressParams{RecipientName: "Ada", Address: billing.PostalAddress{Line1: "4111 1111 1111 1111", Country: "US"}}},
		{"pan in recipient", billing.CreateCustomerAddressParams{RecipientName: pan, Address: billing.PostalAddress{Line1: "123 Main", Country: "US"}}},
		{"pan in phone", billing.CreateCustomerAddressParams{RecipientName: "Ada", Phone: &pan, Address: billing.PostalAddress{Line1: "123 Main", Country: "US"}}},
		{"nul byte", billing.CreateCustomerAddressParams{RecipientName: "Ada\x00", Address: billing.PostalAddress{Line1: "123 Main", Country: "US"}}},
	}
	for _, tc := range cases {
		if _, err := validateCreateCustomerAddress(tc.in); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestValidateUpdateCustomerAddress(t *testing.T) {
	if _, err := validateUpdateCustomerAddress(billing.UpdateCustomerAddressParams{}); err == nil {
		t.Fatal("empty update must be rejected")
	}

	upd, err := validateUpdateCustomerAddress(billing.UpdateCustomerAddressParams{
		Label: catalog.Null[string](),
		Phone: catalog.Value("+12025550123"),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !upd.setLabel || upd.label != nil {
		t.Fatalf("expected label cleared, got set=%v val=%v", upd.setLabel, upd.label)
	}
	if !upd.setPhone || upd.phone == nil || *upd.phone != "+12025550123" {
		t.Fatalf("expected phone set, got set=%v val=%v", upd.setPhone, upd.phone)
	}

	blank := "   "
	if _, err := validateUpdateCustomerAddress(billing.UpdateCustomerAddressParams{RecipientName: &blank}); err == nil {
		t.Fatal("blank recipient_name must be rejected")
	}
}
