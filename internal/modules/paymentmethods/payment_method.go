package paymentmethods

import (
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/internal/db/models"
)

var (
	ErrPaymentMethodNotFound     = errors.New("payment method not found")
	ErrPaymentMethodAccessDenied = errors.New("payment method access denied")

	// ErrPaymentMethodsUnsupportedOnRail marks a rail without first-party
	// payment-method CRUD: an unsupported surface, never "PSP is not
	// configured", which sends the operator hunting for credentials.
	ErrPaymentMethodsUnsupportedOnRail = errors.New("payment methods are not managed by OpenRails on this rail")
)

// RailPaymentMethodsUnsupported builds the honest per-rail refusal, naming
// where the instrument actually lives.
func RailPaymentMethodsUnsupported(rail string) error {
	var where string
	switch strings.ToLower(strings.TrimSpace(rail)) {
	case string(models.RailStripe):
		where = "Stripe owns the instrument: cards are added and removed through Stripe Checkout and the Stripe Billing Portal"
	case string(models.RailCCBill):
		where = "CCBill owns the vault: instruments are managed on CCBill's own consumer surfaces"
	case string(models.RailSolana):
		where = "a Solana wallet is not a stored instrument; there is nothing for OpenRails to vault"
	default:
		where = "OpenRails holds no instrument vault for this rail"
	}
	return fmt.Errorf("%w: rail %q — %s", ErrPaymentMethodsUnsupportedOnRail, rail, where)
}
