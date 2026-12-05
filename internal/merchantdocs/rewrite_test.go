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
