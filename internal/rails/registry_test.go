package rails

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestNMICollectJSURLAllowed(t *testing.T) {
	for _, environment := range []billing.Environment{billing.EnvironmentLive, billing.EnvironmentTest, billing.EnvironmentSandbox} {
		t.Run(string(environment), func(t *testing.T) {
			sandbox := environment == billing.EnvironmentSandbox
			require.Equal(t, !sandbox, NMICollectJSURLAllowed(environment, "https://secure.networkmerchants.com/token/Collect.js"))
			require.Equal(t, !sandbox, NMICollectJSURLAllowed(environment, "https://secure.nmi.com/token/Collect.js"))
			require.Equal(t, sandbox, NMICollectJSURLAllowed(environment, "https://sandbox.nmi.com/token/Collect.js"))
			for _, host := range []string{"secure.nmi.com", "sandbox.nmi.com"} {
				for _, raw := range []string{
					"http://" + host + "/token/Collect.js",
					"https://" + host + "/token/Other.js",
					"https://" + host + "/token/Collect.js?version=1",
					"https://" + host + "/token/Collect.js#fragment",
					"https://user@" + host + "/token/Collect.js",
					"https://" + host + ".example.org/token/Collect.js",
					"https://" + host + ":443/token/Collect.js",
				} {
					require.False(t, NMICollectJSURLAllowed(environment, raw), raw)
				}
			}
			for _, suffix := range []string{"?", "#"} {
				require.False(t, NMICollectJSURLAllowed(environment, "https://sandbox.nmi.com/token/Collect.js"+suffix))
			}
		})
	}
}

type customCap interface {
	Tag() string
}

type fakeRail struct {
	StaticRail
	tag string
}

func (f fakeRail) Tag() string { return f.tag }

func TestDefaultStaticCoversAllDescriptors(t *testing.T) {
	reg := DefaultStatic()
	all := reg.All()
	require.Len(t, all, len(All()))
	for i, d := range All() {
		require.Equal(t, d.Rail, all[i].ID())
		got, ok := reg.Lookup(d.Rail)
		require.True(t, ok)
		require.Equal(t, d.DisplayName, got.Descriptor().DisplayName)
	}
	_, ok := reg.Lookup("unknown")
	require.False(t, ok)
}

func TestRegistryAsAndWithCapability(t *testing.T) {
	nmiRail := fakeRail{StaticRail: StaticRailFor(models.RailNMI), tag: "nmi-cap"}
	stripeRail := StaticRailFor(models.RailStripe)
	reg := NewRegistry(nmiRail, stripeRail)

	capVal, ok := As[customCap](reg, "  NMI ")
	require.True(t, ok)
	require.Equal(t, "nmi-cap", capVal.Tag())

	_, ok = As[customCap](reg, models.RailStripe)
	require.False(t, ok)

	caps := WithCapability[customCap](reg)
	require.Len(t, caps, 1)
	require.Equal(t, "nmi-cap", caps[0].Tag())

	var nilReg *Registry
	_, ok = As[customCap](nilReg, models.RailNMI)
	require.False(t, ok)
	require.Nil(t, WithCapability[customCap](nilReg))
}

func TestSubscriptionKeyAndNormalizeRef(t *testing.T) {
	require.Equal(t, "12345", SubscriptionKey("ccbill", "00012345"))
	require.Equal(t, "12345", DefaultStatic().NormalizeRef(models.RailCCBill, "0012345"))
	require.Equal(t, "00012345", SubscriptionKey("nmi", "00012345"))
	require.Equal(t, "sub_0123", SubscriptionKey("stripe", "sub_0123"))
	require.True(t, SameSubscription("ccbill", "00123", "123"))
	require.False(t, SameSubscription("nmi", "00123", "123"))
	require.False(t, SameSubscription("ccbill", "", ""))
}

func TestStaticCapabilities(t *testing.T) {
	reg := DefaultStatic()

	fp, ok := As[CredentialFingerprinter](reg, models.RailNMI)
	require.True(t, ok)
	require.Equal(t, "security_key", fp.AccountCredentialKey())

	fp, ok = As[CredentialFingerprinter](reg, models.RailStripe)
	require.True(t, ok)
	require.Equal(t, "secret_key", fp.AccountCredentialKey())

	fp, ok = As[CredentialFingerprinter](reg, models.RailCCBill)
	require.True(t, ok)
	require.Equal(t, "", fp.AccountCredentialKey())

	wm, ok := As[WebhookOverlapMatcher](reg, models.RailCCBill)
	require.True(t, ok)
	require.Equal(t, "webhook_token", wm.WebhookSecretKey())

	wm, ok = As[WebhookOverlapMatcher](reg, models.RailSolana)
	require.True(t, ok)
	require.Equal(t, "", wm.WebhookSecretKey())

	bp, ok := As[BrowserProfileProvider](reg, models.RailStripe)
	require.True(t, ok)
	profile, ok := bp.BrowserProfile()
	require.True(t, ok)
	require.Equal(t, BrowserFlowRedirect, profile.Flow)
	require.Equal(t, BrowserFlowElements, profile.EmbeddedFlow)

	cv, ok := As[CredentialValidator](reg, models.RailStripe)
	require.True(t, ok)
	require.NoError(t, cv.ValidateCredentialValue("secret_key", "sk_test_123"))
	require.Error(t, cv.ValidateCredentialValue("secret_key", "bad"))
	require.NoError(t, cv.ValidateCredentialValue("webhook_signing_secret", "whsec_123"))
	require.Error(t, cv.ValidateCredentialValue("webhook_signing_secret", "bad"))

	// NMI requires security_key for direct payments; webhook_signing_secret is
	// optional so async webhooks never block taking new direct payments.
	nmiSec, ok := CredentialKeyFor(models.RailNMI, "security_key")
	require.True(t, ok)
	require.True(t, nmiSec.Required)
	nmiWh, ok := CredentialKeyFor(models.RailNMI, "webhook_signing_secret")
	require.True(t, ok)
	require.False(t, nmiWh.Required)
}
