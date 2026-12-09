package nmi

import (
	"testing"

	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/stretchr/testify/require"
)

func TestWholeVaultQualified(t *testing.T) {
	single := &nmiint.V5Customer{Billing: []nmiint.V5CustomerBilling{{ID: "b1"}}}
	multi := &nmiint.V5Customer{Billing: []nmiint.V5CustomerBilling{{ID: "b1"}, {ID: "b2"}}}
	empty := &nmiint.V5Customer{}

	require.True(t, wholeVaultQualified(single, "b1"), "single entry with matching billing id")
	require.True(t, wholeVaultQualified(single, ""), "single entry without rail_method_ref qualifies for whole-vault delete")
	require.False(t, wholeVaultQualified(single, "stale"), "mismatched billing id refused")
	require.False(t, wholeVaultQualified(multi, ""), "multi-entry vault without billing id refused")
	require.False(t, wholeVaultQualified(multi, "b1"), "multi-entry vault refused for whole-vault delete")
	require.False(t, wholeVaultQualified(empty, ""), "empty vault refused")
	require.False(t, wholeVaultQualified(nil, ""), "nil customer refused")
}

func TestNMIEnvironmentMismatch(t *testing.T) {
	require.True(t, nmiEnvironmentMismatch("live", "", "test"))
	require.True(t, nmiEnvironmentMismatch("live", "", "sandbox"))
	require.True(t, nmiEnvironmentMismatch("test", "", "live"))
	require.True(t, nmiEnvironmentMismatch("", "live", "test"))
	require.False(t, nmiEnvironmentMismatch("live", "live", "live"))
	require.False(t, nmiEnvironmentMismatch("test", "test", "test"))
	require.False(t, nmiEnvironmentMismatch("", "", "test"))
}
