package config

import (
	"maps"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
)

// LockSource names the configuration layer that pinned a deployment setting.
type LockSource string

const (
	LockSourceCode       LockSource = "code"
	LockSourceConfigFile LockSource = "config_file"
	LockSourceSecretFile LockSource = "secret_file"
	LockSourceEnv        LockSource = "env"
)

// Canonical runtime lock keys: each corresponds to a leaf, per-bucket, section,
// or slice lock in Vault deployment configuration.
const (
	LockKeyPCICompliance       = "pci_compliance"
	LockKeyOutboundIPs         = "outbound_ips"
	LockKeyRateLimitsPurchase  = "rate_limits.purchase"
	LockKeyRateLimitsPayment   = "rate_limits.payment"
	LockKeyRateLimitsSubscribe = "rate_limits.subscribe"
	LockKeyRateLimitsWebhook   = "rate_limits.webhook"
	LockKeyCaptcha             = "captcha"
	LockKeyCardVault           = "card_vault"
	LockKeyHyperSwitch         = "hyperswitch"
	LockKeySolanaOwners        = "solana.owners"
	LockKeySolanaCrankers      = "solana.crankers"
)

// AllRuntimeLockKeys lists every canonical runtime lock key in deterministic order.
var AllRuntimeLockKeys = []string{
	LockKeyCaptcha,
	LockKeyCardVault,
	LockKeyHyperSwitch,
	LockKeyOutboundIPs,
	LockKeyPCICompliance,
	LockKeyRateLimitsPayment,
	LockKeyRateLimitsPurchase,
	LockKeyRateLimitsSubscribe,
	LockKeyRateLimitsWebhook,
	LockKeySolanaCrankers,
	LockKeySolanaOwners,
}

// LockPrecedence returns the relative precedence of a lock source:
// env > secret_file > config_file > code.
func LockPrecedence(src LockSource) int {
	switch src {
	case LockSourceEnv:
		return 4
	case LockSourceSecretFile:
		return 3
	case LockSourceConfigFile:
		return 2
	case LockSourceCode:
		return 1
	default:
		return 0
	}
}

// ParseLockSource normalizes a lock source string; unknown values return "".
func ParseLockSource(raw string) LockSource {
	switch LockSource(strings.ToLower(strings.TrimSpace(raw))) {
	case LockSourceEnv:
		return LockSourceEnv
	case LockSourceSecretFile:
		return LockSourceSecretFile
	case LockSourceConfigFile:
		return LockSourceConfigFile
	case LockSourceCode:
		return LockSourceCode
	default:
		return ""
	}
}

// CanonicalLockKey maps a dotted config key (as produced by koanf or YAML) to
// its canonical runtime lock key. Bootstrap-only keys return ("", false).
func CanonicalLockKey(rawKey string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(rawKey))
	switch {
	case key == LockKeyPCICompliance:
		return LockKeyPCICompliance, true
	case key == LockKeyOutboundIPs || strings.HasPrefix(key, LockKeyOutboundIPs+"."):
		return LockKeyOutboundIPs, true
	case key == LockKeyRateLimitsPurchase || strings.HasPrefix(key, LockKeyRateLimitsPurchase+"."):
		return LockKeyRateLimitsPurchase, true
	case key == LockKeyRateLimitsPayment || strings.HasPrefix(key, LockKeyRateLimitsPayment+"."):
		return LockKeyRateLimitsPayment, true
	case key == LockKeyRateLimitsSubscribe || strings.HasPrefix(key, LockKeyRateLimitsSubscribe+"."):
		return LockKeyRateLimitsSubscribe, true
	case key == LockKeyRateLimitsWebhook || strings.HasPrefix(key, LockKeyRateLimitsWebhook+"."):
		return LockKeyRateLimitsWebhook, true
	case key == LockKeyCaptcha || strings.HasPrefix(key, LockKeyCaptcha+"."):
		return LockKeyCaptcha, true
	case key == LockKeyCardVault || strings.HasPrefix(key, LockKeyCardVault+"."):
		return LockKeyCardVault, true
	case key == LockKeyHyperSwitch || strings.HasPrefix(key, LockKeyHyperSwitch+"."):
		return LockKeyHyperSwitch, true
	case key == LockKeySolanaOwners || strings.HasPrefix(key, LockKeySolanaOwners+"."):
		return LockKeySolanaOwners, true
	case key == LockKeySolanaCrankers || strings.HasPrefix(key, LockKeySolanaCrankers+"."):
		return LockKeySolanaCrankers, true
	default:
		return "", false
	}
}

// RecordPin records a pin for rawKey at src in pins, keeping the highest
// precedence source when multiple layers pin the same canonical lock key.
func RecordPin(pins map[string]LockSource, rawKey string, src LockSource) {
	if pins == nil || LockPrecedence(src) == 0 {
		return
	}
	canon, ok := CanonicalLockKey(rawKey)
	if !ok {
		return
	}
	if prev, exists := pins[canon]; !exists || LockPrecedence(src) >= LockPrecedence(prev) {
		pins[canon] = src
	}
}

// ClonePins returns a normalized copy of pins containing only recognized
// canonical runtime lock keys and valid sources.
func ClonePins(in map[string]LockSource) map[string]LockSource {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]LockSource, len(in))
	for k, src := range in {
		RecordPin(out, k, src)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ParsePins converts a string-keyed map (from public embedded/server config) into
// typed LockSource pins.
func ParsePins(in map[string]string) map[string]LockSource {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]LockSource, len(in))
	for k, raw := range in {
		if src := ParseLockSource(raw); src != "" {
			RecordPin(out, k, src)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// PinsToStrings converts typed pins to plain string values for public config structs.
func PinsToStrings(in map[string]LockSource) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for _, k := range slices.Sorted(maps.Keys(in)) {
		if src := in[k]; src != "" {
			out[k] = string(src)
		}
	}
	return out
}

// LockHint produces an operator-facing hint explaining how to unlock key.
func LockHint(key string, src LockSource) string {
	switch src {
	case LockSourceConfigFile:
		return "Remove " + key + " from config.yaml and restart"
	case LockSourceSecretFile:
		return "Remove the " + envHintForLockKey(key) + " secret file and restart"
	case LockSourceEnv:
		return "Unset " + envHintForLockKey(key) + " and restart"
	case LockSourceCode:
		return "Pinned in application Go configuration"
	default:
		return ""
	}
}

func envHintForLockKey(key string) string {
	switch key {
	case LockKeyCaptcha:
		return "CAPTCHA_*"
	case LockKeyCardVault:
		return "CARD_VAULT_*"
	case LockKeyHyperSwitch:
		return "HYPERSWITCH_*"
	default:
		return strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
	}
}

// LocksView converts internal pins into the public wire lock map.
func LocksView(pins map[string]LockSource) map[string]billing.DeploymentConfigLock {
	out := make(map[string]billing.DeploymentConfigLock, len(pins))
	for k, src := range pins {
		out[k] = billing.DeploymentConfigLock{
			Source: string(src),
			Hint:   LockHint(k, src),
		}
	}
	return out
}
