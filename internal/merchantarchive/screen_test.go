package merchantarchive

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/catalogrev"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
)

const (
	testMerchant = "11111111-1111-4111-8111-111111111111"
	// testDigest is a SHA-256 in hex holding a Luhn-valid 13-digit run.
	testDigest = "6deaa6624932193858afdeb8fde84697ebf9b64b5631a638927cdd69d0260f50"
	testPlanID = "2308791993042649354"
	testCard   = "4111111111111111"
)

// testPlan is a table plan of merchant_id and columns, each "name type".
func testPlan(name string, columns ...string) *tablePlan {
	t := &tablePlan{Name: name, Columns: []columnPlan{{Name: "merchant_id", Type: "uuid"}}, Derived: derivedColumns[name]}
	for _, c := range columns {
		n, typ, _ := strings.Cut(c, " ")
		t.Columns = append(t.Columns, columnPlan{Name: n, Type: typ})
	}
	return t
}

// inspectRow screens one row of t given by column name, unnamed columns NULL.
func inspectRow(t *tablePlan, set map[string]string) error {
	values := make([]*string, len(t.Columns))
	values[0] = new(testMerchant)
	for name, v := range set {
		values[t.column(name)] = new(v)
	}
	return t.inspect(values)
}

func TestFixturesPassTheCardScan(t *testing.T) {
	for _, v := range []string{testPlanID, testDigest, testCard, "+4222222222222"[1:]} {
		if !cardguard.ContainsPAN(v) {
			t.Fatalf("fixture %s must pass the card scan", v)
		}
	}
}

func TestDecodeCopyRowReadsWhatPostgreSQLStores(t *testing.T) {
	for _, c := range []struct {
		line string
		want []*string
	}{
		{"a\t\\N\tb", []*string{new("a"), nil, new("b")}},
		{`x\\N` + "\t" + `\t\n\r\b\f\v`, []*string{new(`x\N`), new("\t\n\r\b\f\v")}},
		// An escaped tab is no delimiter; octal and hex escapes are bytes.
		{"a\\\tb\t\\064\\x31\\x3", []*string{new("a\tb"), new("41\x03")}},
		{`\q\x\8`, []*string{new("qx8")}},
		{"\t", []*string{new(""), new("")}},
	} {
		got, err := decodeCopyRow(c.line, len(c.want))
		if err != nil {
			t.Fatalf("%q: %v", c.line, err)
		}
		for i := range c.want {
			if (got[i] == nil) != (c.want[i] == nil) || got[i] != nil && *got[i] != *c.want[i] {
				t.Fatalf("%q field %d = %v, want %v", c.line, i, got[i], c.want[i])
			}
		}
	}
	for _, line := range []string{`a\`, `a\.b`, "a\tb"} {
		if _, err := decodeCopyRow(line, 1); err == nil {
			t.Errorf("%q accepted", line)
		}
	}
}

func TestArrayItems(t *testing.T) {
	items, ok := arrayItems(`{a,"b c","d\"e",NULL,"NULL"}`)
	if !ok || strings.Join(items, "|") != `a|b c|d"e|NULL` {
		t.Fatalf("items = %q, %v", items, ok)
	}
	for _, v := range []string{`[1:1]={a}`, `{{a}}`, `{a b}`, `{a,}`, `{"a}`, `a`} {
		if _, ok := arrayItems(v); ok {
			t.Errorf("%q accepted", v)
		}
	}
}

// A card number or a secret in any text refuses the row, however COPY
// escapes it; its error names the column, never the value.
func TestScreenRefusesCardNumbersAndSecrets(t *testing.T) {
	customers := testPlan("customers", "invoice_memo text", "invoice_billing_contacts jsonb", "invoice_tax jsonb")
	products := testPlan("products", "entitlements text[]")
	paymentsPlan := testPlan("payments", "metadata jsonb", "transaction_id text")
	refused := []struct {
		t   *tablePlan
		row map[string]string
	}{
		{customers, map[string]string{"invoice_memo": "card 4111 1111 1111 1111"}},
		{customers, map[string]string{"invoice_billing_contacts": `[{"name": "4111111111111111", "email": "a@example.com"}]`}},
		{customers, map[string]string{"invoice_tax": `{"4111111111111111": "x"}`}},
		{customers, map[string]string{"invoice_tax": `{"memo": "4111111111111111", "memo": "1"}`}},
		{products, map[string]string{"entitlements": `{member,"4111 1111 1111 1111"}`}},
		{paymentsPlan, map[string]string{"transaction_id": "4111111111111111"}},
	}
	for _, secret := range []string{"sk_live_x", "sk_test_x", "rk_live_x", "rk_test_x", "whsec_x", "pus_x", "csess_x", "key_prod_x", "key_test_x", "token hvs.CAESIx", "token hvb.CAESIx", "-----BEGIN PRIVATE KEY-----"} {
		refused = append(refused, struct {
			t   *tablePlan
			row map[string]string
		}{customers, map[string]string{"invoice_memo": "a " + secret}})
	}
	for _, c := range refused {
		err := inspectRow(c.t, c.row)
		if err == nil || strings.Contains(err.Error(), "4111") || strings.Contains(err.Error(), "_x") || strings.Contains(err.Error(), "hvs.") || strings.Contains(err.Error(), "hvb.") {
			t.Errorf("%s %v: %v", c.t.Name, c.row, err)
		}
	}
	// COPY's escapes are decoded before the screen reads a value.
	values, err := decodeCopyRow(testMerchant+"\t"+`\x34111111111111111`+"\t\\N\t\\N", 4)
	if err == nil {
		err = customers.inspect(values)
	}
	if err == nil {
		t.Error("an escaped card number was accepted")
	}
	// payments.metadata string leaves are screened for PANs and secrets.
	for _, bad := range []string{
		`{"order": "4111111111111111"}`,
		`{"secret": "pus_secret123"}`,
		`{"session": "csess_secret123"}`,
		`{"bt": "key_prod_abc123"}`,
		`{"vault": "hvb.batchToken123"}`,
	} {
		if err := inspectRow(paymentsPlan, map[string]string{"metadata": bad}); err == nil {
			t.Errorf("payments.metadata %s was accepted", bad)
		}
	}
	if err := inspectRow(paymentsPlan, map[string]string{"metadata": `{"stripe_payment_intent_id": "pi_123", "order_ref": "ord-42"}`}); err != nil {
		t.Errorf("valid payments.metadata refused: %v", err)
	}
	// A secret's short prefix inside a word is no secret.
	for _, word := range []string{"campus_plan", "monkey_test_run", "archvb.x", "access_level", "process_id", "success_code"} {
		if err := inspectRow(customers, map[string]string{"invoice_memo": word}); err != nil {
			t.Errorf("%s refused: %v", word, err)
		}
	}
}

// What an engine writes that may look card-like is exempt at its own path,
// in its own form; the same digits anywhere else are refused.
func TestScreenExemptsIdentifiersInTheirShape(t *testing.T) {
	customer, invoice := "01a211d7-a76c-7291-9740-dfd33f683595", "01a211d7-a76c-7291-9740-dfd33f683596"
	key := payments.CustomerPaymentKey("invoice_collection", uuid.MustParse(customer), "the customer's own key")
	key = key[:len(key)-64] + testDigest
	bindings := testPlan("price_psp_bindings", "rail text", "plan_id text")
	history := testPlan("merchant_config_changes", "changes jsonb")
	operations := testPlan("actions", "intent_type text", "rail text", "customer_id uuid", "invoice_id uuid", "idempotency_key text", "payload jsonb", "result_evidence jsonb")
	collections := testPlan("payment_collections", "collection_type text", "rail text", "rail_state jsonb")
	methods := testPlan("payment_methods", "customer_id uuid", "billing_details jsonb", "capture jsonb")
	accounts := testPlan("customers", "low_balance_amounts jsonb")
	page := "https://sandbox-api.ccbill.com/wap-frontflex/flexforms/critical-flex?clientAccnum=999999&signature=" + testDigest + "&username=alice"
	for _, c := range []struct {
		t   *tablePlan
		row map[string]string
		ok  bool
	}{
		{bindings, map[string]string{"rail": "solana", "plan_id": testPlanID}, true},
		{bindings, map[string]string{"rail": "nmi", "plan_id": testPlanID}, false},
		{history, map[string]string{"changes": `{"version": 1, "fields": {"plans": {"after": {"solana": {"rail": "solana", "plan_id": "` + testPlanID + `"}}}}}`}, true},
		{history, map[string]string{"changes": `{"version": 1, "fields": {"plans": {"after": {"nmi": {"rail": "nmi", "plan_id": "` + testPlanID + `"}}}}}`}, false},
		{history, map[string]string{"changes": `{"version": 1, "fields": {"display_name": {"after": "` + testPlanID + `"}}}`}, false},
		{collections, map[string]string{"collection_type": "solana_pay", "rail": "solana", "rail_state": `{"flow": "subscribe", "plan_id": "` + testPlanID + `"}`}, true},
		{operations, map[string]string{"intent_type": "tier_change", "rail": "solana", "payload": `{"plan_id": ` + testPlanID + `, "amount": ` + testCard + `}`}, true},
		{collections, map[string]string{"collection_type": "ccbill_flexform", "rail": "ccbill", "rail_state": `{"checkout_url": "` + page + `"}`}, true},
		{collections, map[string]string{"collection_type": "ccbill_flexform", "rail": "ccbill", "rail_state": `{"checkout_url": "` + strings.Replace(page, "alice", testCard, 1) + `"}`}, false},
		{collections, map[string]string{"collection_type": "ccbill_flexform", "rail": "ccbill", "rail_state": `{"checkout_url": "https://x.example/?signature=4111111111111111"}`}, false},
		{collections, map[string]string{"collection_type": "ccbill_flexform", "rail": "ccbill", "rail_state": `{"username": "` + testDigest + `"}`}, false},
		{operations, map[string]string{"intent_type": "invoice_collection", "rail": "nmi", "customer_id": customer, "invoice_id": invoice, "idempotency_key": key}, true},
		{operations, map[string]string{"intent_type": "invoice_collection", "rail": "nmi", "idempotency_key": "caller:" + testDigest}, false},
		{operations, map[string]string{"intent_type": "card_sale", "rail": "nmi", "payload": `{"amount": "` + testCard + `", "request_fingerprint": "` + testDigest + `", "billing": {"phone": "+4915112345678"}}`}, true},
		{operations, map[string]string{"intent_type": "card_sale", "rail": "nmi", "payload": `{"description": "` + testCard + `"}`}, false},
		{operations, map[string]string{"intent_type": "card_sale", "rail": "nmi", "payload": `{"billing": {"phone": "+4111111111111111"}}`}, false},
		{operations, map[string]string{"intent_type": "card_sale", "rail": "nmi", "payload": `{"billing": {"city": "+4915112345678"}}`}, false},
		{methods, map[string]string{"billing_details": `{"phone": "+4915112345678"}`}, true},
		{accounts, map[string]string{"low_balance_amounts": `{"USD": ` + testCard + `}`}, true},
	} {
		if err := inspectRow(c.t, c.row); (err == nil) != c.ok {
			t.Errorf("%s %v: %v", c.t.Name, c.row, err)
		}
	}
}

// An exemption is its column's and path's, not its key name's: the same names
// anywhere else are text, and every JSON number's digits are read.
func TestScreenExemptsOnlyAtTheirPath(t *testing.T) {
	customers := testPlan("customers", "invoice_tax jsonb")
	operations := testPlan("actions", "intent_type text", "rail text", "payload jsonb")
	for _, tax := range []string{
		`{"amount": "` + testCard + `"}`,
		`{"n": ` + testCard + `}`,
		`{"rail": "solana", "plan_id": "` + testCard + `"}`,
		`{"request_fingerprint": "` + testCard + strings.Repeat("a", 48) + `"}`,
		`{"phone": "+4222222222222"}`,
		`{"checkout_url": "https://x.example/?signature=` + testDigest + `&u=4111 1111 1111 1111"}`,
	} {
		if err := inspectRow(customers, map[string]string{"invoice_tax": tax}); err == nil {
			t.Errorf("invoice_tax %s accepted", tax)
		}
	}
	for _, payload := range []string{
		`{"card": {"brand": "visa", "last4": ` + testCard + `}}`,
		`{"card": {"brand": "visa", "last4": "` + testCard + `"}}`,
		`{"amount": "` + testCard + `.0"}`,
	} {
		if err := inspectRow(operations, map[string]string{"intent_type": "card_sale", "rail": "nmi", "payload": payload}); err == nil {
			t.Errorf("card_sale payload %s accepted", payload)
		}
	}
}

// The signature is cut out of a link as written; the rest is read raw, so a
// spaced card number does not become a query's encoded one.
func TestSignatureIsCutOutOfTheLinkAsWritten(t *testing.T) {
	collections := testPlan("payment_collections", "collection_type text", "rail text", "rail_state jsonb")
	base := "https://sandbox-api.ccbill.com/wap-frontflex/flexforms/critical-flex?clientAccnum=999999&signature=" + testDigest
	for link, ok := range map[string]bool{
		base:                                     true,
		base + "&username=alice":                 true,
		base + "&note=4111 1111 1111 1111":       false,
		base + "&note=4111%201111%201111%201111": true, // as written, no card-shaped run
		base + "1":                               false,
		base + "&signature=" + testDigest:        false,
	} {
		err := inspectRow(collections, map[string]string{"collection_type": "ccbill_flexform", "rail": "ccbill", "rail_state": `{"checkout_url": "` + link + `"}`})
		if (err == nil) != ok {
			t.Errorf("%s: %v", link, err)
		}
	}
}

// A key's digest is exempt only as the row's own engine key: its type's kind
// and its own customer or invoice.
func TestEngineKeysAreTheRowsOwn(t *testing.T) {
	customer, other, invoice := uuid.New(), uuid.New(), uuid.New()
	withDigest := func(key string) string { return key[:len(key)-64] + testDigest }
	operations := testPlan("actions", "intent_type text", "customer_id uuid", "invoice_id uuid", "idempotency_key text", "payload jsonb")
	retry := "invoice_collection:" + invoice.String() + ":retry:" + testDigest[:32]
	for _, c := range []struct {
		row map[string]string
		ok  bool
	}{
		{map[string]string{"intent_type": "invoice_collection", "customer_id": customer.String(), "idempotency_key": withDigest(payments.CustomerPaymentKey("invoice_collection", customer, "k"))}, true},
		{map[string]string{"intent_type": "invoice_collection", "customer_id": customer.String(), "idempotency_key": withDigest(payments.CustomerPaymentKey("invoice_collection", other, "k"))}, false},
		{map[string]string{"intent_type": "invoice_collection", "customer_id": customer.String(), "idempotency_key": withDigest(payments.CustomerPaymentKey("card_sale", customer, "k"))}, false},
		{map[string]string{"intent_type": "card_sale", "customer_id": customer.String(), "idempotency_key": withDigest(payments.CustomerPaymentKey("card_sale", customer, "k"))}, false},
		{map[string]string{"intent_type": "subscription_collection", "payload": `{"renewal": {"customer_id": "` + customer.String() + `"}}`, "idempotency_key": withDigest(payments.CustomerPaymentKey("manual_rebill", customer, "k"))}, true},
		{map[string]string{"intent_type": "subscription_collection", "payload": `{"renewal": {"customer_id": "` + other.String() + `"}}`, "idempotency_key": withDigest(payments.CustomerPaymentKey("manual_rebill", customer, "k"))}, false},
		{map[string]string{"intent_type": "invoice_collection", "customer_id": customer.String(), "invoice_id": invoice.String(), "idempotency_key": retry}, true},
		{map[string]string{"intent_type": "invoice_collection", "customer_id": customer.String(), "invoice_id": other.String(), "idempotency_key": retry}, false},
	} {
		if err := inspectRow(operations, c.row); (err == nil) != c.ok {
			t.Errorf("%v: %v", c.row, err)
		}
	}

}

// Every value is its column's type as PostgreSQL writes it before PostgreSQL
// reads it: a refusal there would quote the value into the server log.
func TestValuesAreTheirTypes(t *testing.T) {
	values := testPlan("customers", "id uuid", "created_at timestamp with time zone", "invoice_net_terms_days integer", "revision bigint",
		"archived boolean", "request_digest bytea", "invoice_tax jsonb", "invoice_memo text", "entitlements text[]")
	good := map[string]string{"id": "01a211d7-a76c-7291-9740-dfd33f683595", "created_at": "2026-12-03 19:15:46.123456+00", "invoice_net_terms_days": "30",
		"revision": "-9223372036854775808", "archived": "t", "request_digest": `\x0aff`, "invoice_tax": `{"a": "😀"}`, "invoice_memo": "memo", "entitlements": "{a}"}
	if err := inspectRow(values, good); err != nil {
		t.Fatalf("PostgreSQL's own spelling: %v", err)
	}
	for column, bad := range map[string]string{
		"id":                     "4111-1111-1111-1111-1111-1111-1111-1111",
		"created_at":             "4111 1111 1111 1111",
		"invoice_net_terms_days": "4111111111111111",
		"revision":               "+4111111111111111",
		"archived":               "true",
		"request_digest":         `\x4111111111111111f`,
		"invoice_tax":            `{"a": "\u0000"}`,
		"invoice_memo":           "\xff",
		"entitlements":           "{a}x",
	} {
		row := map[string]string{column: bad}
		err := inspectRow(values, row)
		if err == nil || strings.Contains(err.Error(), "4111") {
			t.Errorf("%s %q: %v", column, bad, err)
		}
	}
	if err := inspectRow(values, map[string]string{"invoice_tax": `{"a": "\ud83d"}`}); err == nil {
		t.Error("an unpaired surrogate was accepted")
	}
}

// A card capture moves once it ended, and only its nonsecret binding, its keys
// spelled exactly; a provider operation's payload and evidence hold only their
// writers' keys.
func TestRowChecksHoldCustodyToItsWriters(t *testing.T) {
	methods := testPlan("payment_methods", "customer_id uuid", "capture jsonb")
	customer, psp, custodian := uuid.New(), uuid.New(), uuid.New()
	capture := func(edit func(*models.CardCapture), extra string) string {
		c := models.CardCapture{MerchantID: uuid.MustParse(testMerchant), CustomerID: customer, PSPID: psp, CustodianID: custodian, Environment: "test",
			AccountID: "merchant_critical", ProfileID: "pro_critical", PublicAPIKey: "pk_snd_critical", APIBaseURL: "https://hs.example", SDKURL: "https://hs.example/sdk",
			VendorCustomerID: "cus_1", VendorSessionID: "ses_1", ExpiresAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}
		edit(&c)
		raw, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(string(raw), "}") + extra + "}"
	}
	for name, c := range map[string]struct {
		capture string
		ok      bool
	}{
		"expired": {capture(func(*models.CardCapture) {}, ""), true},
		"succeeded": {capture(func(c *models.CardCapture) {
			c.PaymentMethodID, c.VendorMethodID, c.AcceptedTokenHash = uuid.New(), "pm_1", strings.Repeat("ab", 32)
		}, ""), true},
		"open":         {capture(func(c *models.CardCapture) { c.SecretCiphertext = "sealed-sdk-authorization" }, ""), false},
		"unknown":      {capture(func(*models.CardCapture) {}, `,"api_key":"snd_private"`), false},
		"another":      {capture(func(c *models.CardCapture) { c.CustomerID = uuid.New() }, ""), false},
		"case variant": {capture(func(c *models.CardCapture) { c.SecretCiphertext = "sealed-sdk-authorization" }, `,"SECRET_CIPHERTEXT":""`), false},
		"upper case":   {capture(func(*models.CardCapture) {}, `,"Secret_Ciphertext":"sealed-sdk-authorization"`), false},
	} {
		if err := inspectRow(methods, map[string]string{"customer_id": customer.String(), "capture": c.capture}); (err == nil) != c.ok {
			t.Errorf("%s capture: %v", name, err)
		}
	}

	operations := testPlan("actions", "intent_type text", "rail text", "payload jsonb", "result_evidence jsonb")
	for _, c := range []struct {
		row map[string]string
		ok  bool
	}{
		{map[string]string{"intent_type": "card_sale", "payload": `{"card": {"brand": "visa", "last4": "4242", "exp_month": 12, "exp_year": 2035}}`}, true},
		{map[string]string{"intent_type": "card_sale", "payload": `{"card": {"brand": "visa", "cvc": "123"}}`}, false},
		{map[string]string{"intent_type": "card_sale", "payload": `{"Card": {"number": "4242"}}`}, false},
		{map[string]string{"intent_type": "invoice_collection", "payload": `{"custodian_binding": {"account_id": "a", "api_key": "snd_private"}}`}, false},
		{map[string]string{"intent_type": "invoice_collection", "result_evidence": `{"qualified_receipt": {"nmi": {"transaction_id": "1", "raw": "x"}}}`}, false},
		{map[string]string{"intent_type": "refund", "rail": "nmi", "payload": `{"original_payment_id": "01a236c1-2125-7548-9365-6da16ba0a9b9", "refund_reason": "duplicate"}`, "result_evidence": `{"provider_refund_id": "re_1"}`}, true},
		{map[string]string{"intent_type": "refund", "rail": "ccbill", "result_evidence": `{"rail_subscription_id": "123", "booked": true}`}, true},
		{map[string]string{"intent_type": "method_delete", "rail": "basis_theory", "result_evidence": `{"verified_absent": true, "vendor_method_id": "tok_1"}`}, true},
		{map[string]string{"intent_type": "method_delete", "rail": "basis_theory", "result_evidence": `{"unknown": true}`}, false},
		// Instructions to a provider and its answers are open, and screened.
		{map[string]string{"intent_type": "provider_cancel", "rail": "nmi", "payload": `{"user_id": "01a236c1-2125-7548-9365-6da16ba0a9b9", "rail_subscription_id": "100"}`}, true},
		{map[string]string{"intent_type": "provider_cancel", "rail": "nmi", "payload": `{"rail_subscription_id": "4111111111111111"}`}, false},
		{map[string]string{"intent_type": "tier_change", "rail": "solana", "result_evidence": `{"transaction_id": "sig1", "never_landed": "2026-06-01T00:00:00Z"}`}, true},
		{map[string]string{"intent_type": "tier_change", "rail": "solana", "result_evidence": `{"unknown": true}`}, false},
		{map[string]string{"intent_type": "tier_change", "rail": "stripe", "payload": `{"action": "upgrade"}`, "result_evidence": `{"stripe_subscription_id": "sub_1"}`}, true},
		{map[string]string{"intent_type": "stripe_checkout", "payload": `{}`, "result_evidence": `{"code": "x"}`}, true},
	} {
		if err := inspectRow(operations, c.row); (err == nil) != c.ok {
			t.Errorf("%v: %v", c.row, err)
		}
	}
}

// Where the schema's CHECKs stop, a row is held to what its engine reads:
// terms count their cadence from their anchor, a price's public id is its own.
func TestRowChecksHoldWhatTheEngineReads(t *testing.T) {
	subs := testPlan("subscriptions", "status text", "sync_status text", "rail text", "collection_policy text", "rail_subscription_id text",
		"terms_due_at timestamp with time zone", "terms_anchor_at timestamp with time zone", "terms_cadence_hours integer", "terms_cadence_months integer")
	monthly := map[string]string{"terms_anchor_at": "2026-01-15 00:00:00+00", "terms_cadence_hours": "0", "terms_cadence_months": "1"}
	for _, c := range []struct {
		row map[string]string
		ok  bool
	}{
		{map[string]string{"status": "active", "rail": "nmi", "collection_policy": "nmi_schedule", "rail_subscription_id": "100"}, true},
		// An import named by a charge awaits its schedule's binding; the
		// schema's CHECKs hold the rest.
		{map[string]string{"status": "active", "sync_status": "unverified", "rail": "nmi", "collection_policy": "nmi_schedule"}, true},
		{map[string]string{"status": "active", "sync_status": "unverified", "rail": "ccbill", "collection_policy": "provider"}, true},
		{map[string]string{"status": "active", "rail": "nmi", "collection_policy": "engine"}, true},
		{map[string]string{"status": "active", "rail": "solana", "collection_policy": "engine"}, true},
	} {
		if err := inspectRow(subs, c.row); (err == nil) != c.ok {
			t.Errorf("%v: %v", c.row, err)
		}
	}
	for due, ok := range map[string]bool{"2026-02-15 00:00:00+00": true, "2026-04-15 00:00:00+00": true, "2026-02-14 00:00:00+00": false} {
		row := map[string]string{"status": "active", "rail": "nmi", "collection_policy": "engine", "terms_due_at": due}
		for k, v := range monthly {
			row[k] = v
		}
		if err := inspectRow(subs, row); (err == nil) != ok {
			t.Errorf("due %s: %v", due, err)
		}
	}

	prices := testPlan("prices", "key text", "revision bigint", "public_id text")
	for _, c := range []struct {
		key, revision, public string
		ok                    bool
	}{
		{"monthly", "0", catalogrev.PriceID("gold", "monthly", 0), true},
		{"monthly", "2", catalogrev.PriceID("gold", "monthly", 2), true},
		{"monthly", "2", catalogrev.PriceID("gold", "monthly", 0), false},
		{"yearly", "0", catalogrev.PriceID("gold", "monthly", 0), false},
		{"monthly", "0", "gold:monthly", false},
	} {
		if err := inspectRow(prices, map[string]string{"key": c.key, "revision": c.revision, "public_id": c.public}); (err == nil) != c.ok {
			t.Errorf("%v: %v", c, err)
		}
	}
}

// A restored subscription states its derived columns as its writers do,
// whatever the source held.
func TestRestoreLineDerivesSubscriptionColumns(t *testing.T) {
	subs := testPlan("subscriptions", "status text", "rail text", "collection_policy text", "rail_subscription_id text")
	for _, c := range []struct{ status, rail, policy, want string }{
		{"active", "nmi", "nmi_schedule", "\ttrue"},
		{"active", "stripe", "engine", "\ttrue"},
		{"active", "ccbill", "provider", "\tfalse"},
		{"active", "solana", "engine", "\tfalse"},
	} {
		binding := "provider-ref"
		if c.policy == "engine" && c.rail != "solana" {
			binding = `\N`
		}
		data := strings.Join([]string{testMerchant, c.status, c.rail, c.policy, binding}, "\t")
		line, err := subs.restoreLine(data)
		if err != nil || line != data+c.want {
			t.Errorf("%v: %q, %v", c, line, err)
		}
	}
	_, err := subs.restoreLine(testMerchant + "\tactive\tnmi")
	var ae *Error
	if !errors.As(err, &ae) || ae.Code != "invalid_artifact" {
		t.Errorf("a short row = %v", err)
	}
}

// A JSON number is read as PostgreSQL stores it: one it does not write so,
// an exponent above all, is refused in every JSON column.
func TestJSONNumbersAreAsPostgreSQLWritesThem(t *testing.T) {
	customers := testPlan("customers", "invoice_tax jsonb", "limits jsonb", "low_balance_amounts jsonb")
	paymentsPlan := testPlan("payments", "metadata jsonb")
	for _, c := range []struct {
		t   *tablePlan
		row map[string]string
		ok  bool
	}{
		{customers, map[string]string{"invoice_tax": `{"a": 4.111111111111111e15}`}, false},
		{customers, map[string]string{"invoice_tax": `{"a": 4111111111111111E0}`}, false},
		{customers, map[string]string{"limits": `{"daily-spend": 4.111111111111111e15}`}, false},
		{customers, map[string]string{"low_balance_amounts": `{"USD": 4.111111111111111e15}`}, false},
		{paymentsPlan, map[string]string{"metadata": `{"a": 1e3}`}, false},
		{customers, map[string]string{"invoice_tax": `{"a": -3, "b": 1.50, "c": 0}`}, true},
		{customers, map[string]string{"limits": `{"daily-spend": ` + testCard + `}`}, true},
		{customers, map[string]string{"low_balance_amounts": `{"USD": ` + testCard + `}`}, true},
	} {
		if err := inspectRow(c.t, c.row); (err == nil) != c.ok {
			t.Errorf("%s %v: %v", c.t.Name, c.row, err)
		}
	}
}

// An exempt leaf takes one value, never a list, and a plan id its row's own
// rail.
func TestExemptLeavesAreNotWidened(t *testing.T) {
	customers := testPlan("customers", "limits jsonb", "low_balance_amounts jsonb")
	operations := testPlan("actions", "intent_type text", "rail text", "payload jsonb")
	collections := testPlan("payment_collections", "collection_type text", "rail text", "rail_state jsonb")
	for _, c := range []struct {
		t   *tablePlan
		row map[string]string
	}{
		{customers, map[string]string{"limits": `{"daily-spend": [` + testCard + `]}`}},
		{customers, map[string]string{"low_balance_amounts": `{"USD": [` + testCard + `]}`}},
		{collections, map[string]string{"collection_type": "solana_pay", "rail": "solana", "rail_state": `{"plan_id": ["` + testPlanID + `"]}`}},
		{operations, map[string]string{"intent_type": "card_sale", "rail": "nmi", "payload": `{"request_fingerprint": ["` + testDigest + `"]}`}},
		{collections, map[string]string{"collection_type": "ccbill_flexform", "rail": "ccbill", "rail_state": `{"rail": "solana", "plan_id": "` + testPlanID + `"}`}},
	} {
		if err := inspectRow(c.t, c.row); err == nil {
			t.Errorf("%s %v accepted", c.t.Name, c.row)
		}
	}
}

// The vault and billing ids a server card entry derives are 18 digits, some
// card-like: exempt in their own shape, on an NMI row.
func TestDerivedVaultIDsAreIdentifiers(t *testing.T) {
	const derived = "411111111111111118"
	if !cardguard.ContainsPAN(derived) {
		t.Fatal("the fixture must pass the card scan")
	}
	methods := testPlan("payment_methods", "rail text", "rail_customer_ref text", "rail_method_ref text")
	operations := testPlan("actions", "intent_type text", "rail text", "payload jsonb", "result_evidence jsonb")
	for _, c := range []struct {
		t   *tablePlan
		row map[string]string
		ok  bool
	}{
		{methods, map[string]string{"rail": "nmi", "rail_customer_ref": derived, "rail_method_ref": derived}, true},
		{methods, map[string]string{"rail": "stripe", "rail_customer_ref": derived}, false},
		{methods, map[string]string{"rail": "nmi", "rail_customer_ref": testCard}, false},
		{methods, map[string]string{"rail": "nmi", "rail_method_ref": "4111111111111111110"}, false},
		{operations, map[string]string{"intent_type": "invoice_collection", "rail": "nmi", "payload": `{"instrument": {"rail_customer_ref": "` + derived + `", "rail_method_ref": "` + derived + `"}}`}, true},
		{operations, map[string]string{"intent_type": "nmi_card_vault", "rail": "nmi", "result_evidence": `{"vault_id": "` + derived + `", "billing_id": "` + derived + `"}`}, true},
		{operations, map[string]string{"intent_type": "nmi_card_vault", "rail": "nmi", "result_evidence": `{"note": "` + derived + `"}`}, false},
		{operations, map[string]string{"intent_type": "invoice_collection", "rail": "nmi", "payload": `{"description": "` + derived + `"}`}, false},
	} {
		if err := inspectRow(c.t, c.row); (err == nil) != c.ok {
			t.Errorf("%s %v: %v", c.t.Name, c.row, err)
		}
	}
}

// A refund's or an NMI delete's key loses its digest only as its row's own.
func TestHashTailedKeysAreTheRowsOwn(t *testing.T) {
	payment, subscription, psp := uuid.New(), uuid.New(), uuid.New()
	operations := testPlan("actions", "intent_type text", "rail text", "subscription_id uuid", "psp_id uuid", "idempotency_key text", "payload jsonb")
	refund := "refund:" + payment.String() + ":" + testDigest
	for _, c := range []struct {
		row map[string]string
		ok  bool
	}{
		{map[string]string{"intent_type": "refund", "idempotency_key": refund, "payload": `{"original_payment_id": "` + payment.String() + `"}`}, true},
		{map[string]string{"intent_type": "refund", "idempotency_key": refund, "payload": `{"original_payment_id": "` + uuid.NewString() + `"}`}, false},
		{map[string]string{"intent_type": "card_sale", "idempotency_key": refund, "payload": `{"original_payment_id": "` + payment.String() + `"}`}, false},
		{map[string]string{"intent_type": "provider_cancel", "rail": "nmi", "subscription_id": subscription.String(), "psp_id": psp.String(),
			"idempotency_key": intents.NMIDeleteIdempotencyKey(subscription, psp, "100") + ":action:" + uuid.NewString(), "payload": `{"rail_subscription_id": "100"}`}, true},
	} {
		if err := inspectRow(operations, c.row); (err == nil) != c.ok {
			t.Errorf("%v: %v", c.row, err)
		}
	}
	// A delete's digest is its schedule's: another one's stays text.
	forged := intents.NMIDeleteIdempotencyKey(subscription, psp, "100")
	forged = forged[:len(forged)-64] + testDigest
	if err := inspectRow(operations, map[string]string{"intent_type": "provider_cancel", "rail": "nmi", "subscription_id": subscription.String(), "psp_id": psp.String(),
		"idempotency_key": forged, "payload": `{"rail_subscription_id": "100"}`}); err == nil {
		t.Error("a delete keyed by another schedule's digest passed")
	}
}

// An operation that never ran to its outcome keeps its request, read as its
// engine reads one; one that did is read whole.
func TestRetainedOperationsByOutcome(t *testing.T) {
	payload := []byte(`{"user_id": "01a236c1-2125-7548-9365-6da16ba0a9b9", "payment_method_id": "01a236c1-2125-7548-9365-6da16ba0a9b8"}`)
	op := func(status string) gen.BillingAction {
		return gen.BillingAction{ID: uuid.New(), MerchantID: uuid.MustParse(testMerchant), IntentType: intents.TypeMethodDelete, Rail: "nmi", Status: status, Payload: payload}
	}
	for _, status := range []string{intents.StatusSuperseded, intents.StatusExpired, intents.StatusFailedTerminal} {
		if err := retainedChecks[intents.TypeMethodDelete](op(status)); err != nil {
			t.Errorf("a %s removal: %v", status, err)
		}
	}
	if err := retainedChecks[intents.TypeMethodDelete](op(intents.StatusSucceeded)); err == nil {
		t.Error("a removal that succeeded with no evidence passed")
	}
	broken := op(intents.StatusSuperseded)
	broken.Payload = []byte(`{}`)
	if err := retainedChecks[intents.TypeMethodDelete](broken); err == nil {
		t.Error("a set-aside removal with no request passed")
	}
	confirmation := gen.BillingAction{ID: uuid.New(), MerchantID: uuid.MustParse(testMerchant), IntentType: intents.TypeNMIRecurringConfirmation, Status: intents.StatusSuperseded, Payload: []byte(`{}`)}
	if err := retainedChecks[intents.TypeNMIRecurringConfirmation](confirmation); err == nil {
		t.Error("a set-aside confirmation with no terms passed")
	}
}
