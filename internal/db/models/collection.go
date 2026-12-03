package models

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// PurchaseKind is the offer category used by processor routing policies.
// Collections themselves pay invoices and checkout sessions and carry no mode.
type PurchaseKind string

const (
	PurchaseOneOff       PurchaseKind = "one_off"
	PurchaseSubscription PurchaseKind = "subscription"
)

// Collection statuses: a collection is a provider operation
// (provider_intents.status). A payment page or wallet waits in
// OperationRequiresAction; the runner owns the other unfinished statuses.
const (
	OperationRequiresAction = "requires_action"
	OperationSucceeded      = "succeeded"
	OperationFailed         = "failed_terminal"
	OperationExpired        = "expired"
)

// The collections no runner executes: the customer pays on a provider's page
// or from a wallet, and the provider's answer settles them.
const (
	CollectionStripeCheckout = "stripe_checkout"
	CollectionCCBillFlexForm = "ccbill_flexform"
	CollectionSolanaPay      = "solana_pay"
)

// Collection is a provider operation that pays one invoice or checkout
// session: its payable, terms, status and page or wallet state.
type Collection struct {
	ID         uuid.UUID `json:"id"`
	CustomerID uuid.UUID `json:"customer_id,omitempty"`

	InvoiceID         *uuid.UUID `json:"invoice_id,omitempty"`
	CheckoutSessionID *uuid.UUID `json:"checkout_session_id,omitempty"`

	IntentType string `json:"intent_type"`
	Rail       Rail   `json:"rail"`
	Status     string `json:"status"`

	Amount   *int64  `json:"amount"`
	Currency *string `json:"currency"`

	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Reference *string    `json:"reference,omitempty"`

	TransactionID *string    `json:"transaction_id,omitempty"`
	PaymentID     *uuid.UUID `json:"payment_id,omitempty"`

	RailState map[string]any `json:"rail_state,omitempty"`

	// PspID is the PSP the collection pays through, so provider pages are
	// never confused across accounts.
	PspID     uuid.UUID `json:"psp_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// PSP routing policy sources: the trace names who decided.
const (
	// PSPRoutingPolicyExplicit: the request named the PSP. Honoured
	// verbatim — an explicitly named processor is NEVER silently switched,
	// because the browser has already committed to that rail's flow.
	PSPRoutingPolicyExplicit = "explicit"
	// PSPRoutingPolicyMerchant: a declared merchant routing rule matched.
	PSPRoutingPolicyMerchant = "merchant"
	// PSPRoutingPolicyDefault: no policy declared (or none matched) — the
	// built-in preference order decided.
	PSPRoutingPolicyDefault = "default"
)

// PSP routing skip classes: why a candidate ahead of the winner was
// passed over. Pre-charge availability only: a decline never re-routes.
const (
	// PSPRoutingSkipUnknownSelector: not a declared PSP key or rail kind.
	PSPRoutingSkipUnknownSelector = "unknown_selector"
	// PSPRoutingSkipAmbiguousSelector: a bare rail kind with more than one
	// armed PSP; the selector must name the PSP key.
	PSPRoutingSkipAmbiguousSelector = "ambiguous_selector"
	// PSPRoutingSkipNotArmed: no active non-archived psps row.
	PSPRoutingSkipNotArmed = "not_armed"
	// PSPRoutingSkipCredentialsMissing: armed, but the credentials the rail
	// needs to charge are absent or malformed.
	PSPRoutingSkipCredentialsMissing = "credentials_missing"
	// PSPRoutingSkipLinkMissing: the price has no object this PSP sells it
	// through: a CCBill FlexForm, a Solana plan.
	PSPRoutingSkipLinkMissing = "link_missing"
	// PSPRoutingSkipNotSoldVia: the price's sell_via leaves out this PSP's
	// method (card, solana).
	PSPRoutingSkipNotSoldVia = "not_sold_via"
	// PSPRoutingSkipNotTakingNewPayments: the PSP's Takes new payments is
	// off.
	PSPRoutingSkipNotTakingNewPayments = "not_taking_new_payments"
	// PSPRoutingSkipProviderPrice: a provider price, which sells only through
	// its own provider and only when that provider still sells new (CCBill).
	PSPRoutingSkipProviderPrice = "provider_price"
	// PSPRoutingSkipModeUnsupported: the rail cannot serve this checkout
	// mode for this price: the rail registry says it cannot make this kind of
	// new sale (CCBill new subscriptions, any trial first phase).
	PSPRoutingSkipModeUnsupported = "mode_unsupported"
	// PSPRoutingSkipCurrencyUnsupported means this rail cannot charge the price denomination.
	PSPRoutingSkipCurrencyUnsupported = "currency_unsupported"
	// PSPRoutingSkipPostureDisarmed: the PSP's credentials failed their
	// posture verification, so its mutations are refused.
	PSPRoutingSkipPostureDisarmed = "posture_disarmed"
	// PSPRoutingSkipServiceUnavailable: the runtime service backing the
	// rail is not wired in this deployment.
	PSPRoutingSkipServiceUnavailable = "service_unavailable"
	// PSPRoutingSkipResolveFailed: the selector could not be resolved at
	// all (backend error). Fail closed: skip, never guess.
	PSPRoutingSkipResolveFailed = "resolve_failed"
)

// ValidateTerms checks the collection's payable and frozen terms.
func (s *Collection) ValidateTerms() error {
	if s == nil || (s.InvoiceID == nil) == (s.CheckoutSessionID == nil) ||
		(s.InvoiceID != nil && *s.InvoiceID == uuid.Nil) || (s.CheckoutSessionID != nil && *s.CheckoutSessionID == uuid.Nil) {
		return fmt.Errorf("collection needs exactly one payable")
	}
	if s.Amount == nil || s.Currency == nil || strings.TrimSpace(*s.Currency) == "" || s.PspID == uuid.Nil || s.CustomerID == uuid.Nil {
		return fmt.Errorf("collection requires its customer, PSP, amount and currency")
	}
	return nil
}
