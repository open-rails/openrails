package merchants

import (
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestPublicPSPConfigForNMICollectJS(t *testing.T) {
	const live = "https://secure.networkmerchants.com/token/Collect.js"
	const liveAlias = "https://secure.nmi.com/token/Collect.js"
	const sandbox = "https://sandbox.nmi.com/token/Collect.js"
	for _, tc := range []struct {
		environment, override, want string
	}{
		{"live", "", live},
		{"test", "", live},
		{"sandbox", "", sandbox},
		{"live", liveAlias, liveAlias},
		{"test", liveAlias, liveAlias},
		{"sandbox", sandbox, sandbox},
		{"live", sandbox, live},
		{"test", sandbox, live},
		{"sandbox", liveAlias, sandbox},
		{"sandbox", "https://example.org/token/Collect.js", sandbox},
	} {
		scope := PSPScope{Rail: string(models.RailNMI), Environment: tc.environment, Settings: map[string]any{"tokenization_key": "collect-key"}}
		if tc.override != "" {
			scope.Settings["tokenization_url"] = tc.override
		}
		cfg, reason, ok := PublicPSPConfigFor(scope, nil, false)
		if !ok || cfg.Config["tokenization_url"] != tc.want {
			t.Errorf("environment %q, override %q: got %q (%s), want %q", tc.environment, tc.override, cfg.Config["tokenization_url"], reason, tc.want)
		}
	}
}

func TestPublicPSPConfigForDirectCard(t *testing.T) {
	pspID := uuid.New()
	custodianID := uuid.New()

	t.Run("NMI without tokenization_key withheld under saq_a", func(t *testing.T) {
		scope := PSPScope{ID: pspID, Key: "nmi-main", Rail: string(models.RailNMI)}
		_, reason, ok := PublicPSPConfigFor(scope, nil, false)
		if ok {
			t.Fatal("expected NMI without tokenization_key to be withheld under saq_a")
		}
		if reason == "" {
			t.Fatal("expected non-empty withhold reason")
		}
	})

	t.Run("NMI without tokenization_key advertised as direct card under saq_d", func(t *testing.T) {
		scope := PSPScope{ID: pspID, Key: "nmi-main", Rail: string(models.RailNMI)}
		cfg, reason, ok := PublicPSPConfigFor(scope, nil, true)
		if !ok {
			t.Fatalf("expected NMI without tokenization_key to be advertised under saq_d (reason=%q)", reason)
		}
		if cfg.Flow != FlowCard {
			t.Errorf("flow = %q, want %q", cfg.Flow, FlowCard)
		}
		if cfg.Config != nil {
			t.Errorf("config = %v, want nil", cfg.Config)
		}
		if !cfg.DirectCard {
			t.Error("expected direct_card = true")
		}
	})

	t.Run("NMI with tokenization_key dual-mode under saq_d and tokenized-only under saq_a", func(t *testing.T) {
		scope := PSPScope{
			ID:       pspID,
			Key:      "nmi-dual",
			Rail:     string(models.RailNMI),
			Settings: map[string]any{"tokenization_key": "pub_collect_123"},
		}
		saqA, _, ok := PublicPSPConfigFor(scope, nil, false)
		if !ok {
			t.Fatal("expected NMI with tokenization_key to be advertised under saq_a")
		}
		if saqA.Flow != FlowTokenize || saqA.DirectCard || saqA.Config["tokenization_key"] != "pub_collect_123" {
			t.Fatalf("unexpected saq_a config: %+v", saqA)
		}

		saqD, _, ok := PublicPSPConfigFor(scope, nil, true)
		if !ok {
			t.Fatal("expected NMI with tokenization_key to be advertised under saq_d")
		}
		if saqD.Flow != FlowTokenize || !saqD.DirectCard || saqD.Config["tokenization_key"] != "pub_collect_123" {
			t.Fatalf("unexpected saq_d config: %+v", saqD)
		}
	})

	t.Run("legacy stored settings.card_entry does not bypass saq_a or break load", func(t *testing.T) {
		scope := PSPScope{
			ID:       pspID,
			Key:      "nmi-legacy",
			Rail:     string(models.RailNMI),
			Settings: map[string]any{"card_entry": "server"},
		}
		if _, _, ok := PublicPSPConfigFor(scope, nil, false); ok {
			t.Fatal("legacy settings.card_entry=server must not enable direct card under saq_a")
		}
		cfg, _, ok := PublicPSPConfigFor(scope, nil, true)
		if !ok || cfg.Flow != FlowCard || !cfg.DirectCard {
			t.Fatalf("legacy stored settings should still load cleanly under saq_d: ok=%v cfg=%+v", ok, cfg)
		}
	})

	t.Run("Stripe never advertises direct_card even under saq_d", func(t *testing.T) {
		scope := PSPScope{
			ID:       pspID,
			Key:      "stripe-main",
			Rail:     string(models.RailStripe),
			Settings: map[string]any{"publishable_key": "pk_test_1234567890"},
		}
		cfg, _, ok := PublicPSPConfigFor(scope, nil, true)
		if !ok {
			t.Fatal("expected Stripe to be advertised")
		}
		if cfg.DirectCard {
			t.Fatalf("Stripe must never advertise direct_card: %+v", cfg)
		}
	})

	t.Run("Custodial NMI never advertises direct_card even under saq_d", func(t *testing.T) {
		scope := PSPScope{
			ID:          pspID,
			Key:         "nmi-bt",
			Rail:        string(models.RailNMI),
			CustodianID: &custodianID,
		}
		custodian := &CustodianScope{
			ID:       custodianID,
			Key:      "bt-vault",
			Kind:     models.CustodianBasisTheory,
			Settings: map[string]any{"public_api_key": "key_test_pub_123"},
		}
		cfg, reason, ok := PublicPSPConfigFor(scope, custodian, true)
		if !ok {
			t.Fatalf("expected custodial NMI to be advertised (reason=%q)", reason)
		}
		if cfg.DirectCard {
			t.Fatalf("custodial NMI must never advertise direct_card: %+v", cfg)
		}
	})
}
