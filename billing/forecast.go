package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// ForecastCategory is what a forecast item does.
type ForecastCategory string

const (
	// ForecastCharge moves a customer's money: a renewal, a retry, a
	// recovery, a usage collection or an on-chain pull.
	ForecastCharge ForecastCategory = "charge"
	// ForecastEnd ends a subscription.
	ForecastEnd ForecastCategory = "end"
	// ForecastProviderWrite changes something at a provider without moving
	// money: a schedule's delete or pause, a card vaulted, a refund's
	// instruction.
	ForecastProviderWrite ForecastCategory = "provider_write"
	// ForecastMessage sends a customer a message.
	ForecastMessage ForecastCategory = "message"
	// ForecastChange changes a subscription without ending it: a read of
	// its provider puts it unverified, or it waits for a new card.
	ForecastChange ForecastCategory = "change"
)

// ForecastCategories are the categories, in the order a forecast lists them.
func ForecastCategories() []ForecastCategory {
	return []ForecastCategory{ForecastCharge, ForecastEnd, ForecastProviderWrite, ForecastMessage, ForecastChange}
}

// ForecastParams asks for a forecast at At; none is now.
type ForecastParams struct {
	At *time.Time `form:"at"`
}

// ForecastControls are a merchant's controls as they stand, beside the ones
// a forecast assumes (writes full, rebills released, destructive actions
// armed). BookArmed false is a copy of the billing book, which writes nothing
// whatever its controls.
type ForecastControls struct {
	Writes           string `json:"writes"`
	RebillsHeld      bool   `json:"rebills_held"`
	DestructiveArmed bool   `json:"destructive_armed"`
	BookArmed        bool   `json:"book_armed"`
}

// ForecastPaymentMethod is the card or wallet a charge would use.
type ForecastPaymentMethod struct {
	ID     *PaymentMethodID `json:"id"`
	Brand  *string          `json:"brand"`
	Last4  *string          `json:"last4"`
	Wallet *string          `json:"wallet"`
}

// ForecastItem is one thing OpenRails would do. Kind names it within its
// category (for a charge: engine_renewal, engine_retry, nmi_recovery,
// usage_collection, invoice_collection (a merchant invoice charged
// automatically) or solana_pull; for a provider write and a queued charge:
// its operation type; for a message: its event type). At is when it is due.
// Intent is the queued operation it is, when it is one already. Held is what
// would still stop it with the merchant's controls open (a record its
// provider must be read for first, a PSP that does not arm, a message the
// merchant turned off); null when it would happen. Blockers are the
// merchant's controls that hold it now.
type ForecastItem struct {
	Category       ForecastCategory       `json:"category"`
	Kind           string                 `json:"kind"`
	Reason         string                 `json:"reason"`
	At             time.Time              `json:"at"`
	CustomerID     *CustomerID            `json:"customer_id"`
	SubscriptionID *SubscriptionID        `json:"subscription_id"`
	PSPID          *PSPID                 `json:"psp_id"`
	Rail           *Rail                  `json:"rail"`
	Amount         *int64                 `json:"amount,string"`
	Currency       *catalog.Currency      `json:"currency"`
	PaymentMethod  *ForecastPaymentMethod `json:"payment_method"`
	Intent         *ProviderIntentID      `json:"intent"`
	Held           *string                `json:"held"`
	Blockers       []PendingActionBlocker `json:"blockers"`
}

// ForecastTotal counts one category's items that would happen; a charge's
// are per currency, with their Amount.
type ForecastTotal struct {
	Category ForecastCategory  `json:"category"`
	Count    int               `json:"count"`
	Currency *catalog.Currency `json:"currency"`
	Amount   *int64            `json:"amount,string"`
}

// Forecast is everything OpenRails would do for the merchant at At were its
// writes full, its rebills released and its destructive actions armed,
// computed from its current data without writing anything: what the billing
// pass would decide and the provider operations already queued.
type Forecast struct {
	At       time.Time        `json:"at"`
	Controls ForecastControls `json:"controls"`
	Items    []ForecastItem   `json:"items"`
	Totals   []ForecastTotal  `json:"totals"`
}
