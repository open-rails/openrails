package merchantdocs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A merchant document an earlier build stored with native amounts is
// rewritten to the written form, its other fields as they were; rewriting
// it again changes nothing.
func TestRewriteAmounts(t *testing.T) {
	native := []byte(`{"display_name":"Shop","stale_key":1,
		"trust_tiers":[{"name":"builder","requirements":[{"currency":"USD","net_paid_amount":"5000000"},{"currency":"EUR","days_since_first_payment":7}]}],
		"billing_policies":[{"name":"starter","policy_currency":"USD","outstanding_cap_amount":"10000000"},{"name":"team","policy_currency":"USD","outstanding_cap_amount":"20000000","delinquency_grace_days":30}],
		"billing_policy_bindings":[{"policy":"starter"},{"policy":"team","tier":"builder"}]}`)
	out, changes, err := RewriteAmounts(native)
	require.NoError(t, err)
	require.Contains(t, changes, `trust_tiers[0].requirements[0].net_paid_amount: "5000000" -> "5 USD"`)
	require.Contains(t, changes, `trust_tiers[0].requirements[1].net_paid_amount: (none) -> "0 EUR"`)
	require.Contains(t, changes, `billing_policy.levels[0].outstanding_cap_amount: (none) -> "20 USD"`)
	require.JSONEq(t, `{"display_name":"Shop","stale_key":1,
		"trust_tiers":[{"name":"builder","requirements":[{"net_paid_amount":"5 USD"},{"net_paid_amount":"0 EUR","days_since_first_payment":7}]}],
		"billing_policy":{"outstanding_cap_amount":"10 USD","levels":[{"tier":"builder","outstanding_cap_amount":"20 USD","delinquency_grace_days":30}]}}`, string(out))

	again, changes, err := RewriteAmounts(out)
	require.NoError(t, err)
	require.Empty(t, changes)
	require.Equal(t, out, again)

	_, _, err = RewriteAmounts([]byte(`{"delegated_invoker_wasted_spend_limits":[{"key":"day","window_seconds":86400,"limit":"5000000"}]}`))
	require.ErrorContains(t, err, "an amount names its currency", "an amount whose currency the document never named needs the operator")
}
