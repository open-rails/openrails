package merchantarchive

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db/models"
)

const testMerchant = "11111111-1111-4111-8111-111111111111"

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
	payments := testPlan("payments", "metadata jsonb", "transaction_id text")
	refused := []struct {
		t   *tablePlan
		row map[string]string
	}{
		{customers, map[string]string{"invoice_memo": "card 4111 1111 1111 1111"}},
		{customers, map[string]string{"invoice_memo": "sk_live_example"}},
		{customers, map[string]string{"invoice_memo": "-----BEGIN PRIVATE KEY-----"}},
		{customers, map[string]string{"invoice_billing_contacts": `[{"name": "4111111111111111", "email": "a@example.com"}]`}},
		{customers, map[string]string{"invoice_tax": `{"4111111111111111": "x"}`}},
		{customers, map[string]string{"invoice_tax": `{"amount": "4111111111111111", "amount": "1"}`}},
		{products, map[string]string{"entitlements": `{member,"4111 1111 1111 1111"}`}},
		{payments, map[string]string{"transaction_id": "4111111111111111"}},
	}
	for _, c := range refused {
		err := inspectRow(c.t, c.row)
		if err == nil || strings.Contains(err.Error(), "4111") || strings.Contains(err.Error(), "sk_live") {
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
	// Application metadata is opaque, as it always was.
	if err := inspectRow(payments, map[string]string{"metadata": `{"order": "4111111111111111"}`}); err != nil {
		t.Errorf("metadata: %v", err)
	}
}

// What an engine writes that may look card-like is exempt by name, only in
// its own shape; the same digits anywhere else are refused.
func TestScreenExemptsIdentifiersInTheirShape(t *testing.T) {
	const plan = "2308791993042649354"
	const digest = "6deaa6624932193858afdeb8fde84697ebf9b64b5631a638927cdd69d0260f50"
	const amount = "4111111111111111"
	for _, v := range []string{plan, digest, amount} {
		if !cardguard.ContainsPAN(v) {
			t.Fatalf("fixture %s must pass the card scan", v)
		}
	}
	key := "invoice_collection:customer:01a211d7-a76c-7291-9740-dfd33f683595:" + digest
	bindings := testPlan("price_psp_bindings", "rail text", "plan_id text")
	history := testPlan("merchant_config_changes", "changes jsonb")
	operations := testPlan("provider_intents", "intent_type text", "rail text", "idempotency_key text", "payload jsonb", "result_evidence jsonb", "rail_state jsonb")
	balance := testPlan("balance_transactions", "source_id text")
	methods := testPlan("payment_methods", "customer_id uuid", "billing_details jsonb", "capture jsonb")
	page := "https://sandbox-api.ccbill.com/wap-frontflex/flexforms/critical-flex?clientAccnum=999999&signature=" + digest + "&username=alice"
	for _, c := range []struct {
		t   *tablePlan
		row map[string]string
		ok  bool
	}{
		{bindings, map[string]string{"rail": "solana", "plan_id": plan}, true},
		{bindings, map[string]string{"rail": "nmi", "plan_id": plan}, false},
		{history, map[string]string{"changes": `{"version": 1, "fields": {"plans": {"after": {"solana": {"rail": "solana", "plan_id": "` + plan + `"}}}}}`}, true},
		{history, map[string]string{"changes": `{"version": 1, "fields": {"plans": {"after": {"nmi": {"rail": "nmi", "plan_id": "` + plan + `"}}}}}`}, false},
		{history, map[string]string{"changes": `{"version": 1, "fields": {"display_name": {"after": "` + plan + `"}}}`}, false},
		{operations, map[string]string{"intent_type": "solana_pay", "rail": "solana", "rail_state": `{"flow": "subscribe", "plan_id": "` + plan + `"}`}, true},
		{operations, map[string]string{"intent_type": "ccbill_flexform", "rail": "ccbill", "rail_state": `{"checkout_url": "` + page + `"}`}, true},
		{operations, map[string]string{"intent_type": "ccbill_flexform", "rail": "ccbill", "rail_state": `{"checkout_url": "` + strings.Replace(page, "alice", "4111111111111111", 1) + `"}`}, false},
		{operations, map[string]string{"intent_type": "ccbill_flexform", "rail": "ccbill", "rail_state": `{"checkout_url": "https://x.example/?signature=4111111111111111"}`}, false},
		{operations, map[string]string{"intent_type": "ccbill_flexform", "rail": "ccbill", "rail_state": `{"username": "` + digest + `"}`}, false},
		{operations, map[string]string{"intent_type": "invoice_collection", "rail": "nmi", "idempotency_key": key}, true},
		{operations, map[string]string{"intent_type": "invoice_collection", "rail": "nmi", "idempotency_key": "caller:" + digest}, false},
		{balance, map[string]string{"source_id": key}, true},
		{operations, map[string]string{"intent_type": "nmi_sale", "rail": "nmi", "payload": `{"amount": "` + amount + `", "request_fingerprint": "` + digest + `", "billing": {"phone": "+4915112345678"}}`}, true},
		{operations, map[string]string{"intent_type": "nmi_sale", "rail": "nmi", "payload": `{"description": "` + amount + `"}`}, false},
		{operations, map[string]string{"intent_type": "nmi_sale", "rail": "nmi", "payload": `{"billing": {"phone": "+4111111111111111"}}`}, false},
		{operations, map[string]string{"intent_type": "nmi_sale", "rail": "nmi", "payload": `{"billing": {"city": "+4915112345678"}}`}, false},
		{methods, map[string]string{"billing_details": `{"phone": "+4915112345678"}`}, true},
	} {
		if err := inspectRow(c.t, c.row); (err == nil) != c.ok {
			t.Errorf("%s %v: %v", c.t.Name, c.row, err)
		}
	}
}

// A card capture moves once it ended, and only its nonsecret binding; a
// provider operation's payload and evidence hold only their writers' keys.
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
		"open":    {capture(func(c *models.CardCapture) { c.SecretCiphertext = "sealed-sdk-authorization" }, ""), false},
		"unknown": {capture(func(*models.CardCapture) {}, `,"api_key":"snd_private"`), false},
		"another": {capture(func(c *models.CardCapture) { c.CustomerID = uuid.New() }, ""), false},
	} {
		if err := inspectRow(methods, map[string]string{"customer_id": customer.String(), "capture": c.capture}); (err == nil) != c.ok {
			t.Errorf("%s capture: %v", name, err)
		}
	}

	operations := testPlan("provider_intents", "intent_type text", "payload jsonb", "result_evidence jsonb")
	for _, c := range []struct {
		row map[string]string
		ok  bool
	}{
		{map[string]string{"intent_type": "nmi_sale", "payload": `{"card": {"brand": "visa", "last4": "4242", "exp_month": 12, "exp_year": 2035}}`}, true},
		{map[string]string{"intent_type": "nmi_sale", "payload": `{"card": {"brand": "visa", "cvc": "123"}}`}, false},
		{map[string]string{"intent_type": "invoice_collection", "payload": `{"hyperswitch": {"account_id": "a", "api_key": "snd_private"}}`}, false},
		{map[string]string{"intent_type": "invoice_collection", "result_evidence": `{"qualified_receipt": {"nmi": {"transaction_id": "1", "raw": "x"}}}`}, false},
		{map[string]string{"intent_type": "nmi_refund", "payload": `{"original_payment_id": "01a236c1-2125-7548-9365-6da16ba0a9b9", "refund_reason": "duplicate"}`, "result_evidence": `{"provider_refund_id": "re_1"}`}, true},
		{map[string]string{"intent_type": "stripe_checkout", "payload": `{"original_payment_id": "01a236c1-2125-7548-9365-6da16ba0a9b9"}`}, false},
		{map[string]string{"intent_type": "stripe_checkout", "payload": `{}`, "result_evidence": `{"code": "x"}`}, true},
	} {
		if err := inspectRow(operations, c.row); (err == nil) != c.ok {
			t.Errorf("%v: %v", c.row, err)
		}
	}
}

// A restored subscription states its derived columns as its writers do,
// whatever the source held.
func TestRestoreLineDerivesSubscriptionColumns(t *testing.T) {
	subs := testPlan("subscriptions", "status text", "rail text", "collection_policy text")
	for _, c := range []struct{ status, rail, policy, want string }{
		{"unverified", "nmi", "nmi_schedule", "\tawaiting_provider\ttrue"},
		{"active", "stripe", "engine", "\t\\N\ttrue"},
		{"active", "ccbill", "ccbill_schedule", "\t\\N\tfalse"},
		{"active", "solana", "engine", "\t\\N\tfalse"},
	} {
		data := strings.Join([]string{testMerchant, c.status, c.rail, c.policy}, "\t")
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
