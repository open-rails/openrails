package merchantbootstrap

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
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

func TestManifestRefusesPromotedRemovedMerchantKeys(t *testing.T) {
	for _, tc := range []struct {
		key  string
		yaml string
		want string
	}{
		{"card_vault", "card_vault: platform", "psps.<key>.card_vault"},
		{"charge_psps", "charge_psps: [stripe]", "takes_new_payments"},
		{"rail_merchant_accounts", "rail_merchant_accounts: {}", "renamed psps"},
		{"provider_accounts", "provider_accounts: {}", "renamed psps"},
		{"dunning_policy.retry_strategy", "dunning_policy:\n      retry_strategy: fixed", "dunning retry scheduling is automatic"},
		{"dunning_policy.tiers", "dunning_policy:\n      tiers:\n        - retry_after_hours: [24]", "dunning retry scheduling is automatic"},
		{"dunning_policy.transient_retry_minutes", "dunning_policy:\n      transient_retry_minutes: [5, 30]", "dunning retry scheduling is automatic"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			manifest, err := LoadManifest([]byte("version: 1\nmerchants:\n  acme:\n    display_name: Acme\n    "+tc.yaml+"\n"), CheckManifestDeclaration)
			require.NoError(t, err)
			refused := RefusedDocuments(manifest.Ignored["acme"])
			require.Contains(t, refused["merchant"], tc.key)
			require.Contains(t, refused["merchant"], tc.want)
			require.Empty(t, IgnoredFields("acme", manifest.Ignored["acme"]))
		})
	}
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

func TestScopeDeclarationEnforcesMerchantEnvironmentFirewall(t *testing.T) {
	const treasury = "11111111111111111111111111111112"

	liveDoc := billing.MerchantDocument{
		Slug:        "acme",
		Environment: billing.MerchantEnvironmentLive,
		PSPs: billing.PSPs{
			"stripe-live":    {Rail: billing.RailStripe, Environment: billing.EnvironmentLive, AccountID: "acct_live"},
			"stripe-test":    {Rail: billing.RailStripe, Environment: billing.EnvironmentTest, AccountID: "acct_test"},
			"nmi-test":       {Rail: billing.RailNMI, Environment: billing.EnvironmentTest, AccountID: "gw-test"},
			"ccbill-sandbox": {Rail: billing.RailCCBill, Environment: billing.EnvironmentSandbox, AccountID: "999999", Settings: map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"}},
			"sol-main":       {Rail: billing.RailSolana, Environment: billing.EnvironmentMainnet, AccountID: treasury},
			"sol-dev":        {Rail: billing.RailSolana, Environment: billing.EnvironmentDevnet, AccountID: treasury},
			"sol-test":       {Rail: billing.RailSolana, Environment: billing.EnvironmentTestnet, AccountID: treasury},
		},
	}
	scopedLive, refusedLive := ScopeDeclaration(nil, liveDoc)
	require.Contains(t, scopedLive.PSPs, "stripe-live")
	require.Contains(t, scopedLive.PSPs, "sol-main")
	for _, key := range []string{"stripe-test", "nmi-test", "ccbill-sandbox", "sol-dev", "sol-test"} {
		require.NotContains(t, scopedLive.PSPs, key)
		require.Contains(t, refusedLive, "psps/"+key)
	}

	testDoc := billing.MerchantDocument{
		Slug:        "acme",
		Environment: billing.MerchantEnvironmentTest,
		PSPs: billing.PSPs{
			"stripe-live":    {Rail: billing.RailStripe, Environment: billing.EnvironmentLive, AccountID: "acct_live"},
			"stripe-test":    {Rail: billing.RailStripe, Environment: billing.EnvironmentTest, AccountID: "acct_test"},
			"nmi-live":       {Rail: billing.RailNMI, Environment: billing.EnvironmentLive, AccountID: "gw-live"},
			"ccbill-live":    {Rail: billing.RailCCBill, Environment: billing.EnvironmentLive, AccountID: "999999", Settings: map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"}},
			"ccbill-sandbox": {Rail: billing.RailCCBill, Environment: billing.EnvironmentSandbox, AccountID: "999999", Settings: map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"}},
			"sol-main":       {Rail: billing.RailSolana, Environment: billing.EnvironmentMainnet, AccountID: treasury},
			"sol-dev":        {Rail: billing.RailSolana, Environment: billing.EnvironmentDevnet, AccountID: treasury},
			"sol-test":       {Rail: billing.RailSolana, Environment: billing.EnvironmentTestnet, AccountID: treasury},
		},
	}
	scopedTest, refusedTest := ScopeDeclaration(nil, testDoc)
	require.Contains(t, scopedTest.PSPs, "stripe-test")
	require.Contains(t, scopedTest.PSPs, "ccbill-sandbox")
	require.Contains(t, scopedTest.PSPs, "sol-dev")
	require.Contains(t, scopedTest.PSPs, "sol-test")
	for _, key := range []string{"stripe-live", "nmi-live", "ccbill-live", "sol-main"} {
		require.NotContains(t, scopedTest.PSPs, key)
		require.Contains(t, refusedTest, "psps/"+key)
	}
}
