package config

import (
	"testing"

	"github.com/open-rails/openrails/billing"
)

func TestCanonicalLockKeyAndPrecedence(t *testing.T) {
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"pci_compliance", LockKeyPCICompliance, true},
		{"outbound_ips", LockKeyOutboundIPs, true},
		{"outbound_ips.0", LockKeyOutboundIPs, true},
		{"rate_limits.purchase.requests_per_minute", LockKeyRateLimitsPurchase, true},
		{"rate_limits.payment", LockKeyRateLimitsPayment, true},
		{"rate_limits.subscribe.requests_per_minute", LockKeyRateLimitsSubscribe, true},
		{"rate_limits.webhook.requests_per_minute", LockKeyRateLimitsWebhook, true},
		{"captcha", LockKeyCaptcha, true},
		{"captcha.site_key", LockKeyCaptcha, true},
		{"captcha.secret_key", LockKeyCaptcha, true},
		{"card_vault.tenant_id", LockKeyCardVault, true},
		{"card_vault.kv_mount", LockKeyCardVault, true},
		{"hyperswitch.api_base_url", LockKeyHyperSwitch, true},
		{"hyperswitch.sdk_url", LockKeyHyperSwitch, true},
		{"solana", "", false},
		{"solana.owners", LockKeySolanaOwners, true},
		{"solana.owners.0.key", LockKeySolanaOwners, true},
		{"solana.crankers", LockKeySolanaCrankers, true},
		{"solana.crankers.0.key", LockKeySolanaCrankers, true},
		// Bootstrap-only keys must never be lockable runtime keys.
		{"port", "", false},
		{"host", "", false},
		{"public_url", "", false},
		{"database.url", "", false},
		{"database.schema", "", false},
		{"redis.url", "", false},
		{"vault.kv_mount", "", false},
		{"email_smtp.host", "", false},
		{"trusted_proxies", "", false},
		{"auth.keys.path", "", false},
	}

	for _, tc := range cases {
		got, ok := CanonicalLockKey(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("CanonicalLockKey(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}

	pins := map[string]LockSource{}
	RecordPin(pins, "captcha.provider", LockSourceCode)
	if pins[LockKeyCaptcha] != LockSourceCode {
		t.Fatalf("want code, got %q", pins[LockKeyCaptcha])
	}
	RecordPin(pins, "captcha.site_key", LockSourceConfigFile)
	if pins[LockKeyCaptcha] != LockSourceConfigFile {
		t.Fatalf("want config_file to beat code, got %q", pins[LockKeyCaptcha])
	}
	RecordPin(pins, "captcha.secret_key", LockSourceSecretFile)
	if pins[LockKeyCaptcha] != LockSourceSecretFile {
		t.Fatalf("want secret_file to beat config_file, got %q", pins[LockKeyCaptcha])
	}
	RecordPin(pins, "captcha.site_key", LockSourceEnv)
	if pins[LockKeyCaptcha] != LockSourceEnv {
		t.Fatalf("want env to beat secret_file, got %q", pins[LockKeyCaptcha])
	}
	// Lower-precedence source must never downgrade a higher-precedence pin.
	RecordPin(pins, "captcha.provider", LockSourceConfigFile)
	if pins[LockKeyCaptcha] != LockSourceEnv {
		t.Fatalf("config_file must not downgrade env, got %q", pins[LockKeyCaptcha])
	}
	if got := LockHint(LockKeyOutboundIPs, LockSourceEnv); got != "Unset OUTBOUND_IPS and restart" {
		t.Fatalf("LockHint(outbound_ips, env) = %q", got)
	}
}

func TestCardVaultPathValidation(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "a..b", "a?x=1", "a#frag", "a%2fb", "a b"} {
		cfg := billing.DefaultConfig()
		cfg.Vault.KVMount = "secret"
		cfg.CardVault = billing.CardVaultConfig{TenantID: bad, KVMount: "secret"}
		if err := validateCardVault(&cfg); err == nil {
			t.Errorf("validateCardVault accepted tenant_id %q", bad)
		}
	}
	for _, bad := range []string{".", "..", "secret/../other", `secret\other`, "secret?x=1", "secret#frag", "secret%20a", "secret a"} {
		cfg := billing.DefaultConfig()
		cfg.CardVault = billing.CardVaultConfig{TenantID: "valid-tenant", KVMount: bad}
		if err := validateCardVault(&cfg); err == nil {
			t.Errorf("validateCardVault accepted kv_mount %q", bad)
		}
	}
	cfg := billing.DefaultConfig()
	cfg.CardVault = billing.CardVaultConfig{TenantID: "valid_tenant-1", KVMount: "secret/cards"}
	if err := validateCardVault(&cfg); err != nil {
		t.Fatalf("validateCardVault rejected valid config: %v", err)
	}
}
