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
		"trust_tiers":[{"name":"builder","requirements":[{"currency":"USD","net_paid_amount":"5000000"},{"currency":"EUR","days_since_first_payment":7}]}]}`)
	out, changes, actions, err := RewriteDocument(native)
	require.NoError(t, err)
	require.Empty(t, actions)
	require.Contains(t, changes, `trust_tiers[0].requirements[0].net_paid_amount: "5000000" -> "5 USD"`)
	require.Contains(t, changes, `trust_tiers[0].requirements[1].net_paid_amount: (none) -> "0 EUR"`)
	require.JSONEq(t, `{"display_name":"Shop","stale_key":1,
		"trust_tiers":[{"name":"builder","requirements":[{"net_paid_amount":"5 USD"},{"net_paid_amount":"0 EUR","days_since_first_payment":7}]}]}`, string(out))

	again, changes, _, err := RewriteDocument(out)
	require.NoError(t, err)
	require.Empty(t, changes)
	require.Equal(t, out, again)

	_, _, _, err = RewriteDocument([]byte(`{"delegated_invoker_wasted_spend_limits":[{"key":"day","window_seconds":86400,"limit":"5000000"}]}`))
	require.ErrorContains(t, err, "an amount names its currency", "an amount whose currency the document never named needs the operator")
}

// usageTerms are the merchant's own terms an unset tier term fell to.
const usageTerms = `"arrears_grace_days":7,"usage_billing":{"billing_day":1,"currencies":[{"currency":"USD","credit_limit":"30000000","minimum_invoice_amount":"1000000","collection_threshold":"15000000","delinquency_floor":"2000000"}]}`

// A tier's policy replaced the default's whole: each level states every term
// the default sets at the value its tier had, its own else the merchant's. A
// value copied from the merchant's terms is named for the operator, since the
// level holds it fixed; a threshold of zero still defers to them.
func TestPolicyLevelsKeepEachTiersTerms(t *testing.T) {
	native := []byte(`{` + usageTerms + `,
		"billing_policies":[
			{"name":"starter","policy_currency":"USD","outstanding_cap_amount":"10000000","collection_threshold_amount":"5000000","delinquency_grace_days":0,"delinquency_amount_floor":"0",
			 "bad_spend_windows":[{"key":"hourly","window_seconds":3600,"limit":"1000000","currency":"USD"}]},
			{"name":"gold","policy_currency":"USD","outstanding_cap_amount":"500000000"},
			{"name":"silver","policy_currency":"USD","outstanding_cap_amount":"0","delinquency_grace_days":3}],
		"billing_policy_bindings":[{"policy":"starter"},{"policy":"gold","tier":"gold"},{"policy":"silver","tier":"silver"}]}`)
	out, _, actions, err := RewriteDocument(native)
	require.NoError(t, err)
	require.Equal(t, []string{
		`tier "gold": delinquency_grace_days is the merchant's value now (7), written into its level: it no longer follows edits to the merchant's terms`,
		`tier "gold": delinquency_amount_floor is the merchant's value now (2 USD), written into its level: it no longer follows edits to the merchant's terms`,
		`tier "silver": outstanding_cap_amount is the merchant's value now (30 USD), written into its level: it no longer follows edits to the merchant's terms`,
		`tier "silver": delinquency_amount_floor is the merchant's value now (2 USD), written into its level: it no longer follows edits to the merchant's terms`,
	}, actions)
	require.JSONEq(t, `{"arrears_grace_days":7,"usage_billing":{"billing_day":1,"currencies":[{"credit_limit":"30 USD","minimum_invoice_amount":"1 USD","collection_threshold":"15 USD","delinquency_floor":"2 USD"}]},
		"billing_policy":{"outstanding_cap_amount":"10 USD","collection_threshold_amount":"5 USD","delinquency_grace_days":0,"delinquency_amount_floor":"0 USD",
			"bad_spend_windows":[{"key":"hourly","window_seconds":3600,"limit":"1 USD"}],
			"levels":[
				{"tier":"gold","outstanding_cap_amount":"500 USD","collection_threshold_amount":"0 USD","delinquency_grace_days":7,"delinquency_amount_floor":"2 USD","bad_spend_windows":[]},
				{"tier":"silver","outstanding_cap_amount":"30 USD","collection_threshold_amount":"0 USD","delinquency_grace_days":3,"delinquency_amount_floor":"2 USD","bad_spend_windows":[]}]}}`, string(out),
		"gold keeps the merchant's grace and floor, defers its threshold and has no window; silver's zero cap is the usage terms' credit limit, not starter's $10")
}

// A tier whose threshold was its credit line defers its threshold (zero);
// a policy whose amounts named no currency is refused, naming the fix; a
// policy bound to no tier is dropped and named for the operator.
func TestPolicyLevelsDeferRefuseAndDrop(t *testing.T) {
	out, _, actions, err := RewriteDocument([]byte(`{"billing_policies":[{"name":"starter","policy_currency":"USD","collection_threshold_amount":"5000000"},{"name":"gold","policy_currency":"USD","outstanding_cap_amount":"500000000"}],
		"billing_policy_bindings":[{"policy":"starter"},{"policy":"gold","tier":"gold"}]}`))
	require.NoError(t, err)
	require.Empty(t, actions, "a deferring threshold copies nothing")
	require.JSONEq(t, `{"billing_policy":{"collection_threshold_amount":"5 USD","levels":[{"tier":"gold","outstanding_cap_amount":"500 USD","collection_threshold_amount":"0 USD"}]}}`, string(out))

	_, _, _, err = RewriteDocument([]byte(`{"billing_policies":[{"name":"any","outstanding_cap_amount":"10000000"}],"billing_policy_bindings":[{"policy":"any"}]}`))
	require.ErrorContains(t, err, `billing policy "any" names no policy_currency: its amounts bound money in any currency`)

	out, _, actions, err = RewriteDocument([]byte(`{"billing_policies":[{"name":"starter","policy_currency":"USD","outstanding_cap_amount":"10000000"},{"name":"vip","policy_currency":"USD","outstanding_cap_amount":"90000000"}],
		"billing_policy_bindings":[{"policy":"starter"}]}`))
	require.NoError(t, err)
	require.Equal(t, []string{`billing_policies[1] "vip" is bound to no tier: customers assigned this policy lose it; grant them an entitlement level instead`}, actions)
	require.JSONEq(t, `{"billing_policy":{"outstanding_cap_amount":"10 USD"}}`, string(out))
}
