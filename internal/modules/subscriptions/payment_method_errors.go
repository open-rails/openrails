package subscriptions

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ErrPaymentSourceSwapInProgress refuses a card change of a subscription
// while another is unresolved (provider_intents_open_payment_source_update_key).
var ErrPaymentSourceSwapInProgress = apperr.New(http.StatusConflict, billing.CodeResourceConflict,
	"another card change of this subscription is still in progress; read the subscription before trying again")

// ErrPaymentMethodSameVault refuses repointing an NMI subscription at another
// card of the vault it already bills: NMI charges the vault's primary card.
var ErrPaymentMethodSameVault = apperr.New(http.StatusConflict, billing.CodePaymentMethodSameVault,
	"this card is stored in the same provider vault the subscription already bills; save it as a new payment method to use it")
