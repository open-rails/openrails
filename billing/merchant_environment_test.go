package billing

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeMerchantEnvironment(t *testing.T) {
	env, err := NormalizeMerchantEnvironment("")
	require.NoError(t, err)
	require.Equal(t, MerchantEnvironmentLive, env)

	env, err = NormalizeMerchantEnvironment("  LIVE ")
	require.NoError(t, err)
	require.Equal(t, MerchantEnvironmentLive, env)

	env, err = NormalizeMerchantEnvironment("test")
	require.NoError(t, err)
	require.Equal(t, MerchantEnvironmentTest, env)

	_, err = NormalizeMerchantEnvironment("sandbox")
	require.Error(t, err)
}

func TestParseMerchantSelector(t *testing.T) {
	slug, env, explicit, err := ParseMerchantSelector("Acme")
	require.NoError(t, err)
	require.Equal(t, "acme", slug)
	require.Equal(t, MerchantEnvironmentLive, env)
	require.False(t, explicit)

	slug, env, explicit, err = ParseMerchantSelector("acme:test")
	require.NoError(t, err)
	require.Equal(t, "acme", slug)
	require.Equal(t, MerchantEnvironmentTest, env)
	require.True(t, explicit)

	slug, env, explicit, err = ParseMerchantSelector("acme:live")
	require.NoError(t, err)
	require.Equal(t, "acme", slug)
	require.Equal(t, MerchantEnvironmentLive, env)
	require.True(t, explicit)

	for _, bad := range []string{"", ":test", "acme:", "acme:staging", "acme:test:extra"} {
		_, _, _, err := ParseMerchantSelector(bad)
		require.Error(t, err, "selector %q must fail", bad)
	}
}
