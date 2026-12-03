package cardguard

import (
	"encoding/json"
	"testing"
)

// An E.164 phone number is one unseparated run of at most 15 digits after a
// + in a phone field; a + before a longer or separated card number, or an
// Amex or 14-digit Diners number no phone number is shaped like, hides nothing.
func TestAPlusExemptsOnlyAnE164Number(t *testing.T) {
	for value, card := range map[string]bool{
		"+4915112345678":       false, // 13 digits, Luhn-valid: a German mobile
		"+491511234567891":     false, // 15 digits, Luhn-valid: E.164's longest
		"+378282246310005":     true,  // 15 digits, Amex: +37x numbers reach 14
		"+30569309025904":      true,  // 14 digits, Diners: +30's 14-digit numbers are 800
		"+36227206271667":      true,  // 14 digits, Diners: Hungary's reach 11
		"+4222222222222":       false, // 13 digits, Visa
		"+4111111111111111":    true,  // 16 digits
		"+4111 1111 1111 1111": true,  // separated
		"4915112345678":        true,  // no +: as long as a card number
	} {
		if !ContainsPAN(value) {
			t.Errorf("ContainsPAN(%q) = false, want true", value)
		}
		if got := ContainsPhonePAN(value); got != card {
			t.Errorf("ContainsPhonePAN(%q) = %v, want %v", value, got, card)
		}
	}
}

func TestPANFieldExemptsOnlyATypedPhone(t *testing.T) {
	phone := "+4915112345678"
	for _, tc := range []struct {
		name  string
		value any
		field string
	}{
		{"string phone", struct {
			Phone string `json:"phone"`
		}{phone}, ""},
		{"pointer phone", struct {
			Phone *string `json:"phone"`
		}{&phone}, ""},
		{"name after phone", struct {
			Phone string `json:"phone"`
			Name  string `json:"name"`
		}{phone, "+378282246310005"}, "name"},
		{"card in phone", struct {
			Phone string `json:"phone"`
		}{"+4111111111111111"}, "phone"},
		{"map phone", map[string]string{"phone": phone}, "phone"},
		{"raw phone", json.RawMessage(`{"phone":"+4915112345678"}`), "phone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := PANField(tc.value); got != tc.field {
				t.Errorf("PANField() = %q, want %q", got, tc.field)
			}
		})
	}
}
