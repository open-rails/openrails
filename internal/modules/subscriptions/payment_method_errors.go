package subscriptions

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ErrPaymentMethodSameVault refuses repointing an NMI subscription at another
// card of the vault it already bills: NMI charges the vault's primary card.
var ErrPaymentMethodSameVault = apperr.New(http.StatusConflict, billing.CodePaymentMethodSameVault,
	"this card is stored in the same provider vault the subscription already bills; save it as a new payment method to use it")
