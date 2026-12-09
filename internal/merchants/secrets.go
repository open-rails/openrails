// Package merchants implements merchant provisioning, lifecycle, PSPs and
// custodians, and webhook routing. A merchant's identity is a Postgres row; its
// configuration, credentials included, is its documents in a file or Vault
// (internal/merchantdocs), which this package joins with the identities history
// points at.
package merchants

import (
	"slices"
	"strings"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// NormalizePSPSecretKey canonicalizes manifest/admin secret keys for
// a PSP against the rail's registry-declared slots. It
// deliberately returns key fragments, not legacy broad merchant secret names.
func NormalizePSPSecretKey(rail, key string) (string, error) {
	rail = normalizeProviderSecretType(rail)
	key = strings.ToLower(strings.TrimSpace(key))
	if k, ok := rails.CredentialKeyFor(models.Rail(rail), key); ok {
		return k.Name, nil
	}
	if rail == string(models.RailCCBill) {
		if subacc, ok := rails.ParseCCBillSubaccountSaltKey(key); ok {
			return rails.CCBillSubaccountSaltKey(subacc), nil
		}
	}
	return "", apperr.Invalidf("unknown PSP secret %s.%s", rail, key)
}

func normalizeProviderSecretType(rail string) string {
	return strings.ToLower(strings.TrimSpace(rail))
}

// normalizePSPEnvironment is a PSP's declared environment, or "" when rail
// has no such environment. Never defaulted.
func normalizePSPEnvironment(rail, environment string) string {
	e := strings.ToLower(strings.TrimSpace(environment))
	if slices.Contains(rails.Environments(models.Rail(rail)), e) {
		return e
	}
	return ""
}

// normalizeCustodianEnvironment is a custodian's money class, or "" when it
// is none: live or test.
func normalizeCustodianEnvironment(environment string) string {
	switch e := strings.ToLower(strings.TrimSpace(environment)); e {
	case config.ClassLive, config.ClassTest:
		return e
	default:
		return ""
	}
}
