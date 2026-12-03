package contract

import (
	"testing"

	"github.com/open-rails/openrails/internal/cardguard"
)

// A Solana plan id is the program's u64 in decimal; some pass the card scan.
// Wherever the archive holds one it is an identifier, and anywhere else the
// same digits are still refused.
func TestSolanaPlanIDIsNotACardNumber(t *testing.T) {
	const plan = "2308791993042649354"
	if !cardguard.ContainsPAN(plan) {
		t.Fatal("the fixture plan id must pass the card scan")
	}
	const owner = `"merchant_address": "4q5MVUWTVEWySWW78uppbRkxCAJKwrZcWnhbuQ5KJ9Mx"`
	accepted := []struct {
		table string
		row   map[string]string
	}{
		{"merchant_config_changes", map[string]string{"changes": `{"version": 1, "revision": 1, "fields": {"plans": {"after": {"solana": {"rail": "solana", "plan_id": "` + plan + `", "token": "USDC", ` + owner + `}}}}}`}},
		{"price_psp_bindings", map[string]string{"plan_id": plan, "configuration": `{"token": "USDC", ` + owner + `}`}},
		{"provider_intents", map[string]string{"invoice_id": "01a211d7-a76c-7291-9740-dfd33f683595", "amount": "10000000", "currency": "USD", "rail": "solana",
			"customer_id": "01a211d7-a76c-7291-9740-dfd33f683596", "psp_id": "01a211d7-a76c-7291-9740-dfd33f683597", "intent_type": "solana_pay", "status": "expired",
			"rail_state": `{"flow": "subscribe", "plan_id": "` + plan + `"}`}},
	}
	for _, c := range accepted {
		if err := ValidateValues(profile(t, c.table), row(t, c.table, c.row)); err != nil {
			t.Errorf("%s: %v", c.table, err)
		}
	}
	refused := []struct {
		table string
		row   map[string]string
	}{
		{"merchant_config_changes", map[string]string{"changes": `{"version": 1, "fields": {"plans": {"after": {"nmi": {"rail": "nmi", "plan_id": "` + plan + `"}}}}}`}},
		{"merchant_config_changes", map[string]string{"changes": `{"version": 1, "fields": {"display_name": {"after": "` + plan + `"}}}`}},
		{"price_psp_bindings", map[string]string{"plan_id": plan, "configuration": `{}`}},
	}
	for _, c := range refused {
		if ValidateValues(profile(t, c.table), row(t, c.table, c.row)) == nil {
			t.Errorf("%s accepted %v", c.table, c.row)
		}
	}
}

func TestCatalogApplicationReceiptCompatibility(t *testing.T) {
	cases := []struct {
		name    string
		result  string
		wantErr bool
	}{
		{"compact", `{"catalog_id":"default","replayed":false,"products_changed":2,"prices_changed":3}`, false},
		{"historical", `{"catalog_id":"default","replayed":false,"products_changed":2,"prices_changed":3,"application_id":"01a211d7-a76c-7291-9740-dfd33f683595","base_revision":0,"applied_revision":1}`, false},
		{"contradictory application_id", `{"catalog_id":"default","replayed":false,"products_changed":2,"prices_changed":3,"application_id":"01a211d7-a76c-7291-9740-dfd33f683596","base_revision":0,"applied_revision":1}`, true},
		{"contradictory base_revision", `{"catalog_id":"default","replayed":false,"products_changed":2,"prices_changed":3,"application_id":"01a211d7-a76c-7291-9740-dfd33f683595","base_revision":1,"applied_revision":1}`, true},
		{"contradictory applied_revision", `{"catalog_id":"default","replayed":false,"products_changed":2,"prices_changed":3,"application_id":"01a211d7-a76c-7291-9740-dfd33f683595","base_revision":0,"applied_revision":2}`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			values := row(t, "catalog_applications", map[string]string{
				"merchant_id":      "01a211d7-a76c-7291-9740-dfd33f683594",
				"application_id":   "01a211d7-a76c-7291-9740-dfd33f683595",
				"schema_version":   "1",
				"request_sha256":   `\x0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef`,
				"base_revision":    "0",
				"applied_revision": "1",
				"result":           c.result,
				"applied_at":       "2026-11-25 00:00:00+00",
			})
			if err := ValidateValues(profile(t, "catalog_applications"), values); (err != nil) != c.wantErr {
				t.Fatalf("ValidateValues() = %v, want error %v", err, c.wantErr)
			}
		})
	}
}

func profile(t *testing.T, table string) Profile {
	t.Helper()
	for _, p := range Profiles {
		if p.Name == table {
			return p
		}
	}
	t.Fatalf("no profile %s", table)
	return Profile{}
}

func row(t *testing.T, table string, set map[string]string) []*string {
	t.Helper()
	p := profile(t, table)
	values := make([]*string, len(p.Columns))
	for i, c := range p.Columns {
		if v, ok := set[c.Name]; ok {
			values[i] = &v
		}
	}
	return values
}

// The sale payload's billing phone may hold an E.164 number; no other field may.
func TestNMISalePhoneExemption(t *testing.T) {
	for _, tc := range []struct {
		billing string
		valid   bool
	}{
		{`{"phone":"+4915112345678"}`, true},
		{`{"phone":"+378282246310005"}`, false},
		{`{"phone":"+4111111111111111"}`, false},
		{`{"phone":"+3782 822463 10005"}`, false},
		{`{"phone":"sk_live_example"}`, false},
		{`{"phone":123}`, false},
		{`{"first_name":"+378282246310005"}`, false},
		{`{"city":"+4915112345678"}`, false},
	} {
		if err := validateJSON("provider_intents.nmi_sale.payload", `{"billing":`+tc.billing+`}`); (err == nil) != tc.valid {
			t.Errorf("billing %s: error = %v, want valid %v", tc.billing, err, tc.valid)
		}
	}
}
