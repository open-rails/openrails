package billing

import (
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

// CheckoutSessionID names a purchase that a customer can still pay.
type CheckoutSessionID uuid.UUID

const checkoutSessionIDPrefix = "cs_"

func ParseCheckoutSessionID(s string) (CheckoutSessionID, error) {
	id, err := parsePrefixedID("checkout session", checkoutSessionIDPrefix, s)
	return CheckoutSessionID(id), err
}

func (id CheckoutSessionID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id CheckoutSessionID) IsZero() bool    { return id.UUID() == uuid.Nil }

func (id CheckoutSessionID) String() string {
	return formatPrefixedID(checkoutSessionIDPrefix, id.UUID())
}

func (id CheckoutSessionID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

func (id *CheckoutSessionID) UnmarshalText(text []byte) error {
	parsed, err := ParseCheckoutSessionID(string(text))
	*id = parsed
	return err
}

// CheckoutSessionStatus is the purchase's lifecycle.
type CheckoutSessionStatus string

const (
	CheckoutSessionOpen     CheckoutSessionStatus = "open"
	CheckoutSessionComplete CheckoutSessionStatus = "complete"
	CheckoutSessionExpired  CheckoutSessionStatus = "expired"
)

// CheckoutSessionOrigin identifies the party that prepared a purchase.
type CheckoutSessionOrigin string

const (
	CheckoutSessionOriginCustomer CheckoutSessionOrigin = "customer"
	CheckoutSessionOriginMerchant CheckoutSessionOrigin = "merchant"
)

// CheckoutSession is a purchase in progress with frozen terms and one payable
// amount. Settlement creates its invoice.
type CheckoutSession struct {
	ID                  CheckoutSessionID      `json:"id"`
	CustomerID          CustomerID             `json:"customer_id"`
	CustomerContact     *CustomerContact       `json:"customer_contact,omitempty"`
	Origin              CheckoutSessionOrigin  `json:"origin"`
	Status              CheckoutSessionStatus  `json:"status"`
	Currency            catalog.Currency       `json:"currency"`
	Total               int64                  `json:"total,string"`
	Lines               []CheckoutSessionLine  `json:"lines"`
	Payment             InvoicePayment         `json:"payment"`
	PaymentOptions      []InvoicePaymentOption `json:"payment_options"`
	InvoiceID           *InvoiceID             `json:"invoice_id"`
	PayURL              *string                `json:"pay_url"`
	SuccessURL          *string                `json:"success_url"`
	CancelURL           *string                `json:"cancel_url"`
	SavedPaymentMethods bool                   `json:"saved_payment_methods"`
	Embedded            bool                   `json:"embedded"`
	Facts               *InvoiceCheckout       `json:"facts,omitempty"`
	ExpiresAt           time.Time              `json:"expires_at"`
	CreatedAt           time.Time              `json:"created_at"`
	CompletedAt         *time.Time             `json:"completed_at"`
	ExpiredAt           *time.Time             `json:"expired_at"`
}

// CheckoutSessionLine freezes one set of catalog terms for the purchase.
type CheckoutSessionLine struct {
	PriceID               PriceID   `json:"price_id"`
	ProductID             ProductID `json:"product_id"`
	Description           string    `json:"description"`
	Quantity              *int      `json:"quantity"`
	UnitAmount            int64     `json:"unit_amount,string"`
	Amount                int64     `json:"amount,string"`
	BillingIntervalHours  *int      `json:"billing_interval_hours"`
	BillingIntervalMonths *int      `json:"billing_interval_months"`
	AccessDurationHours   *int      `json:"access_duration_hours"`
}

// CreateCheckoutSessionParams prepares a merchant's checkout for a customer.
type CreateCheckoutSessionParams struct {
	CustomerID    CustomerID            `json:"customer_id"`
	Lines         []InvoiceLineParams   `json:"lines"`
	ExpectedTotal *int64                `json:"expected_total,string,omitempty"`
	PayURL        *CheckoutPayURLParams `json:"pay_url,omitempty"`
	Attribution   *InvoiceAttribution   `json:"attribution,omitempty"`
}

// CheckoutPayURLParams makes a link that stays open through the session's
// lifetime. The URLs can contain {CHECKOUT_SESSION_ID}.
type CheckoutPayURLParams struct {
	Embedded            bool    `json:"embedded,omitempty"`
	SuccessURL          string  `json:"success_url"`
	CancelURL           *string `json:"cancel_url,omitempty"`
	SavedPaymentMethods bool    `json:"saved_payment_methods,omitempty"`
}

// CreateMyCheckoutSessionParams prepares the authenticated customer's purchase.
// Payment optionally submits it in the same request with ExpectedTotal and an
// Idempotency-Key.
type CreateMyCheckoutSessionParams struct {
	Lines         []InvoiceLineParams    `json:"lines,omitempty"`
	Cart          bool                   `json:"cart,omitempty"`
	ExpectedTotal *int64                 `json:"expected_total,string,omitempty"`
	Payment       *InvoicePaymentParams  `json:"payment,omitempty"`
	Reusable      *bool                  `json:"reusable,omitempty"`
	PayURL        *MyInvoicePayURLParams `json:"pay_url,omitempty"`
	Attribution   *InvoiceAttribution    `json:"attribution,omitempty"`
}

// CheckoutSessionListParams selects purchases newest first. A customer's own
// list always uses the identity from their credential.
type CheckoutSessionListParams struct {
	CustomerID CustomerID            `form:"customer_id"`
	Status     CheckoutSessionStatus `form:"status"`
	Origin     CheckoutSessionOrigin `form:"origin"`
	PageRequest
}
