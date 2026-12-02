package contract

import "testing"

// A payment or reversal names exactly one payable: an invoice, or the expired
// checkout session holding money that came late.
func TestPaymentNamesOnePayable(t *testing.T) {
	const invoice, session = "01a211d7-a76c-7291-9740-dfd33f683595", "01a211d7-a76c-7291-9740-dfd33f683596"
	for _, c := range []struct {
		name string
		set  map[string]string
		ok   bool
	}{
		{"invoice", map[string]string{"invoice_id": invoice}, true},
		{"held on a checkout session", map[string]string{"checkout_session_id": session}, true},
		{"none", map[string]string{}, false},
		{"both", map[string]string{"invoice_id": invoice, "checkout_session_id": session}, false},
	} {
		if err := ValidateValues(profile(t, "payments"), row(t, "payments", c.set)); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
