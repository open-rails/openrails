package merchantconfig

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// Levels apply in list order, each overriding only the terms it names; an
// empty window list clears the windows below it.
func TestPolicyLevelsApplyInListOrder(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	p, err := NormalizeBillingPolicy(&billing.BillingPolicy{PolicyCurrency: "USD",
		BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: n(0),
			BadSpendWindows: &[]billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: 1, Currency: "USD"}}},
		Levels: []billing.BillingPolicyLevel{
			{Tier: "tier-1", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: n(50), CollectionThresholdAmount: n(20)}},
			{Entitlement: "enterprise", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: n(100), BadSpendWindows: &[]billing.BudgetWindow{}}},
		}})
	require.NoError(t, err)

	base := p.For("", nil)
	require.EqualValues(t, 0, *base.OutstandingCapAmount)
	require.Len(t, base.BadSpendWindows, 1)

	both := p.For("tier-1", func(key string) bool { return key == "enterprise" })
	require.EqualValues(t, 100, *both.OutstandingCapAmount, "the later level wins")
	require.EqualValues(t, 20, *both.CollectionThresholdAmount, "tier-1's threshold survives")
	require.NotNil(t, both.BadSpendWindows)
	require.Empty(t, both.BadSpendWindows, "the empty list clears the base's")

	var none []billing.BudgetWindow
	deferring, err := NormalizeBillingPolicy(&billing.BillingPolicy{PolicyCurrency: "USD",
		BillingPolicyTerms: billing.BillingPolicyTerms{BadSpendWindows: &[]billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: 1, Currency: "USD"}}},
		Levels:             []billing.BillingPolicyLevel{{Entitlement: "enterprise", BillingPolicyTerms: billing.BillingPolicyTerms{BadSpendWindows: &none}}}})
	require.NoError(t, err)
	require.Len(t, deferring.For("", func(string) bool { return true }).BadSpendWindows, 1, "a nil list defers, as null does on the wire")

	_, err = NormalizeBillingPolicy(&billing.BillingPolicy{Levels: []billing.BillingPolicyLevel{{Tier: "t", Entitlement: "e"}}})
	require.ErrorContains(t, err, "names exactly one of tier and entitlement")
}
