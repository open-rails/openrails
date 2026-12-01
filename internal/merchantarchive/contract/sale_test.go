package contract

import "testing"

func TestRetainedSaleNetworkDigest(t *testing.T) {
	const field = "provider_intents.nmi_sale.payload"
	if err := validateJSON(field, `{"client_network":"AAAAAAAAAAAAAAAAAAAAAA"}`); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"client_network":"192.0.2.1"}`,
		`{"client_network":"AAAAAAAAAAAAAAAAAAAAAB"}`,
	} {
		if err := validateJSON(field, raw); err == nil {
			t.Errorf("accepted invalid network digest %s", raw)
		}
	}
}
