//go:build integration

package critical_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

// A merchant document, a file or its Vault document, writes every amount in
// major units with its currency; its settings and the configuration API hold
// native units.
func TestMerchantAmounts(t *testing.T) {
	t.Run("OR-J04-S132/a-merchant-document-writes-its-amounts-in-major-units-with-their-currency", merchantDocumentAmounts)
	t.Run("OR-J06-S183/a-vault-merchant-document-keeps-its-amounts-written-and-refuses-the-integer-form", vaultMerchantAmounts)
}

// A currency's $20 credit line and a low-balance amount read as native
// units, each entry naming its currency through its amounts; the integer
// form is refused naming the written amount, and so are a separate currency
// and an entry's amounts in two currencies.
func merchantDocumentAmounts(t *testing.T) {
	m, _, err := embedded.ParseMerchantDocument([]byte(`slug: shop
display_name: Shop
usage_billing:
  billing_day: 1
  currencies: [{credit_limit: 20 USD, delinquency_grace_days: 3}]
balance_notices:
  low_amounts: [{amount: 2.5 USD}]
`))
	require.NoError(t, err)
	terms := m.UsageBilling.Currencies[0]
	require.Equal(t, decUSD(20_000_000), terms.CreditLimit)
	require.EqualValues(t, "USD", terms.Currency, "the terms name their currency through their credit line")
	require.Equal(t, ptr(3), terms.DelinquencyGraceDays)
	require.Equal(t, []billing.BalanceNoticeAmount{{Currency: "USD", Amount: decUSD(2_500_000)}}, m.BalanceNotices.LowAmounts)

	for document, refusal := range map[string]string{
		"slug: shop\ndisplay_name: Shop\nbalance_notices: {due_amounts: [{currency: USD, amount: \"5000000\"}]}\n":                             `balance_notices.due_amounts[0].amount "5000000" needs a currency: write "5 USD"`,
		"slug: shop\ndisplay_name: Shop\nusage_billing: {billing_day: 1, currencies: [{currency: USD, credit_limit: 20 USD}]}\n":               `usage_billing.currencies[0] takes its currency from its amounts`,
		"slug: shop\ndisplay_name: Shop\nusage_billing: {billing_day: 1, currencies: [{credit_limit: 20 USD, collection_threshold: 5 EUR}]}\n": `collection_threshold "5 EUR" is in EUR, but its credit_limit is in USD`,
	} {
		_, _, err := embedded.ParseMerchantDocument([]byte(document))
		require.ErrorContains(t, err, refusal, document)
	}
}

// A configuration edit in major-unit decimals, with its currencies, is kept
// in Vault written ("5 USD") with none beside the amounts, and reads back as
// decimals; over the API usage terms with no currency are refused. An operator's integer
// amount refuses the document, naming the written amount, while the served
// revision keeps serving.
func vaultMerchantAmounts(t *testing.T) {
	a, _ := newPSPWorld(t)
	terms := func(credit string, currency ...string) map[string]any {
		entry := map[string]any{"credit_limit": credit, "collection_threshold": "5"}
		for _, c := range currency {
			entry["currency"] = c
		}
		return map[string]any{"billing_day": 1, "currencies": []any{entry}}
	}
	status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{
		"balance_notices": map[string]any{"due_amounts": []any{map[string]any{"currency": "USD", "amount": "5"}}},
		"usage_billing":   terms("20", "USD"),
	})
	require.Equal(t, http.StatusOK, status, string(raw))

	held, err := a.deps.Vault.Logical().ReadWithContext(t.Context(), vaultDocPath(a, "data", "merchant"))
	require.NoError(t, err)
	doc := held.Data["data"].(map[string]any)
	due := doc["balance_notices"].(map[string]any)["due_amounts"].([]any)[0]
	require.Equal(t, map[string]any{"amount": "5 USD"}, due, "its currency is its amount's")
	usdTerms := func(doc map[string]any) map[string]any {
		return doc["usage_billing"].(map[string]any)["currencies"].([]any)[0].(map[string]any)
	}
	written := usdTerms(doc)
	require.Equal(t, "20 USD", written["credit_limit"])
	require.NotContains(t, written, "currency")
	state := merchantConfigState(t, a)
	require.Equal(t, "5", state["balance_notices"].(map[string]any)["due_amounts"].([]any)[0].(map[string]any)["amount"], "the API reads major-unit decimals")
	status, raw = a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{"usage_billing": terms("20")})
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	require.Contains(t, string(raw), "currency")

	// Edits come first: once a refused revision is newest, an edit not
	// naming it answers revision_mismatch before it is judged.
	editVaultDoc(t, a, "merchant", func(doc map[string]any) {
		usdTerms(doc)["credit_limit"] = "30000000"
	})
	eventuallyRefused(t, a, "merchant")
	var reason string
	for _, f := range incidentsOf(t, a.alphaRemote, incidents.ConfigInvalid, merchantdocs.RefusedDocument, "") {
		if f.Subject == merchantdocs.RefusedDocument+"merchant" && f.Action != nil {
			reason = *f.Action
		}
	}
	require.Contains(t, reason, `credit_limit "30000000" needs a currency: write "30 USD"`)
	require.Equal(t, "20", usdTerms(merchantConfigState(t, a))["credit_limit"], "the served revision keeps serving")
}
