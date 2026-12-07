package config

import (
	"fmt"
	"path"
	"strings"
	"unicode"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
)

// PlatformCustodianKey is the custodian key of a merchant's identity in the
// platform vault; no merchant custodian takes it.
const PlatformCustodianKey = models.CustodianPlatform

// ValidCardVaultTenantID reports whether tenantID is a safe single path segment
// for Vault/custodian partitioning (non-empty, not "." or "..", and free of
// path separators, query/fragment/escape characters, control runes, or spaces).
func ValidCardVaultTenantID(tenantID string) bool {
	if tenantID == "" || tenantID == "." || tenantID == ".." || strings.Contains(tenantID, "..") {
		return false
	}
	return !strings.ContainsFunc(tenantID, func(r rune) bool {
		return r == '/' || r == '\\' || r == '?' || r == '#' || r == '%' || unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

// ValidVaultPath reports whether p (already trimmed of leading/trailing '/') is
// a clean, relative Vault mount or prefix path without ".", "..", backslashes,
// URL metacharacters, control characters, or whitespace.
func ValidVaultPath(p string) bool {
	if p == "" || p == "." || p == ".." || path.Clean(p) != p || strings.Contains(p, "..") {
		return false
	}
	return !strings.ContainsFunc(p, func(r rune) bool {
		return r == '\\' || r == '?' || r == '#' || r == '%' || unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func validateCardVault(cfg *billing.Config) error {
	if cfg == nil || cfg.CardVault == (billing.CardVaultConfig{}) {
		return nil
	}
	v := cfg.CardVault
	if !ValidCardVaultTenantID(v.TenantID) {
		return fmt.Errorf("card_vault.tenant_id %q: must be the vendor's tenant id, a single safe path segment without spaces, /, \\, ?, #, %%, or ..", v.TenantID)
	}
	mount, err := CardVaultKVMount(cfg)
	if err != nil {
		return err
	}
	if mount == "" {
		return fmt.Errorf("card_vault needs card_vault.kv_mount or vault.kv_mount: its keys are in Vault")
	}
	return nil
}

// CardVaultKVMount selects the platform credential store without changing
// where merchant configuration lives.
func CardVaultKVMount(cfg *billing.Config) (string, error) {
	if cfg == nil || cfg.CardVault == (billing.CardVaultConfig{}) {
		return "", nil
	}
	if raw := cfg.CardVault.KVMount; raw != "" {
		mount := strings.Trim(strings.TrimSpace(raw), "/")
		if !ValidVaultPath(mount) {
			return "", fmt.Errorf("card_vault.kv_mount %q must be a plain Vault path", raw)
		}
		return mount, nil
	}
	return MerchantConfigKVMount(cfg), nil
}

// PlatformCustodianAccountID is a merchant's identity in the platform vault:
// the tenant and the merchant's partition.
func PlatformCustodianAccountID(v *billing.CardVaultConfig, merchant uuid.UUID) string {
	return v.TenantID + "/" + merchant.String()
}
