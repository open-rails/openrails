package paymentpage

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestContentSecurityPolicyWithDynamicCustodians(t *testing.T) {
	defaultPolicy := string(ContentSecurityPolicy(""))
	require.Equal(t, 3, strings.Count(defaultPolicy, "https://*.basistheory.com"),
		"default CSP should include Basis Theory once per script/frame/connect directive")

	spreedly := custodians.NewStaticAdapter(custodians.Descriptor{
		Kind:       "spreedly",
		ProxyRails: []models.Rail{models.RailNMI},
		BrowserCSP: custodians.CSPSources{
			ScriptSrc:  []string{"https://core.spreedly.com"},
			FrameSrc:   []string{"https://core.spreedly.com"},
			ConnectSrc: []string{"https://core.spreedly.com"},
		},
	})
	reg := custodians.NewRegistry(
		custodians.StaticAdapterFor(models.CustodianBasisTheory),
		custodians.StaticAdapterFor(models.CustodianPlatform),
		spreedly,
	)
	policy := string(ContentSecurityPolicyWith(reg, ""))
	require.Contains(t, policy, "script-src 'self' https://*.basistheory.com https://core.spreedly.com ")
	require.Contains(t, policy, "frame-src https://*.basistheory.com https://core.spreedly.com ")
	require.Contains(t, policy, "connect-src 'self' https://*.basistheory.com https://core.spreedly.com ")
}
