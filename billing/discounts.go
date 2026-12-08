package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// DiscountKind determines whether a discount subtracts a percentage in basis
// points, subtracts a fixed amount in one currency, or waives shipping.
type DiscountKind string

const (
	DiscountKindPercent      DiscountKind = "percent"
	DiscountKindFixed        DiscountKind = "fixed"
	DiscountKindFreeShipping DiscountKind = "free_shipping"
)

// DiscountDuration controls how many billing cycles a discount applies to.
type DiscountDuration string

const (
	DiscountDurationOnce      DiscountDuration = "once"
	DiscountDurationRepeating DiscountDuration = "repeating"
	DiscountDurationForever   DiscountDuration = "forever"
)

// DiscountStatus is a discount's lifecycle state.
type DiscountStatus string

const (
	DiscountStatusActive   DiscountStatus = "active"
	DiscountStatusArchived DiscountStatus = "archived"
)

// DiscountCodeStatus is a customer-facing promo code's lifecycle state.
type DiscountCodeStatus string

const (
	DiscountCodeStatusActive   DiscountCodeStatus = "active"
	DiscountCodeStatusInactive DiscountCodeStatus = "inactive"
)

// SubscriptionDiscountStatus is a recurring subscription discount attachment's
// lifecycle state.
type SubscriptionDiscountStatus string

const (
	SubscriptionDiscountActive    SubscriptionDiscountStatus = "active"
	SubscriptionDiscountExhausted SubscriptionDiscountStatus = "exhausted"
	SubscriptionDiscountRemoved   SubscriptionDiscountStatus = "removed"
)

// Discount is a reusable merchant discount definition with immutable financial
// terms.
type Discount struct {
	ID                        DiscountID        `json:"id"`
	Name                      string            `json:"name"`
	Kind                      DiscountKind      `json:"kind"`
	PercentBps                *int              `json:"percent_bps"`
	Amount                    *catalog.Decimal  `json:"amount"`
	Currency                  *catalog.Currency `json:"currency"`
	Duration                  DiscountDuration  `json:"duration"`
	DurationCycles            *int              `json:"duration_cycles"`
	AppliesToProductIDs       []ProductID       `json:"applies_to_product_ids"`
	AppliesToPriceIDs         []PriceID         `json:"applies_to_price_ids"`
	MinSubtotal               *catalog.Decimal  `json:"min_subtotal"`
	MinSubtotalCurrency       *catalog.Currency `json:"min_subtotal_currency"`
	FirstTimeOnly             bool              `json:"first_time_only"`
	MaxRedemptions            *int              `json:"max_redemptions"`
	MaxRedemptionsPerCustomer *int              `json:"max_redemptions_per_customer"`
	TimesRedeemed             int               `json:"times_redeemed"`
	RedeemBy                  *time.Time        `json:"redeem_by"`
	Status                    DiscountStatus    `json:"status"`
	CreatedAt                 time.Time         `json:"created_at"`
	UpdatedAt                 time.Time         `json:"updated_at"`
	ArchivedAt                *time.Time        `json:"archived_at"`
}

// CreateDiscountParams creates a reusable merchant discount.
type CreateDiscountParams struct {
	Name                      string            `json:"name"`
	Kind                      DiscountKind      `json:"kind"`
	PercentBps                *int              `json:"percent_bps,omitempty"`
	Amount                    *catalog.Decimal  `json:"amount,omitempty"`
	Currency                  *catalog.Currency `json:"currency,omitempty"`
	Duration                  DiscountDuration  `json:"duration"`
	DurationCycles            *int              `json:"duration_cycles,omitempty"`
	AppliesToProductIDs       []ProductID       `json:"applies_to_product_ids,omitempty"`
	AppliesToPriceIDs         []PriceID         `json:"applies_to_price_ids,omitempty"`
	MinSubtotal               *catalog.Decimal  `json:"min_subtotal,omitempty"`
	MinSubtotalCurrency       *catalog.Currency `json:"min_subtotal_currency,omitempty"`
	FirstTimeOnly             bool              `json:"first_time_only,omitempty"`
	MaxRedemptions            *int              `json:"max_redemptions,omitempty"`
	MaxRedemptionsPerCustomer *int              `json:"max_redemptions_per_customer,omitempty"`
	RedeemBy                  *time.Time        `json:"redeem_by,omitempty"`
}

// UpdateDiscountParams updates a discount's mutable operational fields or
// archives it; financial terms are immutable.
type UpdateDiscountParams struct {
	Name                      *string        `json:"name,omitempty"`
	MaxRedemptions            *int           `json:"max_redemptions,omitempty"`
	MaxRedemptionsPerCustomer *int           `json:"max_redemptions_per_customer,omitempty"`
	RedeemBy                  *time.Time     `json:"redeem_by,omitempty"`
	Status                    DiscountStatus `json:"status,omitempty"`
}

// DiscountListParams lists discounts newest first.
type DiscountListParams struct {
	Status DiscountStatus `form:"status"`
	PageRequest
}

// DiscountCode is a customer-facing promo code pointing to a Discount.
type DiscountCode struct {
	ID                        DiscountCodeID     `json:"id"`
	DiscountID                DiscountID         `json:"discount_id"`
	Code                      string             `json:"code"`
	CustomerID                *CustomerID        `json:"customer_id"`
	MaxRedemptions            *int               `json:"max_redemptions"`
	MaxRedemptionsPerCustomer *int               `json:"max_redemptions_per_customer"`
	TimesRedeemed             int                `json:"times_redeemed"`
	ExpiresAt                 *time.Time         `json:"expires_at"`
	Status                    DiscountCodeStatus `json:"status"`
	CreatedAt                 time.Time          `json:"created_at"`
	UpdatedAt                 time.Time          `json:"updated_at"`
}

// CreateDiscountCodeParams creates a promo code for an active discount.
type CreateDiscountCodeParams struct {
	DiscountID                DiscountID  `json:"discount_id"`
	Code                      string      `json:"code"`
	CustomerID                *CustomerID `json:"customer_id,omitempty"`
	MaxRedemptions            *int        `json:"max_redemptions,omitempty"`
	MaxRedemptionsPerCustomer *int        `json:"max_redemptions_per_customer,omitempty"`
	ExpiresAt                 *time.Time  `json:"expires_at,omitempty"`
}

// UpdateDiscountCodeParams updates a promo code's mutable operational fields.
type UpdateDiscountCodeParams struct {
	Status                    DiscountCodeStatus `json:"status,omitempty"`
	MaxRedemptions            *int               `json:"max_redemptions,omitempty"`
	MaxRedemptionsPerCustomer *int               `json:"max_redemptions_per_customer,omitempty"`
	ExpiresAt                 *time.Time         `json:"expires_at,omitempty"`
}

// DiscountCodeListParams lists promo codes newest first.
type DiscountCodeListParams struct {
	DiscountID DiscountID         `form:"discount_id"`
	Status     DiscountCodeStatus `form:"status"`
	Code       string             `form:"code"`
	PageRequest
}

// DiscountSnapshot freezes the discount terms applied to a checkout session,
// preview, or invoice.
type DiscountSnapshot struct {
	DiscountID     DiscountID        `json:"discount_id"`
	DiscountCodeID *DiscountCodeID   `json:"discount_code_id"`
	Code           *string           `json:"code"`
	Name           string            `json:"name"`
	Kind           DiscountKind      `json:"kind"`
	PercentBps     *int              `json:"percent_bps"`
	Amount         *catalog.Decimal  `json:"amount"`
	Currency       *catalog.Currency `json:"currency"`
	Duration       DiscountDuration  `json:"duration"`
	DurationCycles *int              `json:"duration_cycles"`
}

// SubscriptionDiscount is a frozen repeating or forever discount attached to an
// engine-owned subscription.
type SubscriptionDiscount struct {
	ID             SubscriptionDiscountID     `json:"id"`
	SubscriptionID SubscriptionID             `json:"subscription_id"`
	DiscountID     DiscountID                 `json:"discount_id"`
	DiscountCodeID *DiscountCodeID            `json:"discount_code_id"`
	Name           string                     `json:"name"`
	Kind           DiscountKind               `json:"kind"`
	PercentBps     *int                       `json:"percent_bps"`
	Amount         *catalog.Decimal           `json:"amount"`
	Currency       *catalog.Currency          `json:"currency"`
	Duration       DiscountDuration           `json:"duration"`
	DurationCycles *int                       `json:"duration_cycles"`
	CyclesApplied  int                        `json:"cycles_applied"`
	Status         SubscriptionDiscountStatus `json:"status"`
	AppliedAt      time.Time                  `json:"applied_at"`
	ExhaustedAt    *time.Time                 `json:"exhausted_at"`
	RemovedAt      *time.Time                 `json:"removed_at"`
}

// SetDraftDiscountParams applies a promo code to the customer's draft checkout.
type SetDraftDiscountParams struct {
	DiscountCode string `json:"discount_code"`
}

// CustomerDiscountStatus is a customer-attached discount's lifecycle state.
type CustomerDiscountStatus string

const (
	CustomerDiscountStatusActive   CustomerDiscountStatus = "active"
	CustomerDiscountStatusRedeemed CustomerDiscountStatus = "redeemed"
	CustomerDiscountStatusExpired  CustomerDiscountStatus = "expired"
	CustomerDiscountStatusRevoked  CustomerDiscountStatus = "revoked"
)

// CustomerDiscountSource records how a discount was attached to a customer.
type CustomerDiscountSource string

const (
	CustomerDiscountSourceStaff     CustomerDiscountSource = "staff"
	CustomerDiscountSourceClaimLink CustomerDiscountSource = "claim_link"
)

// CustomerDiscount is a discount attached directly to a customer for automatic
// application on their next eligible checkout.
type CustomerDiscount struct {
	ID                CustomerDiscountID     `json:"id"`
	CustomerID        CustomerID             `json:"customer_id"`
	DiscountID        DiscountID             `json:"discount_id"`
	DiscountCodeID    *DiscountCodeID        `json:"discount_code_id"`
	Discount          *Discount              `json:"discount"`
	Status            CustomerDiscountStatus `json:"status"`
	Source            CustomerDiscountSource `json:"source"`
	ClaimedVia        *string                `json:"claimed_via"`
	ExpiresAt         *time.Time             `json:"expires_at"`
	CheckoutSessionID *CheckoutSessionID     `json:"checkout_session_id"`
	InvoiceID         *InvoiceID             `json:"invoice_id"`
	RedeemedAt        *time.Time             `json:"redeemed_at"`
	RevokedAt         *time.Time             `json:"revoked_at"`
	CreatedAt         time.Time              `json:"created_at"`
	UpdatedAt         time.Time              `json:"updated_at"`
}

// CreateCustomerDiscountParams attaches an active discount (or claims an offer
// code) onto a customer for automatic application on their next eligible
// checkout. Provide either DiscountID or Code, not both.
type CreateCustomerDiscountParams struct {
	DiscountID DiscountID `json:"discount_id,omitzero"`
	Code       string     `json:"code,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

// CustomerDiscountListParams lists a customer's attached discounts newest first.
type CustomerDiscountListParams struct {
	Status CustomerDiscountStatus `form:"status"`
	PageRequest
}

// ClaimDiscountParams claims a campaign offer code onto the customer's account
// for automatic application on their next eligible checkout.
type ClaimDiscountParams struct {
	Code string `json:"code"`
}
