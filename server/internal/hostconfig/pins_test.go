package hostconfig

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/open-rails/openrails/internal/config"
)

func TestLoadCapturesRuntimePinsByLayer(t *testing.T) {
	dir := t.TempDir()
	secretsDir := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(secretsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// config.yaml sets bootstrap keys + pci_compliance (at default value!),
	// rate_limits.purchase (only one bucket), and captcha.provider.
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := `
public_url: http://localhost:3053
port: 3053
pci_compliance: saq_a
rate_limits:
  purchase:
    requests_per_minute: 15
captcha:
  provider: turnstile
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Mounted secret file pins card_vault and overrides captcha (secret_file > config_file).
	if err := os.WriteFile(filepath.Join(secretsDir, "CARD_VAULT_TENANT_ID"), []byte("tenant-123"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secretsDir, "CAPTCHA_SECRET_KEY"), []byte("sec-123"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Env var overrides captcha (env > secret_file) and pins hyperswitch.
	t.Setenv("VAULT_SECRETS_PATH", secretsDir)
	t.Setenv("CAPTCHA_SITE_KEY", "site-123")
	t.Setenv("HYPERSWITCH_API_BASE_URL", "https://hs.example.com")
	t.Setenv("HYPERSWITCH_SDK_URL", "https://sdk.hs.example.com")

	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	want := map[string]config.LockSource{
		config.LockKeyPCICompliance:      config.LockSourceConfigFile,
		config.LockKeyRateLimitsPurchase: config.LockSourceConfigFile,
		config.LockKeyCardVault:          config.LockSourceSecretFile,
		config.LockKeyCaptcha:            config.LockSourceEnv,
		config.LockKeyHyperSwitch:        config.LockSourceEnv,
	}

	if len(loaded.Pinned) != len(want) {
		t.Fatalf("Pinned = %+v, want %+v", loaded.Pinned, want)
	}
	for k, wantSrc := range want {
		if got := loaded.Pinned[k]; got != wantSrc {
			t.Errorf("Pinned[%q] = %q, want %q", k, got, wantSrc)
		}
		if got := loaded.Server.DeploymentConfigPins[k]; got != string(wantSrc) {
			t.Errorf("Server.DeploymentConfigPins[%q] = %q, want %q", k, got, wantSrc)
		}
	}

	// Unspecified buckets & solana.crankers must NOT be pinned.
	for _, unlocked := range []string{
		config.LockKeyRateLimitsPayment,
		config.LockKeyRateLimitsSubscribe,
		config.LockKeyRateLimitsWebhook,
		config.LockKeySolanaOwners,
		config.LockKeySolanaCrankers,
	} {
		if _, exists := loaded.Pinned[unlocked]; exists {
			t.Errorf("expected %q to be unlocked, got pin %q", unlocked, loaded.Pinned[unlocked])
		}
	}
}

func TestLoadIgnoresUnknownEnvAndBareSolanaWithoutPinning(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := `
public_url: http://localhost:3053
port: 3053
solana: {}
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Unknown env var under card_vault prefix must be reported as ignored and MUST NOT pin card_vault.
	t.Setenv("VAULT_SECRETS_PATH", filepath.Join(dir, "empty-secrets"))
	t.Setenv("CARD_VAULT_FOO", "1")

	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if _, pinned := loaded.Pinned[config.LockKeyCardVault]; pinned {
		t.Fatalf("unknown env var CARD_VAULT_FOO must not pin card_vault, got %+v", loaded.Pinned)
	}
	if _, pinned := loaded.Pinned[config.LockKeySolanaOwners]; pinned {
		t.Fatalf("bare solana: {} must not pin solana.owners, got %+v", loaded.Pinned)
	}
	if _, pinned := loaded.Pinned[config.LockKeySolanaCrankers]; pinned {
		t.Fatalf("bare solana: {} must not pin solana.crankers, got %+v", loaded.Pinned)
	}
	foundIgnored := false
	for _, ig := range loaded.Ignored {
		if ig.Key == "card_vault.foo" {
			foundIgnored = true
		}
	}
	if !foundIgnored {
		t.Fatalf("expected card_vault.foo in Ignored, got %+v", loaded.Ignored)
	}
}

func TestLoadOutboundIPsEnvAndPinning(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("public_url: http://localhost:3053\nport: 3053\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VAULT_SECRETS_PATH", filepath.Join(dir, "empty-secrets"))
	t.Setenv("OUTBOUND_IPS", " 203.0.113.10 , 198.51.100.5/24, 203.0.113.10 ")

	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	want := []string{"203.0.113.10", "198.51.100.0/24"}
	if len(loaded.Server.Engine.OutboundIPs) != len(want) || loaded.Server.Engine.OutboundIPs[0] != want[0] || loaded.Server.Engine.OutboundIPs[1] != want[1] {
		t.Fatalf("OutboundIPs = %v, want %v", loaded.Server.Engine.OutboundIPs, want)
	}
	if got := loaded.Pinned[config.LockKeyOutboundIPs]; got != config.LockSourceEnv {
		t.Fatalf("Pinned[outbound_ips] = %q, want %q", got, config.LockSourceEnv)
	}
	if got := loaded.Server.DeploymentConfigPins[config.LockKeyOutboundIPs]; got != string(config.LockSourceEnv) {
		t.Fatalf("DeploymentConfigPins[outbound_ips] = %q, want %q", got, config.LockSourceEnv)
	}

	t.Setenv("OUTBOUND_IPS", "0.0.0.0/0")
	if _, err := Load(cfgPath); err == nil {
		t.Fatal("expected invalid OUTBOUND_IPS=0.0.0.0/0 to fail Load")
	}
}
