package merchantbootstrap

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/configdocument"
)

func TestAManifestLoadsWithoutTheFieldsItDoesNotTake(t *testing.T) {
	manifest, err := LoadManifest([]byte(`version: 1
notes: kept by hand
users: [{email: ops@acme.example}]
catalogs: {}
merchants:
  acme:
    slug: other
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
	require.Equal(t, []configdocument.Ignored{
		{Path: "catalogs", Hint: "belongs in a catalog document (openrails catalog apply)"},
		{Path: "notes"},
		{Path: "users", Hint: "belongs in the AuthKit bootstrap file (openrails push-auth-bootstrap)"},
	}, manifest.Ignored[""])
	require.Equal(t, map[string]string{
		"merchants.acme.slug":          "the entry's key is its slug; ignored",
		"merchants.acme.card_vault":    "retired: each card PSP names where its new cards go (psps.<key>.card_vault); ignored",
		"merchants.acme.monthly_floor": "unknown field, ignored",
	}, IgnoredFields("acme", manifest.Ignored["acme"]))
	// A near miss of a PSP key refuses that PSP's document alone.
	require.Equal(t, map[string]string{
		"psps/mobius": `psps.mobius.gatewayid: unknown field; did you mean "gateway_id"?`,
	}, RefusedDocuments(manifest.Ignored["acme"]))
}

func TestManifestRefusesRetiredRebillsHeld(t *testing.T) {
	manifest, err := LoadManifest([]byte(`version: 1
merchants:
  acme:
    display_name: Acme
    rebills_held: true
`), CheckManifestDeclaration)
	require.NoError(t, err)
	refused := RefusedDocuments(manifest.Ignored["acme"])
	require.Contains(t, refused["merchant"], "rebills_held")
	require.Contains(t, refused["merchant"], "openrails merchant writes limited")
}

func TestManifestScopesTaxProviderTypoToTaxProviderDocument(t *testing.T) {
	refused := RefusedDocuments([]configdocument.Ignored{
		{
			Path:  "tax_providers.primary.endpointurl",
			Meant: "endpoint_url",
		},
	})
	require.Contains(t, refused, "tax_providers/primary")
	require.NotContains(t, refused, "merchant")
	require.Contains(t, refused["tax_providers/primary"], "endpoint_url")
}

func TestManifestScopesShippingProviderTypoToShippingProviderDocument(t *testing.T) {
	refused := RefusedDocuments([]configdocument.Ignored{
		{
			Path:  "shipping_providers.primary.carrierfilter",
			Meant: "carrier_filter",
		},
	})
	require.Contains(t, refused, "shipping_providers/primary")
	require.NotContains(t, refused, "merchant")
	require.Contains(t, refused["shipping_providers/primary"], "carrier_filter")
}
