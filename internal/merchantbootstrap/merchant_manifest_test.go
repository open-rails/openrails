package merchantbootstrap

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/configdocument"
)

func TestAManifestLoadsWithoutTheFieldsItDoesNotTake(t *testing.T) {
	manifest, err := LoadManifest([]byte(`version: 1
notes: kept by hand
merchants:
  acme:
    display_name: Acme
    card_vault: platform
    monthly_floor: "5000000"
    psps:
      mobius:
        rail: nmi
        environment: test
        gateway_id: "123456"
        tokenization_key: tk_test
        gatewayid: typo
        secrets: {security_key: sk_test}
`), CheckManifestDeclaration)
	require.NoError(t, err)
	acme := manifest.Merchants["acme"]
	require.Equal(t, "Acme", acme.DisplayName)
	require.Equal(t, "123456", acme.PSPs["mobius"].AccountID)
	require.Equal(t, "tk_test", acme.PSPs["mobius"].Settings["tokenization_key"])
	require.Equal(t, "sk_test", acme.PSPs["mobius"].Secrets["security_key"])
	require.Equal(t, []configdocument.Ignored{{Path: "notes"}}, manifest.Ignored[""])
	require.Equal(t, map[string]string{
		"merchants.acme.card_vault":            "retired: each card PSP names where its new cards go (psps.<key>.custodian); ignored",
		"merchants.acme.monthly_floor":         "unknown field, ignored",
		"merchants.acme.psps.mobius.gatewayid": "unknown field, ignored",
	}, IgnoredFields("acme", manifest.Ignored["acme"]))
}
