package merchants

import (
	"strings"
	"testing"

	"github.com/open-rails/openrails/billing"
)

func TestServiceEnvironmentRefusalTracksDynamicHyperSwitchFixture(t *testing.T) {
	live := billing.DefaultConfig()
	live.HyperSwitch = billing.HyperSwitchConfig{
		APIBaseURL: "https://hs.example.com",
		SDKURL:     "https://hs.example.com/sdk.js",
	}
	cur := &live

	svc := &Service{}
	svc.WithEffectiveConfig(func() *billing.Config { return cur })

	if why := svc.environmentRefusal("stripe", "live"); why != "" {
		t.Fatalf("unexpected refusal with HTTPS HyperSwitch: %s", why)
	}

	// Switching HyperSwitch to a loopback HTTP fixture in Vault must immediately refuse live PSPs.
	fixture := billing.DefaultConfig()
	fixture.HyperSwitch = billing.HyperSwitchConfig{
		APIBaseURL: "http://127.0.0.1:9999",
		SDKURL:     "http://127.0.0.1:9999/sdk.js",
	}
	cur = &fixture
	why := svc.environmentRefusal("stripe", "live")
	if why == "" || !strings.Contains(why, "hyperswitch") {
		t.Fatalf("expected live PSP refusal when Vault sets loopback HyperSwitch fixture, got %q", why)
	}

	// Switching back to HTTPS clears the dynamic refusal (while static WithFakeProviders stays enforced).
	cur = &live
	if why := svc.environmentRefusal("stripe", "live"); why != "" {
		t.Fatalf("expected refusal cleared after restoring HTTPS HyperSwitch, got %q", why)
	}
	svc.WithFakeProviders("Deps.StripeTransport")
	if why := svc.environmentRefusal("stripe", "live"); !strings.Contains(why, "Deps.StripeTransport") {
		t.Fatalf("expected static fake provider refusal preserved, got %q", why)
	}
}
