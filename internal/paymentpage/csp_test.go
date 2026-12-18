package paymentpage

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestContentSecurityPolicyWithDynamicCustodians(t *testing.T) {
	defaultPolicy := string(ContentSecurityPolicy(nil, "", ""))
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
	policy := string(ContentSecurityPolicy(reg, "", ""))
	require.Contains(t, policy, "script-src 'self' https://*.basistheory.com https://core.spreedly.com ")
	require.Contains(t, policy, "frame-src https://*.basistheory.com https://core.spreedly.com ")
	require.Contains(t, policy, "connect-src 'self' https://*.basistheory.com https://core.spreedly.com ")
}

func TestContentSecurityPolicyNMIEnvironment(t *testing.T) {
	for _, environment := range []billing.Environment{billing.Environment(""), billing.EnvironmentLive, billing.EnvironmentTest, billing.EnvironmentSandbox} {
		subtest := string(environment)
		if subtest == "" {
			subtest = "default"
		}
		t.Run(subtest, func(t *testing.T) {
			policy := ContentSecurityPolicy(nil, environment, "")
			for _, directive := range strings.Split(string(policy), "; ") {
				name, sources, _ := strings.Cut(directive, " ")
				switch name {
				case "script-src", "frame-src", "connect-src":
					require.Contains(t, strings.Fields(sources), "https://secure.networkmerchants.com", name)
					require.Contains(t, strings.Fields(sources), "https://secure.nmi.com", name)
					if environment == billing.EnvironmentSandbox {
						require.Contains(t, strings.Fields(sources), "https://sandbox.nmi.com", name)
						continue
					}
				case "style-src", "font-src":
					if environment == billing.EnvironmentSandbox {
						require.Contains(t, strings.Fields(sources), "https://sandbox.nmi.com", name)
						continue
					}
				}
				require.NotContains(t, strings.Fields(sources), "https://sandbox.nmi.com", name)
			}
		})
	}
}
