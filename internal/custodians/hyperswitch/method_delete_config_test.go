package hyperswitch

import (
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
)

func TestMethodDeleteAdapterReadsDynamicConfigFn(t *testing.T) {
	boot := billing.DefaultConfig()
	live := billing.DefaultConfig()
	live.HyperSwitch = billing.HyperSwitchConfig{
		APIBaseURL: "https://hs.example.com/",
		SDKURL:     "https://hs.example.com/sdk.js",
	}

	cur := &boot
	adapter := NewMethodDeleteAdapter(nil, &boot, nil)
	adapter.ConfigFn = func() *billing.Config { return cur }

	row := merchants.CustodianScope{
		Kind:        models.CustodianHyperSwitch,
		AccountID:   "merchant_1",
		Environment: "live",
		Settings:    map[string]any{"profile_id": "pro_1", "public_api_key": "pk_live_1"},
	}

	if _, err := deletionBinding(row, adapter.effectiveConfig()); err == nil {
		t.Fatal("expected deletionBinding error before HyperSwitch is configured")
	}

	cur = &live
	b, err := deletionBinding(row, adapter.effectiveConfig())
	if err != nil {
		t.Fatalf("deletionBinding after hot-reload failed: %v", err)
	}
	if b.APIBaseURL != "https://hs.example.com" || b.ProfileID != "pro_1" {
		t.Fatalf("unexpected binding: %+v", b)
	}

	// Clearing HyperSwitch live must take effect immediately instead of falling back to stale boot config.
	cleared := billing.DefaultConfig()
	cur = &cleared
	if _, err := deletionBinding(row, adapter.effectiveConfig()); err == nil {
		t.Fatal("expected deletionBinding error after HyperSwitch cleared live")
	}
}
