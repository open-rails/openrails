//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

// One billing policy: its terms apply to every customer, and each level a
// customer qualifies for, by trust tier or held entitlement, overrides the
// terms it names in list order. A customer's own credit limit wins.
func TestBillingPolicyLevels(t *testing.T) {
	t.Run("OR-J23-S97/a-billing-policys-base-terms-apply-to-a-new-customer", basePolicyTerms)
	t.Run("OR-J23-S98/each-trust-tier-level-raises-the-credit-line", tierLevels)
	t.Run("OR-J23-S99/an-entitlement-level-listed-after-a-tier-level-overrides-it", entitlementLevelAfterTier)
	t.Run("OR-J23-S100/a-customers-own-credit-limit-wins-over-the-policy", ownCreditLimitWins)
	t.Run("OR-J23-S102/a-customer-whose-entitlement-ends-falls-back-to-its-tier-level", entitlementEnds)
	t.Run("OR-J23-S103/a-level-overrides-only-the-terms-it-names", levelMergesFieldByField)
	t.Run("OR-J23-S127/a-document-naming-failed-usage-windows-is-refused-as-removed", failedUsageWindowsRemoved)
}

// levelsPolicy lends a new customer nothing, tier-1 $50 and tier-2 $500,
// and an enterprise customer $100,000 with 30 days' grace.
func levelsPolicy(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.TrustTiers = []billing.TrustTier{usdTier("tier-1", amount("5 USD"), 0), usdTier("tier-2", amount("50 USD"), 0)}
	m.BillingPolicy = &billing.BillingPolicy{PolicyCurrency: "USD", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: ptr(int64(0))},
		Levels: []billing.BillingPolicyLevel{
			{Tier: "tier-1", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: ptr(amount("50 USD")), CollectionThresholdAmount: ptr(amount("20 USD"))}},
			{Tier: "tier-2", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: ptr(amount("500 USD"))}},
			{Entitlement: "enterprise", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: ptr(amount("100000 USD")), DelinquencyGraceDays: ptr(30)}},
		}}
	setCfgMerchant(&w.cfg, "alpha", m)
}

// creditLine is the customer's credit line in its gate view.
func creditLine(t *testing.T, c *openrails.Client, customer billing.CustomerID) int64 {
	t.Helper()
	return syncUsage(t, c, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(customer)}}).AllowanceSets[0].CreditLine
}

// atTier assigns the customer tier in USD.
func atTier(t *testing.T, c *openrails.Client, customer billing.CustomerID, tier string) {
	t.Helper()
	_, err := c.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{TrustLevels: []billing.TrustLevel{{Currency: "USD", TrustLevel: tier}}})
	require.NoError(t, err)
}

// holdEntitlement gives the customer a product granting key, for ten years.
func holdEntitlement(t *testing.T, c *openrails.Client, customer billing.CustomerID, key string) {
	t.Helper()
	holdEntitlementFor(t, c, customer, key, 24*3650)
}

// holdEntitlementFor gives the customer a product granting key, for hours.
func holdEntitlementFor(t *testing.T, c *openrails.Client, customer billing.CustomerID, key string, hours int) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), c, "CreateProduct", billing.CreateProductParams{Key: "holds-" + key, DisplayName: key, Entitlements: []string{key}})
	require.NoError(t, err)
	_, err = c.Access().Grant(t.Context(), "holds-"+key, []billing.CreateProductAccessParams{{CustomerID: customer, ProductID: product.ID, Hours: ptr(hours), Reason: billing.GrantReasonComp}})
	require.NoError(t, err)
}

// The merchant's usage terms lend $30, but the policy's base cap of zero
// lends a customer no tier or entitlement lifts nothing. A document naming
// the removed keys is refused, naming what replaced them.
func basePolicyTerms(t *testing.T) {
	a, _, customer := usageBillingWorld(t, true, levelsPolicy)
	require.Zero(t, creditLine(t, a.alpha, customer), "the base cap, not the usage terms' $30")

	for _, key := range []string{"billing_policies: [{name: starter}]", "billing_policy_bindings: [{policy: starter}]"} {
		_, _, err := openrails.ParseMerchantDocument([]byte("slug: shop\ndisplay_name: Shop\n" + key + "\n"))
		require.ErrorContains(t, err, "removed: ", key)
	}

	// In Vault too: the document is refused, the previous revision serving.
	v, _ := newPSPWorld(t)
	servedMerchantDoc(t, v)
	editVaultDoc(t, v, "merchant", func(doc map[string]any) {
		doc["billing_policies"] = []any{map[string]any{"name": "starter"}}
	})
	eventuallyRefused(t, v, "merchant")
	var reason string
	for _, f := range incidentsOf(t, v.alphaRemote, incidents.ConfigInvalid, merchantdocs.RefusedDocument, "") {
		if f.Subject == merchantdocs.RefusedDocument+"merchant" && f.Action != nil {
			reason = *f.Action
		}
	}
	require.Contains(t, reason, "billing_policies: removed: one billing_policy replaces them")
}

// Failed usage's grace windows and delegated invokers' cutoffs are gone: a
// document naming them, at the root or in a level, is refused rather than
// loaded without the abuse limits it declares.
func failedUsageWindowsRemoved(t *testing.T) {
	for _, key := range []string{
		"billing_policy: {bad_spend_windows: [{key: hour, window_seconds: 3600, limit: 1 USD}]}",
		"billing_policy: {levels: [{tier: t, bad_spend_windows: []}]}",
		"delegated_invoker_wasted_spend_limits: [{key: burst, window_seconds: 900, limit: 5 USD}]",
	} {
		_, _, err := openrails.ParseMerchantDocument([]byte("slug: shop\ndisplay_name: Shop\n" + key + "\n"))
		require.ErrorContains(t, err, "removed: OpenRails no longer bills failed usage", key)
	}

	// In Vault too: the document is refused, the previous revision serving.
	v, _ := newPSPWorld(t)
	servedMerchantDoc(t, v)
	editVaultDoc(t, v, "merchant", func(doc map[string]any) {
		doc["billing_policy"] = map[string]any{"bad_spend_windows": []any{map[string]any{"key": "hour", "window_seconds": 3600, "limit": "1 USD"}}}
	})
	eventuallyRefused(t, v, "merchant")
	var reason string
	for _, f := range incidentsOf(t, v.alphaRemote, incidents.ConfigInvalid, merchantdocs.RefusedDocument, "") {
		if f.Subject == merchantdocs.RefusedDocument+"merchant" && f.Action != nil {
			reason = *f.Action
		}
	}
	require.Contains(t, reason, "billing_policy.bad_spend_windows: removed: OpenRails no longer bills failed usage")
}

// tier-1's level lends $50 and tier-2's, listed after, $500.
func tierLevels(t *testing.T) {
	a, _, customer := usageBillingWorld(t, true, levelsPolicy)
	atTier(t, a.alpha, customer, "tier-1")
	require.EqualValues(t, 50_000_000, creditLine(t, a.alpha, customer))
	atTier(t, a.alpha, customer, "tier-2")
	require.EqualValues(t, 500_000_000, creditLine(t, a.alpha, customer))
}

// A tier-1 customer is lent $50 until it holds enterprise, whose level is
// listed after tier-1's and lends $100,000.
func entitlementLevelAfterTier(t *testing.T) {
	a, _, customer := usageBillingWorld(t, true, levelsPolicy)
	atTier(t, a.alpha, customer, "tier-1")
	require.EqualValues(t, 50_000_000, creditLine(t, a.alpha, customer))
	holdEntitlement(t, a.alpha, customer, "enterprise")
	require.EqualValues(t, 100_000_000_000, creditLine(t, a.alpha, customer), "the later level wins")
}

// Staff lend an enterprise customer $7: its own limit wins over every level.
func ownCreditLimitWins(t *testing.T) {
	a, _, customer := usageBillingWorld(t, true, levelsPolicy)
	holdEntitlement(t, a.alpha, customer, "enterprise")
	_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{CreditLimits: []billing.CreditLimit{{Currency: catalog.Currency("USD"), Amount: amount("7 USD")}}})
	require.NoError(t, err)
	require.EqualValues(t, 7_000_000, creditLine(t, a.alpha, customer))
}

// A tier-1 customer lent $100,000 while it holds enterprise for an hour is
// lent tier-1's $50 once the hour has passed.
func entitlementEnds(t *testing.T) {
	a, _, customer := usageBillingWorld(t, true, levelsPolicy)
	atTier(t, a.alpha, customer, "tier-1")
	holdEntitlementFor(t, a.alpha, customer, "enterprise", 1)
	require.EqualValues(t, 100_000_000_000, creditLine(t, a.alpha, customer))
	a.clock.Advance(2 * time.Hour)
	require.EqualValues(t, 50_000_000, creditLine(t, a.alpha, customer), "back to tier-1's level")
}

// The enterprise level names a cap and grace, not a threshold: a tier-1
// customer holding it keeps tier-1's $20 threshold, which collects $30 of
// usage far below its $100,000 cap.
func levelMergesFieldByField(t *testing.T) {
	a, _, customer := usageBillingWorld(t, false, levelsPolicy)
	atTier(t, a.alpha, customer, "tier-1")
	holdEntitlement(t, a.alpha, customer, "enterprise")
	require.EqualValues(t, 100_000_000_000, creditLine(t, a.alpha, customer), "enterprise's cap")
	oneUsage(t, a.alpha, usageInput(customer, "merged-work", 3))
	a.clock.Advance(time.Second)
	fleet := startFleet(t, a.world)
	runUsageDue(t, fleet)
	eventually(t, func() bool {
		rows, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
	}, 15*time.Second, 20*time.Millisecond, "tier-1's threshold collects")
	require.EqualValues(t, 30_000_000, oneUsageInvoice(t, a, customer).Total)
}
