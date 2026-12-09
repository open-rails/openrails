package deploymentdocs

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
)

var safeYAMLPlainScalarRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._/-]*$`)

// ExportYAML renders the effective runtime deployment configuration as valid
// YAML with all secrets stripped. When clean is false, source annotations and
// Vault secret path notes are included as YAML comments.
func (c *Cache) ExportYAML(ctx context.Context, clean bool) ([]byte, error) {
	if c.source.Writable() {
		if err := c.Reload(ctx); err != nil {
			return nil, err
		}
	}
	state := c.snapshotState(ctx)

	c.mu.RLock()
	stored := c.stored
	c.mu.RUnlock()

	sourceOf := func(key string, inVault bool) string {
		if src, ok := c.pins[key]; ok {
			return string(src)
		}
		if inVault {
			return "vault"
		}
		return "default"
	}

	var b bytes.Buffer
	if !clean {
		b.WriteString("# OpenRails effective deployment runtime configuration\n")
		if state.VaultPath != "" {
			fmt.Fprintf(&b, "# Vault path: %s (revision %d)\n", state.VaultPath, state.Revision)
		}
		b.WriteString("# Secrets are omitted from export; manage them in Vault or secret files.\n\n")
	}

	comment := func(src string) string {
		if clean {
			return ""
		}
		return " # source: " + src
	}

	doc := stored.Envelope.Config

	// pci_compliance
	fmt.Fprintf(&b, "pci_compliance: %s%s\n", yamlScalar(string(state.Effective.PCICompliance)), comment(sourceOf(config.LockKeyPCICompliance, doc.PCICompliance != nil)))

	// outbound_ips (only if configured)
	if len(state.Effective.OutboundIPs) > 0 {
		b.WriteString("\noutbound_ips:" + comment(sourceOf(config.LockKeyOutboundIPs, doc.OutboundIPs != nil)) + "\n")
		for _, ip := range state.Effective.OutboundIPs {
			fmt.Fprintf(&b, "  - %s\n", yamlScalar(ip))
		}
	}

	// rate_limits
	b.WriteString("\nrate_limits:\n")
	writeBucket := func(name, lockKey string, rpm int, inVault bool) {
		fmt.Fprintf(&b, "  %s:%s\n", name, comment(sourceOf(lockKey, inVault)))
		fmt.Fprintf(&b, "    requests_per_minute: %d\n", rpm)
	}
	writeBucket("purchase", config.LockKeyRateLimitsPurchase, state.Effective.RateLimits.Purchase.RequestsPerMinute, doc.RateLimits != nil && doc.RateLimits.Purchase != nil)
	writeBucket("payment", config.LockKeyRateLimitsPayment, state.Effective.RateLimits.Payment.RequestsPerMinute, doc.RateLimits != nil && doc.RateLimits.Payment != nil)
	writeBucket("subscribe", config.LockKeyRateLimitsSubscribe, state.Effective.RateLimits.Subscribe.RequestsPerMinute, doc.RateLimits != nil && doc.RateLimits.Subscribe != nil)
	writeBucket("webhook", config.LockKeyRateLimitsWebhook, state.Effective.RateLimits.Webhook.RequestsPerMinute, doc.RateLimits != nil && doc.RateLimits.Webhook != nil)

	// captcha
	b.WriteString("\ncaptcha:" + comment(sourceOf(config.LockKeyCaptcha, doc.Captcha != nil)) + "\n")
	fmt.Fprintf(&b, "  provider: %s\n", yamlScalar(state.Effective.Captcha.Provider))
	fmt.Fprintf(&b, "  site_key: %s\n", yamlScalar(state.Effective.Captcha.SiteKey))
	if !clean && state.Effective.Captcha.SecretKeySet {
		if state.VaultPath != "" {
			fmt.Fprintf(&b, "  # secret_key: stored in Vault at %s\n", state.VaultPath)
		} else {
			b.WriteString("  # secret_key: configured (redacted)\n")
		}
	}

	// card_vault (only if configured)
	if state.Effective.CardVault.TenantID != "" || state.Effective.CardVault.KVMount != "" {
		b.WriteString("\ncard_vault:" + comment(sourceOf(config.LockKeyCardVault, doc.CardVault != nil)) + "\n")
		fmt.Fprintf(&b, "  tenant_id: %s\n", yamlScalar(state.Effective.CardVault.TenantID))
		if state.Effective.CardVault.KVMount != "" {
			fmt.Fprintf(&b, "  kv_mount: %s\n", yamlScalar(state.Effective.CardVault.KVMount))
		}
	}

	// hyperswitch (only if configured)
	if state.Effective.HyperSwitch.APIBaseURL != "" || state.Effective.HyperSwitch.SDKURL != "" {
		b.WriteString("\nhyperswitch:" + comment(sourceOf(config.LockKeyHyperSwitch, doc.HyperSwitch != nil)) + "\n")
		fmt.Fprintf(&b, "  api_base_url: %s\n", yamlScalar(state.Effective.HyperSwitch.APIBaseURL))
		fmt.Fprintf(&b, "  sdk_url: %s\n", yamlScalar(state.Effective.HyperSwitch.SDKURL))
	}

	// solana
	if len(state.Effective.Solana.Owners) > 0 || len(state.Effective.Solana.Crankers) > 0 {
		b.WriteString("\nsolana:\n")
		writeKeyList := func(name, lockKey string, inVault bool, list []billing.EffectiveSolanaCranker) {
			if len(list) == 0 {
				return
			}
			b.WriteString("  " + name + ":" + comment(sourceOf(lockKey, inVault)) + "\n")
			for _, k := range list {
				fmt.Fprintf(&b, "    - mode: %s\n", yamlScalar(k.Mode))
				switch k.Mode {
				case config.CrankerVaultTransit:
					fmt.Fprintf(&b, "      key: %s\n", yamlScalar(k.Key))
					if !clean && k.PublicKey != "" {
						fmt.Fprintf(&b, "      # public_key: %s\n", k.PublicKey)
					}
				case config.CrankerLocalKeypair:
					if !clean {
						if state.VaultPath != "" {
							fmt.Fprintf(&b, "      # public_key: %s; private_key stored in Vault at %s\n", k.PublicKey, state.VaultPath)
						} else {
							fmt.Fprintf(&b, "      # public_key: %s; private_key redacted\n", k.PublicKey)
						}
					}
					b.WriteString("      private_key: \"\"\n")
				}
			}
		}
		writeKeyList("owners", config.LockKeySolanaOwners, doc.Solana != nil && doc.Solana.Owners != nil, state.Effective.Solana.Owners)
		writeKeyList("crankers", config.LockKeySolanaCrankers, doc.Solana != nil && doc.Solana.Crankers != nil, state.Effective.Solana.Crankers)
	}

	return b.Bytes(), nil
}

func yamlScalar(s string) string {
	if !safeYAMLPlainScalarRe.MatchString(s) {
		return strconv.Quote(s)
	}
	switch strings.ToLower(s) {
	case "true", "false", "null", "yes", "no", "on", "off", "y", "n":
		return strconv.Quote(s)
	}
	return s
}
