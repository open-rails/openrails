package merchantconfig

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

// Levels apply in list order, each overriding only the terms it names.
func TestPolicyLevelsApplyInListOrder(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	p, err := NormalizeBillingPolicy(&billing.BillingPolicy{PolicyCurrency: "USD",
		BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: n(0)},
		Levels: []billing.BillingPolicyLevel{
			{Tier: "tier-1", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: n(50), CollectionThresholdAmount: n(20)}},
			{Entitlement: "enterprise", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: n(100)}},
		}})
	require.NoError(t, err)

	base := p.For("", nil)
	require.EqualValues(t, 0, *base.OutstandingCapAmount)

	both := p.For("tier-1", func(key string) bool { return key == "enterprise" })
	require.EqualValues(t, 100, *both.OutstandingCapAmount, "the later level wins")
	require.EqualValues(t, 20, *both.CollectionThresholdAmount, "tier-1's threshold survives")

	_, err = NormalizeBillingPolicy(&billing.BillingPolicy{Levels: []billing.BillingPolicyLevel{{Tier: "t", Entitlement: "e"}}})
	require.ErrorContains(t, err, "names exactly one of tier and entitlement")
}
