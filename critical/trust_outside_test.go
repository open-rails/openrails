//go:build integration

package critical_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

// Trust lives outside OpenRails: it earns no tier from what a customer paid.
// A trust system reads what customers paid and sets their own limits.
func TestTrustOutside(t *testing.T) {
	t.Run("OR-J23-S144/a-document-naming-trust-tiers-is-refused-as-removed", trustTiersRemoved)
	t.Run("OR-J23-S145/a-customers-payment-summary-is-what-it-paid-net-of-refunds-and-chargebacks", paymentSummaries)
}

// Trust tiers are gone: a merchant document or catalog naming them is
// refused rather than loaded without the limits it declares.
func trustTiersRemoved(t *testing.T) {
	for _, key := range []string{
		"trust_tiers: [{name: builder, requirements: [{net_paid_amount: 5 USD}]}]",
		"billing_policy: {levels: [{tier: builder, outstanding_cap_amount: 5 USD}]}",
	} {
		_, _, err := openrails.ParseMerchantDocument([]byte("slug: shop\ndisplay_name: Shop\n" + key + "\n"))
		require.ErrorContains(t, err, "removed: OpenRails has no trust tiers", key)
	}
	for _, document := range []string{
		"schema_version: 1\ntier_entitlements: {builder: [perks]}\n",
		"schema_version: 1\nmeters:\n  calls: {event_type: call, aggregation: count}\nallowances:\n  calls: {meter: calls, amount: \"1\", levels: [{tier: builder, amount: \"9\"}]}\n",
	} {
		_, err := catalog.ParseApplicationYAML([]byte(document))
		require.ErrorContains(t, err, "trust tiers are gone", document)
	}

	a, _ := newPSPWorld(t)
	status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(`{"schema_version": 1, "tier_entitlements": {"builder": ["perks"]}}`))
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	require.Contains(t, string(raw), "trust tiers are gone")
	status, raw = a.request(t, http.MethodPatch, "/v1/admin/customers/"+uuid.NewString(), a.alphaKey.Secret, map[string]any{"trust_levels": []any{map[string]any{"currency": "USD", "trust_level": "builder"}}})
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	require.Contains(t, string(raw), "trust_levels")

	// In Vault too: the document is refused, the previous revision serving.
	servedMerchantDoc(t, a)
	editVaultDoc(t, a, "merchant", func(doc map[string]any) {
		doc["trust_tiers"] = []any{map[string]any{"name": "builder", "requirements": []any{map[string]any{"net_paid_amount": "5 USD"}}}}
	})
	eventuallyRefused(t, a, "merchant")
	var reason string
	for _, f := range incidentsOf(t, a.alphaRemote, incidents.ConfigInvalid, merchantdocs.RefusedDocument, "") {
		if f.Subject == merchantdocs.RefusedDocument+"merchant" && f.Action != nil {
			reason = *f.Action
		}
	}
	require.Contains(t, reason, "trust_tiers: removed: OpenRails has no trust tiers")

	// The rewrite tool lists an earlier build's policy bound to a trust tier
	// as one it cannot rewrite, rather than writing a level the merchant
	// would refuse.
	editVaultDoc(t, a, "merchant", func(doc map[string]any) {
		delete(doc, "trust_tiers")
		doc["billing_policies"] = []any{map[string]any{"name": "gold", "policy_currency": "USD", "outstanding_cap_amount": "500000000"}}
		doc["billing_policy_bindings"] = []any{map[string]any{"policy": "gold", "tier": "gold"}}
	})
	source, err := merchantdocs.NewVaultSource(slog.Default(), vault.NewKVv2Adapter(a.deps.Vault, a.cfg.Vault.KVMount), "")
	require.NoError(t, err)
	plan, err := source.PlanMerchantRewrites(t.Context())
	require.NoError(t, err)
	require.Len(t, plan, 1)
	require.ErrorContains(t, plan[0].Err, `binds trust tier "gold": OpenRails has no trust tiers`)
}

// Alice pays $10 twice and Bob $10 twice; one of Alice's is charged back
// and one of Bob's refunded. Each has paid $10 net since its first payment;
// a customer who never paid has no summary.
func paymentSummaries(t *testing.T) {
	s := newSales(t)
	alice, bob := billing.CustomerID(uuid.MustParse(s.a.alice.ID)), billing.CustomerID(uuid.MustParse(s.a.bob.ID))
	summary := func(customer billing.CustomerID) []billing.CustomerPaymentSummary {
		t.Helper()
		c, err := s.a.alpha.Customers().Get(t.Context(), customer)
		require.NoError(t, err)
		return c.PaymentSummaries
	}
	requirePaid := func(customer billing.CustomerID, net int64, first billing.Payment) {
		t.Helper()
		got := summary(customer)
		require.Len(t, got, 1)
		require.Equal(t, catalog.Currency("USD"), got[0].Currency)
		require.EqualValues(t, net, got[0].NetPaidAmount)
		require.NotNil(t, got[0].FirstPaidAt)
		sameInstant(t, first.CreatedAt, *got[0].FirstPaidAt, "the first settled payment")
	}

	first := s.buy(t, "summary-alice-1")
	charged := s.buy(t, "summary-alice-2")
	bobFirst := s.buyAs(t, s.a.bobToken, "summary-bob-1")
	refunded := s.buyAs(t, s.a.bobToken, "summary-bob-2")
	requirePaid(alice, amount("20 USD"), first)
	requirePaid(bob, amount("20 USD"), bobFirst)

	s.chargeback(t, charged.ID, "dp_summary")
	requirePaid(alice, amount("10 USD"), first)
	_, err := s.a.alpha.Payments().Refund(t.Context(), "summary-refund", refunded.ID, billing.RefundPaymentParams{Full: true, RefundReason: billing.RefundRequestedByCustomer})
	require.NoError(t, err)
	requirePaid(bob, amount("10 USD"), bobFirst)

	never := billing.CustomerID(uuid.New())
	require.NoError(t, s.a.alpha.Customers().Ensure(t.Context(), []billing.CustomerID{never}))
	require.Empty(t, summary(never))
}
