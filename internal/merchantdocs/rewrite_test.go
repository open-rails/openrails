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
		"balance_notices":{"due_amounts":[{"currency":"USD","amount":"5000000"}]}}`)
	out, changes, actions, err := RewriteDocument(native)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.Contains(t, changes, `balance_notices.due_amounts[0].amount: "5000000" -> "5 USD"`)
	require.JSONEq(t, `{"display_name":"Shop","stale_key":1,
		"balance_notices":{"due_amounts":[{"amount":"5 USD"}]}}`, string(out))

	again, changes, _, err := RewriteDocument(out)
	require.NoError(t, err)
	require.Empty(t, changes)
	require.Equal(t, out, again)

	_, _, _, err = RewriteDocument([]byte(`{"balance_notices":{"low_amounts":[{"amount":"5000000"}]}}`))
	require.ErrorContains(t, err, "an amount names its currency", "an amount whose currency the document never named needs the operator")
}

// usageTerms are the merchant's own terms an unset tier term fell to.
const usageTerms = `"arrears_grace_days":7,"usage_billing":{"billing_day":1,"currencies":[{"currency":"USD","credit_limit":"30000000","minimum_invoice_amount":"1000000","collection_threshold":"15000000","delinquency_floor":"2000000"}]}`

// The default binding's policy gives the billing policy's terms, a
// deferring threshold left out; a binding to a trust tier is refused, as a
// policy whose amounts named no currency is, each naming the fix; a policy
// bound to nothing is dropped and named for the operator.
func TestPolicyLevelsDeferRefuseAndDrop(t *testing.T) {
	out, _, actions, err := RewriteDocument([]byte(`{"billing_policies":[{"name":"starter","policy_currency":"USD","outstanding_cap_amount":"0","collection_threshold_amount":"5000000"}],
		"billing_policy_bindings":[{"policy":"starter"}]}`))
	require.NoError(t, err)
	require.Empty(t, actions)
	require.JSONEq(t, `{"billing_policy":{"collection_threshold_amount":"5 USD"}}`, string(out))

	_, _, _, err = RewriteDocument([]byte(`{"billing_policies":[{"name":"starter","policy_currency":"USD"},{"name":"gold","policy_currency":"USD","outstanding_cap_amount":"500000000"}],
		"billing_policy_bindings":[{"policy":"starter"},{"policy":"gold","tier":"gold"}]}`))
	require.ErrorContains(t, err, `billing_policy_bindings[1] binds trust tier "gold": OpenRails has no trust tiers`)

	_, _, _, err = RewriteDocument([]byte(`{"billing_policies":[{"name":"any","outstanding_cap_amount":"10000000"}],"billing_policy_bindings":[{"policy":"any"}]}`))
	require.ErrorContains(t, err, `billing policy "any" names no policy_currency: its amounts bound money in any currency`)

	out, _, actions, err = RewriteDocument([]byte(`{"billing_policies":[{"name":"starter","policy_currency":"USD","outstanding_cap_amount":"10000000"},{"name":"vip","policy_currency":"USD","outstanding_cap_amount":"90000000"}],
		"billing_policy_bindings":[{"policy":"starter"}]}`))
	require.NoError(t, err)
	require.Equal(t, []string{`billing_policies[1] "vip" is bound to nothing: customers assigned this policy lose it; grant them an entitlement level instead`}, actions)
	require.JSONEq(t, `{"billing_policy":{"outstanding_cap_amount":"10 USD"}}`, string(out))
}
