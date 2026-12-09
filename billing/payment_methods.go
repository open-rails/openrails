package billing

import "time"

// PaymentMethodListParams pages a customer's saved cards, newest first. IDs
// instead reads 1 to MaxBatchItems of the customer's named cards in one page;
// unknown ones are absent.
type PaymentMethodListParams struct {
	PageRequest
	IDs []PaymentMethodID `form:"ids,comma"`
}

// PaymentMethodStatus is where a saved card stands. Only an active card is
// charged; the others are final.
type PaymentMethodStatus string

const (
	// PaymentMethodRequiresAction is a card being saved: the customer
	// completes the bank's authentication (NextAction), then confirms.
	PaymentMethodRequiresAction PaymentMethodStatus = "requires_action"
	PaymentMethodActive         PaymentMethodStatus = "active"
	// PaymentMethodClosed: the bank closed the account. Subscriptions it paid
	// wait for another card; none is canceled because of it.
	PaymentMethodClosed PaymentMethodStatus = "closed"
	// PaymentMethodReplaced: another payment method took its place.
	PaymentMethodReplaced PaymentMethodStatus = "replaced"
	PaymentMethodRemoved  PaymentMethodStatus = "removed"
	// PaymentMethodDisputed: a charge to it was charged back, so it is never
	// charged again. Subscriptions it paid wait for another card.
	PaymentMethodDisputed PaymentMethodStatus = "disputed"
)

// PaymentMethodErasedBy identifies who initiated a card's confirmed erasure.
type PaymentMethodErasedBy string

const (
	PaymentMethodErasedByCustomer  PaymentMethodErasedBy = "customer"
	PaymentMethodErasedByStaff     PaymentMethodErasedBy = "staff"
	PaymentMethodErasedByRetention PaymentMethodErasedBy = "retention"
	PaymentMethodErasedByProvider  PaymentMethodErasedBy = "provider"
	PaymentMethodErasedByPurge     PaymentMethodErasedBy = "purge"
)

// PaymentMethodErasureReason explains why a card credential was erased from its vault.
type PaymentMethodErasureReason string

const (
	PaymentMethodErasureReasonOwnerRequest     PaymentMethodErasureReason = "owner_request"
	PaymentMethodErasureReasonClosed           PaymentMethodErasureReason = "closed"
	PaymentMethodErasureReasonCompromised      PaymentMethodErasureReason = "compromised"
	PaymentMethodErasureReasonExpired          PaymentMethodErasureReason = "expired"
	PaymentMethodErasureReasonMerchantPurge    PaymentMethodErasureReason = "merchant_purge"
	PaymentMethodErasureReasonProviderDetached PaymentMethodErasureReason = "provider_detached"
)

// PaymentMethod is the card account a customer chose. Its issuer may reissue
// it (a new number, expiry or brand) under the same payment method; a card
// the customer enters is a new one. PSPID names the PSP whose own vault holds
// it, the only PSP that charges it; null for a neutral vault's card (any PSP
// of the merchant its vault reaches charges it).
type PaymentMethod struct {
	ID         PaymentMethodID     `json:"id"`
	CustomerID CustomerID          `json:"customer_id"`
	Rail       Rail                `json:"rail"`
	PSPID      *PSPID              `json:"psp_id"`
	Status     PaymentMethodStatus `json:"status"`
	// SyncStatus is whether the stored card has been confirmed against its PSP,
	// orthogonal to Status.
	SyncStatus RecordSyncStatus `json:"sync_status"`
	// NextAction is the bank's authentication of a card being saved, while
	// Status is requires_action; read it from the save or its confirm.
	NextAction *NextAction `json:"next_action"`
	// ReplacedBy is the payment method that replaced this one.
	ReplacedBy *PaymentMethodID `json:"replaced_by"`
	// Card is the card as its issuer last reported it.
	Card           *CardDetails        `json:"card"`
	BillingDetails *BillingDetails     `json:"billing_details"`
	Health         PaymentMethodHealth `json:"health"`
	// ContactCardholderAt is when the issuer last asked the cardholder to
	// contact it; the card still pays until it says more.
	ContactCardholderAt *time.Time `json:"contact_cardholder_at"`
	// Reusable: the customer keeps the card for one-click buys (an active
	// card_on_file mandate).
	Reusable bool `json:"reusable"`
	// DefaultEligible: making the card a default would be accepted: it can be
	// charged now, its rail charges saved cards, and it carries an agreement a
	// new default can cite.
	DefaultEligible bool `json:"default_eligible"`
	// Mandates are the agreements the card carries, newest first: on the
	// admin read every one, ended included (evidence for disputes); on the
	// customer's own, those that can still authorize a charge. One that
	// requires reconsent waits for the customer's fresh consent.
	Mandates []Mandate `json:"mandates"`
	// Subscriptions are the subscriptions the card pays: as their own card,
	// or as the default they follow.
	Subscriptions []PaymentMethodSubscription `json:"subscriptions"`
	// Default: the card is the customer's default (PUT
	// /me/default-payment-method).
	Default bool `json:"default"`
	// ErasedAt is when the card's credential was confirmed erased from its
	// vault; null while the vault may still hold it. Populated on admin views.
	ErasedAt *time.Time `json:"erased_at"`
	// ErasedBy names who initiated the confirmed erasure. Populated on admin
	// views when ErasedAt is set.
	ErasedBy *PaymentMethodErasedBy `json:"erased_by"`
	// ErasureReason explains why the card's credential was erased. Populated
	// on admin views when ErasedAt is set.
	ErasureReason *PaymentMethodErasureReason `json:"erasure_reason"`
	CreatedAt     time.Time                   `json:"created_at"`
}

// PaymentMethodSubscription is a subscription a card pays.
type PaymentMethodSubscription struct {
	ID          SubscriptionID `json:"id"`
	DisplayName string         `json:"display_name"`
	CreatedAt   time.Time      `json:"created_at"`
}

// CardExpiryStatus is where a card stands against its expiry.
type CardExpiryStatus string

const (
	CardExpiryValid        CardExpiryStatus = "valid"
	CardExpiryExpiringSoon CardExpiryStatus = "expiring_soon"
	CardExpiryExpired      CardExpiryStatus = "expired"
)

// ChargeOutcome is how a card's most recent charge ended.
type ChargeOutcome string

const (
	ChargeSucceeded ChargeOutcome = "succeeded"
	ChargeFailed    ChargeOutcome = "failed"
)

// PaymentMethodHealth is derived when read: the card's expiry and its most
// recent charge. Active is false when the card expired or that charge failed.
type PaymentMethodHealth struct {
	// ExpiryStatus is null when the expiry is unknown.
	ExpiryStatus      *CardExpiryStatus `json:"expiry_status"`
	LastChargedAt     *time.Time        `json:"last_charged_at"`
	LastChargeOutcome *ChargeOutcome    `json:"last_charge_outcome"`
	Active            bool              `json:"active"`
}

// BillingDetails is who the card bills and where.
type BillingDetails struct {
	Name    *string         `json:"name"`
	Email   *string         `json:"email"`
	Phone   *string         `json:"phone"`
	Address *BillingAddress `json:"address"`
}

// BillingAddress is a card's billing address; Country is ISO 3166-1 alpha-2.
type BillingAddress struct {
	Line1      *string `json:"line1"`
	Line2      *string `json:"line2"`
	City       *string `json:"city"`
	State      *string `json:"state"`
	PostalCode *string `json:"postal_code"`
	Country    *string `json:"country"`
}

// CardDetails is a card's display facts, the one card shape of the API: never
// the number or the security code. A fact the provider did not report is
// null. Brand is lower case (visa, mastercard, amex, ...); ExpMonth is 1-12
// and ExpYear four digits, and the card is valid through the end of that
// month.
type CardDetails struct {
	Brand    *string `json:"brand"`
	Last4    *string `json:"last4"`
	ExpMonth *int    `json:"exp_month"`
	ExpYear  *int    `json:"exp_year"`
}

// CreatePaymentMethodParams saves a card with the PSP PSPID in one call: the
// single-use token of the PSP's own card fields (an NMI Collect.js token, a
// Stripe pm_ from Elements), or, when deployment pci_compliance is saq_d on a
// supported non-custodial PSP, the card itself (Card). OpenRails reads the
// saved card's display facts from the provider. When the bank asks for 3-D
// Secure the method answers requires_action with a next_action; POST
// /v1/me/payment-methods/{id}/confirm finishes it. For HyperSwitch custody,
// omit Token and Card and supply Idempotency-Key: the pending method returns
// a capture next_action for vendor-owned fields. Confirm with the vendor
// session token; saving the method never charges it. For platform custody,
// Token is a Basis Theory token intent from this merchant's card fields. NMI
// verifies it without collecting money; retries recover the same saved card.
type CreatePaymentMethodParams struct {
	PSPID          PSPID           `json:"psp_id"`
	Token          string          `json:"token,omitempty"`
	Card           *Card           `json:"card,omitempty"`
	BillingDetails *BillingDetails `json:"billing_details,omitempty"`
}

// UpdatePaymentMethodParams edits a saved card in place: its expiry (both
// fields together), its billing details, and whether it is kept for one-click
// buys. An absent field is unchanged; the card number never changes, so a new
// card is a new payment method.
type UpdatePaymentMethodParams struct {
	ExpMonth       *int            `json:"exp_month,omitempty"`
	ExpYear        *int            `json:"exp_year,omitempty"`
	BillingDetails *BillingDetails `json:"billing_details,omitempty"`
	Reusable       *bool           `json:"reusable,omitempty"`
}

// PaymentMethodRemoval is a card removal OpenRails accepted but its provider
// has not confirmed: error.metadata.removal of a 503 service_unavailable
// answer to a payment-method DELETE. The card stays listed and unusable.
// Reference is the operation, the id support resolves.
type PaymentMethodRemoval struct {
	Status    PaymentMethodRemovalStatus `json:"status"`
	Reference ProviderOperationID        `json:"reference"`
}

// PaymentMethodRemovalStatus is who finishes an unconfirmed card removal.
type PaymentMethodRemovalStatus string

const (
	// PaymentMethodRemovalPending: it runs by itself once what holds it (the
	// merchant's writes, its PSP's credentials) is fixed; retrying the
	// removal may also confirm it.
	PaymentMethodRemovalPending PaymentMethodRemovalStatus = "pending"
	// PaymentMethodRemovalNeedsSupport: a retry cannot; support finishes it.
	PaymentMethodRemovalNeedsSupport PaymentMethodRemovalStatus = "needs_support"
)

// Default payment method codes.
const (
	// CodeDefaultPaymentMethodRequired: the customer has no default card
	// (400).
	CodeDefaultPaymentMethodRequired ErrorCode = "default_payment_method_required"
	// CodeDefaultPaymentMethodInvalid: the card cannot be the customer's
	// default (400).
	CodeDefaultPaymentMethodInvalid ErrorCode = "default_payment_method_invalid"
)

// CodeBillingDetailsRequired: a billing detail the merchant's
// checkout.billing_fields require of a new card is missing (400); param
// names it.
const CodeBillingDetailsRequired ErrorCode = "billing_details_required"

// SetDefaultPaymentMethodParams makes a saved card the customer's default: it
// collects their usage invoices in every fiat currency and pays every card
// subscription without a card of its own.
type SetDefaultPaymentMethodParams struct {
	PaymentMethodID PaymentMethodID `json:"payment_method_id"`
}

// DefaultPaymentMethod is the customer's default card.
type DefaultPaymentMethod struct {
	PaymentMethodID PaymentMethodID `json:"payment_method_id"`
}

// ConfirmPaymentMethodParams finishes a pending card save. Capture is required
// for card-vault-owned fields; Stripe confirms the bank's setup without it.
type ConfirmPaymentMethodParams struct {
	Capture *CardVaultCaptureReference `json:"capture,omitempty"`
}

// CardVaultCaptureReference binds a vendor token to the owned pending method.
// It is not payment authority and never contains card details.
type CardVaultCaptureReference struct {
	CardVaultID string `json:"card_vault_id"`
	SessionID   string `json:"session_id"`
	Token       string `json:"token"`
}

func (CardVaultCaptureReference) String() string   { return "[private card vault capture reference]" }
func (CardVaultCaptureReference) GoString() string { return "[private card vault capture reference]" }
