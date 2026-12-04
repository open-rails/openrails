package openrails

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
)

// Config is the engine's settings, billing.Config: plain data. Everything
// that reaches outside the process is in Deps. New fills a setting left zero
// from DefaultConfig.
type Config = billing.Config

// DefaultConfig is every engine setting's default, the value New gives a
// setting left zero.
func DefaultConfig() Config { return billing.DefaultConfig() }

// ParseMerchantDocument reads a merchant's document from YAML: a required
// slug and the configuration beside it. A stale or retired field (card_vault,
// charge_psps) is dropped and named in ignored ("path: why") for the host to
// log; a field that nearly spells a key ("did you mean") refuses the
// document. A MerchantDeclaration's Issuer and Tenants are set in code.
func ParseMerchantDocument(raw []byte) (merchant billing.MerchantDocument, ignored []string, err error) {
	return config.ParseMerchantDocument(raw)
}
