package service

import (
	"encoding/json"
	"log/slog"
	"slices"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/deploymentdocs"
)

func TestEffectiveOutboundIPsOnMerchantConfigurationState(t *testing.T) {
	if got := effectiveOutboundIPs(nil); got != nil {
		t.Fatalf("effectiveOutboundIPs(nil) = %v, want nil", got)
	}
	if got := effectiveOutboundIPs(&app.Runtime{Config: &billing.Config{}}); got != nil {
		t.Fatalf("effectiveOutboundIPs(empty) = %v, want nil", got)
	}

	cache := deploymentdocs.NewCache(slog.New(slog.DiscardHandler), billing.Config{
		OutboundIPs: []string{" 203.0.113.10 ", "::ffff:198.51.100.9/120", "203.0.113.10", "0.0.0.0/0"},
	}, nil, nil)
	defer cache.Close()

	got := effectiveOutboundIPs(&app.Runtime{DeploymentConfig: cache})
	want := []string{"203.0.113.10", "198.51.100.0/24"}
	if !slices.Equal(got, want) {
		t.Fatalf("effectiveOutboundIPs = %v, want %v", got, want)
	}

	// Verify wire serialization omits outbound_ips when empty and includes it when set.
	emptyJSON, err := json.Marshal(billing.MerchantConfigurationState{DisplayName: "Acme"})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(emptyJSON, &raw); err != nil {
		t.Fatal(err)
	}
	if _, exists := raw["outbound_ips"]; exists {
		t.Fatalf("expected outbound_ips omitted when empty, got %v", raw["outbound_ips"])
	}

	popJSON, err := json.Marshal(billing.MerchantConfigurationState{DisplayName: "Acme", OutboundIPs: got})
	if err != nil {
		t.Fatal(err)
	}
	var decoded billing.MerchantConfigurationState
	if err := json.Unmarshal(popJSON, &decoded); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(decoded.OutboundIPs, want) {
		t.Fatalf("decoded OutboundIPs = %v, want %v", decoded.OutboundIPs, want)
	}
}
