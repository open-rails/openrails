//go:build integration

package critical_test

import (
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

// A merchant document, a file or its Vault document, writes every amount in
// major units with its currency; its settings and the configuration API hold
// native units.
func TestMerchantAmounts(t *testing.T) {
	t.Run("OR-J04-S132/a-merchant-document-writes-its-amounts-in-major-units-with-their-currency", merchantDocumentAmounts)
	t.Run("OR-J06-S183/a-vault-merchant-document-keeps-its-amounts-written-and-refuses-the-integer-form", vaultMerchantAmounts)
	t.Run("OR-J06-S184/the-one-off-rewrite-writes-an-earlier-builds-native-amounts-once", rewriteNativeAmounts)
}

// Usage billing terms and low-balance amounts read as native units, each
// entry naming its currency through its amounts; the integer form is refused
// naming the written amount, and so are a separate currency and amounts in
// two currencies on one entry.
func merchantDocumentAmounts(t *testing.T) {
	m, _, err := openrails.ParseMerchantDocument([]byte(`slug: shop
display_name: Shop
usage_billing:
  billing_day: 13
  currencies:
    - {credit_limit: 20 USD, minimum_invoice_amount: 1 USD, delinquency_grace_days: 14}
balance_notices:
  low_amounts: [{amount: 2.5 USD}]
`))
	require.NoError(t, err)
	require.NotNil(t, m.UsageBilling)
	require.Len(t, m.UsageBilling.Currencies, 1)
	cur := m.UsageBilling.Currencies[0]
	require.EqualValues(t, 20_000_000, cur.CreditLimit)
	require.EqualValues(t, "USD", cur.Currency, "the currency entry names its currency through its amounts")
	require.Equal(t, []billing.BalanceNoticeAmount{{Currency: "USD", Amount: 2_500_000}}, m.BalanceNotices.LowAmounts)

	for document, refusal := range map[string]string{
		"slug: shop\ndisplay_name: Shop\nbalance_notices: {due_amounts: [{currency: USD, amount: \"5000000\"}]}\n":                              `balance_notices.due_amounts[0].amount "5000000" needs a currency: write "5 USD"`,
		"slug: shop\ndisplay_name: Shop\nusage_billing: {billing_day: 13, currencies: [{currency: USD, credit_limit: 20 USD}]}\n":                `usage_billing.currencies[0] takes its currency from its amounts: write credit_limit: "20 USD", with no separate currency`,
		"slug: shop\ndisplay_name: Shop\nusage_billing: {billing_day: 13, currencies: [{credit_limit: 20 USD, collection_threshold: 5 EUR}]}\n": `collection_threshold "5 EUR" is in EUR, but its credit_limit is in USD`,
	} {
		_, _, err := openrails.ParseMerchantDocument([]byte(document))
		require.ErrorContains(t, err, refusal, document)
	}
}

// A configuration edit in native units, with its currencies, is kept in Vault
// written ("5 USD") with none beside the amounts, and reads back native; over
// the API a currency entry with no currency is refused. An operator's integer
// amount refuses the document, naming the written amount, while the served
// revision keeps serving.
func vaultMerchantAmounts(t *testing.T) {
	a, _ := newPSPWorld(t)
	status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
		"balance_notices": map[string]any{"due_amounts": []any{map[string]any{"currency": "USD", "amount": "5000000"}}},
		"usage_billing": map[string]any{
			"billing_day": 13,
			"currencies": []any{map[string]any{
				"currency":               "USD",
				"credit_limit":           "20000000",
				"minimum_invoice_amount": "1000000",
				"collection_threshold":   "5000000",
			}},
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))

	held, err := a.deps.Vault.Logical().ReadWithContext(t.Context(), vaultDocPath(a, "data", "merchant"))
	require.NoError(t, err)
	doc := held.Data["data"].(map[string]any)
	due := doc["balance_notices"].(map[string]any)["due_amounts"].([]any)[0]
	require.Equal(t, map[string]any{"amount": "5 USD"}, due, "its currency is its amount's")
	cur := doc["usage_billing"].(map[string]any)["currencies"].([]any)[0].(map[string]any)
	require.Equal(t, "20 USD", cur["credit_limit"])
	require.NotContains(t, cur, "currency")
	state := merchantConfigState(t, a)
	require.Equal(t, "5000000", state["balance_notices"].(map[string]any)["due_amounts"].([]any)[0].(map[string]any)["amount"], "the API reads native units")
	status, raw = a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
		"usage_billing": map[string]any{
			"billing_day": 13,
			"currencies":  []any{map[string]any{"credit_limit": "20000000", "minimum_invoice_amount": "1000000"}},
		},
	})
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	require.Contains(t, string(raw), "currency")

	// Edits come first: once a refused revision is newest, an edit not
	// naming it answers revision_mismatch before it is judged.
	editVaultDoc(t, a, "merchant", func(doc map[string]any) {
		doc["usage_billing"].(map[string]any)["currencies"].([]any)[0].(map[string]any)["credit_limit"] = "30000000"
	})
	eventuallyRefused(t, a, "merchant")
	var reason string
	for _, f := range incidentsOf(t, a.alphaRemote, incidents.ConfigInvalid, merchantdocs.RefusedDocument, "") {
		if f.Subject == merchantdocs.RefusedDocument+"merchant" && f.Action != nil {
			reason = *f.Action
		}
	}
	require.Contains(t, reason, `credit_limit "30000000" needs a currency: write "30 USD"`)
	require.Equal(t, "20000000", merchantConfigState(t, a)["usage_billing"].(map[string]any)["currencies"].([]any)[0].(map[string]any)["credit_limit"], "the served revision keeps serving")
}

// An earlier build's Vault document, a usage billing amount native beside its
// currency, is refused. While it holds a spend window whose currency it
// never named, the plan lists it as not rewritable and writes nothing. Once
// the operator names it, the plan prints what changes and writes nothing; a
// document edited after the plan read it is not written; a fresh plan
// applied writes it once, the merchant serves it, and run again it changes
// nothing.
func rewriteNativeAmounts(t *testing.T) {
	a, _ := newPSPWorld(t)
	ctx := t.Context()
	// The edit makes OpenRails' document an earlier build's.
	servedMerchantDoc(t, a)
	editVaultDoc(t, a, "merchant", func(doc map[string]any) {
		doc["balance_notices"] = map[string]any{
			"due_amounts": []any{map[string]any{"currency": "USD", "amount": "5000000"}},
			"low_amounts": []any{map[string]any{"amount": "5000000"}},
		}
	})
	eventuallyRefused(t, a, "merchant")
	source, err := merchantdocs.NewVaultSource(slog.Default(), vault.NewKVv2Adapter(a.deps.Vault, a.cfg.Vault.KVMount), "")
	require.NoError(t, err)
	alpha := a.alpha.MerchantID().UUID().String()

	stuck, err := source.PlanMerchantRewrites(ctx)
	require.NoError(t, err)
	require.Len(t, stuck, 1)
	require.Equal(t, alpha, stuck[0].Merchant)
	require.ErrorContains(t, stuck[0].Err, "an amount names its currency", "listed for the operator")
	applied, err := source.ApplyMerchantRewrites(ctx, stuck)
	require.NoError(t, err)
	require.Zero(t, applied[0].Revision, "what cannot be rewritten is not written")

	editVaultDoc(t, a, "merchant", func(doc map[string]any) {
		doc["balance_notices"] = map[string]any{
			"due_amounts": []any{map[string]any{"currency": "USD", "amount": "5000000"}},
			"low_amounts": []any{map[string]any{"amount": "5000000", "currency": "USD"}},
		}
	})
	native := vaultVersion(t, a, "merchant")
	plan, err := source.PlanMerchantRewrites(ctx)
	require.NoError(t, err)
	require.Len(t, plan, 1)
	require.NoError(t, plan[0].Err)
	require.Contains(t, plan[0].Changes, `balance_notices.due_amounts[0].amount: "5000000" -> "5 USD"`)
	require.Zero(t, plan[0].Revision, "a plan writes nothing")
	require.Equal(t, native, vaultVersion(t, a, "merchant"))

	// The operator edits the document after the plan read it.
	editVaultDoc(t, a, "merchant", func(doc map[string]any) { doc["display_name"] = "Alpha, edited" })
	moved, err := source.ApplyMerchantRewrites(ctx, plan)
	require.NoError(t, err)
	require.ErrorContains(t, moved[0].Err, "the document changed after it was read")
	require.Zero(t, moved[0].Revision)
	edited := vaultVersion(t, a, "merchant")
	require.Equal(t, native+1, edited, "check-and-set wrote nothing over the edit")

	plan, err = source.PlanMerchantRewrites(ctx)
	require.NoError(t, err)
	applied, err = source.ApplyMerchantRewrites(ctx, plan)
	require.NoError(t, err)
	require.Len(t, applied, 1)
	require.Equal(t, edited+1, applied[0].Revision)
	announceReload(t, a)
	eventuallyRefused(t, a)
	state := merchantConfigState(t, a)
	require.Equal(t, "Alpha, edited", state["display_name"], "the operator's edit is kept")
	due := state["balance_notices"].(map[string]any)["due_amounts"].([]any)[0].(map[string]any)
	require.Equal(t, "5000000", due["amount"])

	again, err := source.PlanMerchantRewrites(ctx)
	require.NoError(t, err)
	require.Empty(t, again, "run again, it changes nothing")
	require.Equal(t, edited+1, vaultVersion(t, a, "merchant"))
}
