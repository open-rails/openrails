package checkout

import (
	"log/slog"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
)

func TestCheckoutDepsHyperSwitchDeploymentURLClearsOnHotReload(t *testing.T) {
	boot := billing.DefaultConfig()
	boot.HyperSwitch = billing.HyperSwitchConfig{
		APIBaseURL: "https://boot-hs.example.com/",
		SDKURL:     "https://boot-hs.example.com/sdk.js",
	}
	cur := &boot

	d := newCheckoutDeps(Deps{
		Config:                &boot,
		ConfigFn:              func() *billing.Config { return cur },
		HyperSwitchDeployment: "https://boot-hs.example.com",
	})

	if got := d.hyperSwitchDeploymentURL(); got != "https://boot-hs.example.com" {
		t.Fatalf("initial hyperSwitchDeploymentURL = %q, want https://boot-hs.example.com", got)
	}

	// Hot-reload to a different URL.
	updated := billing.DefaultConfig()
	updated.HyperSwitch = billing.HyperSwitchConfig{
		APIBaseURL: "https://new-hs.example.com/",
		SDKURL:     "https://new-hs.example.com/sdk.js",
	}
	cur = &updated
	if got := d.hyperSwitchDeploymentURL(); got != "https://new-hs.example.com" {
		t.Fatalf("updated hyperSwitchDeploymentURL = %q, want https://new-hs.example.com", got)
	}

	// Clearing HyperSwitch in Vault must return "" instead of falling back to stale boot HyperSwitchDeployment.
	cleared := billing.DefaultConfig()
	cur = &cleared
	if got := d.hyperSwitchDeploymentURL(); got != "" {
		t.Fatalf("cleared hyperSwitchDeploymentURL = %q, want empty string", got)
	}
}

func TestSubscriptionCollectionHandlerLifecycleUsesResolverEffectiveConfig(t *testing.T) {
	boot := billing.DefaultConfig()
	live := billing.DefaultConfig()
	live.HyperSwitch = billing.HyperSwitchConfig{
		APIBaseURL: "https://live-hs.example.com",
		SDKURL:     "https://live-hs.example.com/sdk.js",
	}
	cur := &boot

	resolver := &MerchantCollectionAdapterBuilder{
		Config:   &boot,
		ConfigFn: func() *billing.Config { return cur },
	}
	h := &SubscriptionCollectionHandler{
		Resolver: resolver,
		Config:   &boot,
	}
	lc := h.lifecycle(&db.DB{Log: slog.New(slog.DiscardHandler)})
	if lc == nil {
		t.Fatal("expected non-nil SubscriptionLifecycleService")
	}

	// Mutate live config after lifecycle is constructed and confirm resolver's effectiveConfig tracks it.
	cur = &live
	if got := resolver.effectiveConfig().HyperSwitch.APIBaseURL; got != "https://live-hs.example.com" {
		t.Fatalf("resolver effectiveConfig = %q, want https://live-hs.example.com", got)
	}
}
