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

// A trust tier's 5 USD, a policy's 20 USD cap and its window's 1 EUR limit
// read as native units, each entry naming its currency through its amounts;
// the integer form is refused naming the written amount, and so are a
// separate currency and a policy's amounts in two currencies.
func merchantDocumentAmounts(t *testing.T) {
	m, _, err := openrails.ParseMerchantDocument([]byte(`slug: shop
display_name: Shop
billing_policy:
  outstanding_cap_amount: 20 USD
  bad_spend_windows: [{key: hourly, window_seconds: 3600, limit: 1 EUR}]
trust_tiers:
  - name: builder
    requirements: [{net_paid_amount: 5 USD}]
balance_notices:
  low_amounts: [{amount: 2.5 USD}]
`))
	require.NoError(t, err)
	policy := m.BillingPolicy
	require.EqualValues(t, 20_000_000, *policy.OutstandingCapAmount)
	require.EqualValues(t, "USD", policy.PolicyCurrency, "the policy names its currency through its cap")
	require.Equal(t, []billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: 1_000_000, Currency: "EUR"}}, *policy.BadSpendWindows)
	require.EqualValues(t, 5_000_000, m.TrustTiers[0].Requirements[0].NetPaidAmount)
	require.EqualValues(t, "USD", m.TrustTiers[0].Requirements[0].Currency)
	require.Equal(t, []billing.BalanceNoticeAmount{{Currency: "USD", Amount: 2_500_000}}, m.BalanceNotices.LowAmounts)

	for document, refusal := range map[string]string{
		"slug: shop\ndisplay_name: Shop\ntrust_tiers: [{name: builder, requirements: [{currency: USD, net_paid_amount: \"5000000\"}]}]\n": `trust_tiers[0].requirements[0].net_paid_amount "5000000" needs a currency: write "5 USD"`,
		"slug: shop\ndisplay_name: Shop\nbilling_policy: {policy_currency: USD, outstanding_cap_amount: 20 USD}\n":                        `billing_policy takes its currency from its amounts: write outstanding_cap_amount: "20 USD", with no separate policy_currency`,
		"slug: shop\ndisplay_name: Shop\nbilling_policy: {outstanding_cap_amount: 20 USD, collection_threshold_amount: 5 EUR}\n":          `collection_threshold_amount "5 EUR" is in EUR, but its outstanding_cap_amount is in USD`,
	} {
		_, _, err := openrails.ParseMerchantDocument([]byte(document))
		require.ErrorContains(t, err, refusal, document)
	}
}

// A configuration edit in native units, with its currencies, is kept in Vault
// written ("5 USD") with none beside the amounts, and reads back native; over
// the API a policy with a cap and no currency is refused. An operator's
// integer amount refuses the document, naming the written amount, while the
// served revision keeps serving.
func vaultMerchantAmounts(t *testing.T) {
	a, _ := newPSPWorld(t)
	status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
		"trust_tiers":    []any{map[string]any{"name": "builder", "requirements": []any{map[string]any{"currency": "USD", "net_paid_amount": "5000000"}}}},
		"billing_policy": map[string]any{"policy_currency": "USD", "outstanding_cap_amount": "20000000", "collection_threshold_amount": "5000000"},
	})
	require.Equal(t, http.StatusOK, status, string(raw))

	held, err := a.deps.Vault.Logical().ReadWithContext(t.Context(), vaultDocPath(a, "data", "merchant"))
	require.NoError(t, err)
	doc := held.Data["data"].(map[string]any)
	tier := doc["trust_tiers"].([]any)[0].(map[string]any)
	require.Equal(t, map[string]any{"net_paid_amount": "5 USD"}, tier["requirements"].([]any)[0], "its currency is its amount's")
	policy := doc["billing_policy"].(map[string]any)
	require.Equal(t, "20 USD", policy["outstanding_cap_amount"])
	require.NotContains(t, policy, "policy_currency")
	state := merchantConfigState(t, a)
	require.Equal(t, "5000000", state["trust_tiers"].([]any)[0].(map[string]any)["requirements"].([]any)[0].(map[string]any)["net_paid_amount"], "the API reads native units")
	status, raw = a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
		"billing_policy": map[string]any{"outstanding_cap_amount": "20000000"},
	})
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	require.Contains(t, string(raw), "policy_currency")

	// Edits come first: once a refused revision is newest, an edit not
	// naming it answers revision_mismatch before it is judged.
	editVaultDoc(t, a, "merchant", func(doc map[string]any) {
		doc["billing_policy"].(map[string]any)["outstanding_cap_amount"] = "30000000"
	})
	eventuallyRefused(t, a, "merchant")
	var reason string
	for _, f := range incidentsOf(t, a.alphaRemote, incidents.ConfigInvalid, merchantdocs.RefusedDocument, "") {
		if f.Subject == merchantdocs.RefusedDocument+"merchant" && f.Action != nil {
			reason = *f.Action
		}
	}
	require.Contains(t, reason, `outstanding_cap_amount "30000000" needs a currency: write "30 USD"`)
	require.Equal(t, "20000000", merchantConfigState(t, a)["billing_policy"].(map[string]any)["outstanding_cap_amount"], "the served revision keeps serving")
}

// An earlier build's Vault document, a trust tier's amount native beside its
// currency, is refused. While it holds a spend window whose currency it
// never named, the plan lists it as not rewritable and writes nothing. Once
// the operator names it, the plan prints what changes and writes nothing; a
// document edited after the plan read it is not written; a fresh plan
// applied writes it once, the merchant serves it, and run again it changes
// nothing.
func rewriteNativeAmounts(t *testing.T) {
	a, _ := newPSPWorld(t)
	ctx := t.Context()
	// OpenRails writes alpha's document; the edit makes it an earlier build's.
	status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{"display_name": "Alpha"})
	require.Equal(t, http.StatusOK, status, string(raw))
	window := map[string]any{"key": "day", "window_seconds": 86400, "limit": "5000000"}
	editVaultDoc(t, a, "merchant", func(doc map[string]any) {
		doc["trust_tiers"] = []any{map[string]any{"name": "builder", "requirements": []any{map[string]any{"currency": "USD", "net_paid_amount": "5000000"}}}}
		doc["delegated_invoker_wasted_spend_limits"] = []any{window}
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
		doc["delegated_invoker_wasted_spend_limits"] = []any{map[string]any{"key": "day", "window_seconds": 86400, "limit": "5000000", "currency": "USD"}}
	})
	native := vaultVersion(t, a, "merchant")
	plan, err := source.PlanMerchantRewrites(ctx)
	require.NoError(t, err)
	require.Len(t, plan, 1)
	require.NoError(t, plan[0].Err)
	require.Contains(t, plan[0].Changes, `trust_tiers[0].requirements[0].net_paid_amount: "5000000" -> "5 USD"`)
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
	tier := state["trust_tiers"].([]any)[0].(map[string]any)
	require.Equal(t, "5000000", tier["requirements"].([]any)[0].(map[string]any)["net_paid_amount"])

	again, err := source.PlanMerchantRewrites(ctx)
	require.NoError(t, err)
	require.Empty(t, again, "run again, it changes nothing")
	require.Equal(t, edited+1, vaultVersion(t, a, "merchant"))
}
