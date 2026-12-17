package billing

import (
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

// CheckoutSessionID names a purchase: the customer's draft, or one they can
// still pay.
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

// CheckoutSessionStatus is the purchase's lifecycle: draft while the customer
// edits it, open once they start to pay.
type CheckoutSessionStatus string

const (
	CheckoutSessionDraft    CheckoutSessionStatus = "draft"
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

// CheckoutSession is a purchase in progress. A draft is the customer's cart:
// one per customer of a merchant, shared by its sites, its lines priced on
// every read; it reserves, claims and charges nothing. Starting to pay freezes
// it (open): its terms and one payable amount no longer change, and
// settlement creates its invoice.
type CheckoutSession struct {
	ID              CheckoutSessionID     `json:"id"`
	CustomerID      CustomerID            `json:"customer_id,omitzero"`
	CustomerContact *CustomerContact      `json:"customer_contact"`
	Origin          CheckoutSessionOrigin `json:"origin"`
	Status          CheckoutSessionStatus `json:"status"`
	// Revision counts a draft's changes (or shipping/address updates on an open
	// session); freezing names the one its customer saw (ExpectedRevision).
	Revision               int64                  `json:"revision"`
	Currency               catalog.Currency       `json:"currency"`
	Subtotal               catalog.Decimal        `json:"subtotal"`
	DiscountAmount         catalog.Decimal        `json:"discount_amount"`
	CollectShipping        bool                   `json:"collect_shipping,omitempty"`
	ShippingAddress        *ShippingAddress       `json:"shipping_address,omitempty"`
	BillingAddress         *ShippingAddress       `json:"billing_address,omitempty"`
	ShippingOptions        []ShippingQuotedOption `json:"shipping_options,omitempty"`
	ShippingOption         *ShippingSnapshot      `json:"shipping_option,omitempty"`
	ShippingAmount         catalog.Decimal        `json:"shipping_amount,omitempty"`
	ShippingProvider       ShippingProvider       `json:"shipping_provider,omitempty"`
	ShippingQuoteID        *string                `json:"shipping_quote_id,omitempty"`
	ShippingQuoteExpiresAt *time.Time             `json:"shipping_quote_expires_at,omitempty"`
	TaxAmount              catalog.Decimal        `json:"tax_amount"`
	TaxInclusiveAmount     catalog.Decimal        `json:"tax_inclusive_amount"`
	TaxProviderKey         *string                `json:"tax_provider_key,omitempty"`
	TaxBehavior            *TaxBehavior           `json:"tax_behavior,omitempty"`
	TaxValuation           *TaxValuation          `json:"tax_valuation,omitempty"`
	Total                  catalog.Decimal        `json:"total"`
	// CreditedAmount is the prepaid fiat credit balance applied to this
	// checkout session, reducing AmountDue without mutating Total.
	CreditedAmount catalog.Decimal `json:"credited_amount"`
	// AmountDue is what remains payable on this checkout session (max(Total - CreditedAmount, 0)).
	AmountDue           catalog.Decimal       `json:"amount_due"`
	Discount            *DiscountSnapshot     `json:"discount"`
	TaxAddress          *TaxAddress           `json:"tax_address"`
	TaxLines            []TaxLine             `json:"tax_lines"`
	Lines               []CheckoutSessionLine `json:"lines"`
	Payment             PaymentState          `json:"payment"`
	PaymentOptions      []PaymentOption       `json:"payment_options"`
	InvoiceID           *InvoiceID            `json:"invoice_id"`
	PayURL              *string               `json:"pay_url"`
	SuccessURL          *string               `json:"success_url"`
	CancelURL           *string               `json:"cancel_url"`
	SavedPaymentMethods bool                  `json:"saved_payment_methods"`
	Embedded            bool                  `json:"embedded"`
	// Facts is what OpenRails recorded of the checkout, on staff and
	// application reads; null on the customer's own.
	Facts *CheckoutFacts `json:"facts"`
	// ExpiresAt is an open session's payment deadline, and a draft's
	// deletion, 30 days after its last change. CreatedAt is when it froze.
	ExpiresAt   time.Time  `json:"expires_at"`
	CreatedAt   time.Time  `json:"created_at"`
	CompletedAt *time.Time `json:"completed_at"`
	ExpiredAt   *time.Time `json:"expired_at"`
}

// CheckoutSessionLine freezes one set of catalog terms for the purchase. A
// draft's line is priced now, and Refusal says why it cannot be bought.
type CheckoutSessionLine struct {
	PriceID               PriceID         `json:"price_id"`
	ProductID             ProductID       `json:"product_id"`
	Description           string          `json:"description"`
	Quantity              *int            `json:"quantity"`
	UnitAmount            catalog.Decimal `json:"unit_amount"`
	Amount                catalog.Decimal `json:"amount"`
	DiscountAmount        catalog.Decimal `json:"discount_amount"`
	TaxAmount             catalog.Decimal `json:"tax_amount"`
	TaxInclusiveAmount    catalog.Decimal `json:"tax_inclusive_amount"`
	BillingIntervalHours  *int            `json:"billing_interval_hours"`
	BillingIntervalMonths *int            `json:"billing_interval_months"`
	AccessDurationHours   *int            `json:"access_duration_hours"`
	Refusal               *LineRefusal    `json:"refusal"`
}

// CreateCheckoutSessionParams prepares a merchant's checkout for a customer, or
// a pre-login checkout when CustomerID is omitted (a customer must be bound
// before payment completes).
type CreateCheckoutSessionParams struct {
	CustomerID         CustomerID            `json:"customer_id,omitzero"`
	Lines              []LineParams          `json:"lines"`
	DiscountCode       string                `json:"discount_code,omitempty"`
	TaxAddress         *TaxAddress           `json:"tax_address,omitempty"`
	CollectShipping    bool                  `json:"collect_shipping,omitempty"`
	ShippingAddress    *ShippingAddress      `json:"shipping_address,omitempty"`
	ShippingAddressID  AddressID             `json:"shipping_address_id,omitzero"`
	BillingAddress     *ShippingAddress      `json:"billing_address,omitempty"`
	ShippingOptionID   string                `json:"shipping_option_id,omitempty"`
	ShippingOptionCode string                `json:"shipping_option_code,omitempty"`
	ExpectedTotal      *catalog.Decimal      `json:"expected_total,omitempty"`
	PayURL             *CheckoutPayURLParams `json:"pay_url,omitempty"`
	Attribution        *Attribution          `json:"attribution,omitempty"`
	// Brand optionally names the originating site brand key for customer
	// notices (lowercase a-z0-9 and hyphens, <=63 chars). Empty falls back to
	// the merchant's slug.
	Brand string `json:"brand,omitempty"`
}

// UpdateCheckoutSessionParams updates a customer's open checkout session or
// draft cart with shipping/billing addresses and shipping option selection
// (PATCH /v1/me/checkout-sessions/{id} and PATCH /v1/me/checkout-sessions/draft).
type UpdateCheckoutSessionParams struct {
	ShippingAddress    *ShippingAddress `json:"shipping_address,omitempty"`
	ShippingAddressID  AddressID        `json:"shipping_address_id,omitzero"`
	BillingAddress     *ShippingAddress `json:"billing_address,omitempty"`
	ShippingOptionID   string           `json:"shipping_option_id,omitempty"`
	ShippingOptionCode string           `json:"shipping_option_code,omitempty"`
}

// UpdateMerchantCheckoutSessionParams updates an open merchant checkout session
// from the merchant's backend (PATCH /v1/checkout-sessions/{id}), binding a
// customer onto a pre-login session and/or updating shipping/billing addresses
// and shipping option selection.
type UpdateMerchantCheckoutSessionParams struct {
	CustomerID         CustomerID       `json:"customer_id,omitzero"`
	ShippingAddress    *ShippingAddress `json:"shipping_address,omitempty"`
	ShippingAddressID  AddressID        `json:"shipping_address_id,omitzero"`
	BillingAddress     *ShippingAddress `json:"billing_address,omitempty"`
	ShippingOptionID   string           `json:"shipping_option_id,omitempty"`
	ShippingOptionCode string           `json:"shipping_option_code,omitempty"`
}

// CheckoutPayURLParams makes a link that stays open through the session's
// lifetime. The URLs can contain {CHECKOUT_SESSION_ID}.
type CheckoutPayURLParams struct {
	Embedded            bool    `json:"embedded,omitempty"`
	SuccessURL          string  `json:"success_url"`
	CancelURL           *string `json:"cancel_url,omitempty"`
	SavedPaymentMethods bool    `json:"saved_payment_methods,omitempty"`
}

// CreateMyCheckoutSessionParams prepares the authenticated customer's purchase
// of Lines, or freezes their draft (DraftID) at the revision they saw
// (ExpectedRevision, required with it): the draft keeps its id and opens.
// Payment optionally submits it in the same request with ExpectedTotal and an
// Idempotency-Key; Reusable and KeepDefault are then as PayParams'.
type CreateMyCheckoutSessionParams struct {
	Lines              []LineParams            `json:"lines,omitempty"`
	DraftID            CheckoutSessionID       `json:"draft_id,omitzero"`
	ExpectedRevision   *int64                  `json:"expected_revision,omitempty"`
	DiscountCode       string                  `json:"discount_code,omitempty"`
	TaxAddress         *TaxAddress             `json:"tax_address,omitempty"`
	CollectShipping    bool                    `json:"collect_shipping,omitempty"`
	ShippingAddress    *ShippingAddress        `json:"shipping_address,omitempty"`
	ShippingAddressID  AddressID               `json:"shipping_address_id,omitzero"`
	BillingAddress     *ShippingAddress        `json:"billing_address,omitempty"`
	ShippingOptionID   string                  `json:"shipping_option_id,omitempty"`
	ShippingOptionCode string                  `json:"shipping_option_code,omitempty"`
	ExpectedTotal      *catalog.Decimal        `json:"expected_total,omitempty"`
	Payment            *PaymentParams          `json:"payment,omitempty"`
	Reusable           *bool                   `json:"reusable,omitempty"`
	KeepDefault        bool                    `json:"keep_default,omitempty"`
	PayURL             *MyCheckoutPayURLParams `json:"pay_url,omitempty"`
	Attribution        *Attribution            `json:"attribution,omitempty"`
	// Brand optionally names the originating site brand key for customer
	// notices (lowercase a-z0-9 and hyphens, <=63 chars). Empty falls back to
	// the merchant's slug.
	Brand string `json:"brand,omitempty"`
}

// CheckoutSessionListParams selects purchases newest first for staff lists.
type CheckoutSessionListParams struct {
	CustomerID CustomerID            `form:"customer_id"`
	Status     CheckoutSessionStatus `form:"status"`
	Origin     CheckoutSessionOrigin `form:"origin"`
	PageRequest
}

// PreviewMyCheckoutSessionParams prices lines for the signed-in customer
// without creating a checkout session.
type PreviewMyCheckoutSessionParams struct {
	Lines              []LineParams     `json:"lines"`
	DiscountCode       string           `json:"discount_code,omitempty"`
	TaxAddress         *TaxAddress      `json:"tax_address,omitempty"`
	CollectShipping    bool             `json:"collect_shipping,omitempty"`
	ShippingAddress    *ShippingAddress `json:"shipping_address,omitempty"`
	ShippingAddressID  AddressID        `json:"shipping_address_id,omitzero"`
	ShippingOptionID   string           `json:"shipping_option_id,omitempty"`
	ShippingOptionCode string           `json:"shipping_option_code,omitempty"`
}

// SetDraftLineParams puts a price in the customer's draft, or changes its
// line. Quantity is as on an invoice line (omitted: the price's default); 0
// removes the line. Amount is the customer's choice on a price that takes
// one. A price of a product already in the draft replaces that product's line.
type SetDraftLineParams struct {
	Quantity *int             `json:"quantity,omitempty"`
	Amount   *catalog.Decimal `json:"amount,omitempty"`
}

// MyCheckoutPayURLParams asks POST /v1/me/checkout-sessions for the
// session's pay URL, embedded (the only kind a customer asks for) and framed
// by the merchant's registered origins. It returns nowhere: the frame tells
// its page when the checkout completes, and redirect PSPs come back inside
// it. Only the merchant's own person, signed in, asks for one: it offers
// their saved cards. It lasts as long as the session is open.
type MyCheckoutPayURLParams struct {
	Embedded bool `json:"embedded"`
}

// Attribution is where the merchant says a checkout came from: the
// marketing source, medium, campaign, term and content (as utm_*), the
// referrer and an affiliate. Each is optional, 1 to 100 bytes of printable
// text without "@" or a card number; Referrer is a URL or host, kept as its
// lowercase host only.
type Attribution struct {
	Source    *string `json:"source"`
	Medium    *string `json:"medium"`
	Campaign  *string `json:"campaign"`
	Term      *string `json:"term"`
	Content   *string `json:"content"`
	Referrer  *string `json:"referrer"`
	Affiliate *string `json:"affiliate"`
}

// CountrySource is which evidence a checkout's country came from.
type CountrySource string

const (
	// CountrySourceBillingAddress is the billing address the customer gave.
	CountrySourceBillingAddress CountrySource = "billing_address"
	// CountrySourceIP is the country a trusted proxy reported for the
	// customer's request; the address itself is never stored.
	CountrySourceIP CountrySource = "ip"
)

// CustomerType is who a checkout's customer was when it was created.
type CustomerType string

const (
	// CustomerTypeNew is a first purchase by a customer who never
	// subscribed.
	CustomerTypeNew CustomerType = "new"
	// CustomerTypeReturning bought before, or subscribes now.
	CustomerTypeReturning CustomerType = "returning"
	// CustomerTypeReactivated subscribed before and subscribes to nothing
	// now.
	CustomerTypeReactivated CustomerType = "reactivated"
)

// CheckoutFacts is what OpenRails recorded of a checkout session: which
// purchase it is for the customer,
// how far they got, where they are, the language they read and the
// merchant's attribution. Countries are ISO 3166-1 alpha-2; Country is the
// billing address's, else the IP's, as CountrySource says.
type CheckoutFacts struct {
	CustomerType CustomerType `json:"customer_type"`
	// PurchaseNumber is 1 + the customer's paid purchases with the merchant
	// when the checkout was created.
	PurchaseNumber int `json:"purchase_number"`
	// OpenedAt is when the customer first read the open checkout in person
	// (the payment form loaded); SubmittedAt when they first asked to pay it.
	OpenedAt       *time.Time     `json:"opened_at"`
	SubmittedAt    *time.Time     `json:"submitted_at"`
	Country        *string        `json:"country"`
	CountrySource  *CountrySource `json:"country_source"`
	BillingCountry *string        `json:"billing_country"`
	IPCountry      *string        `json:"ip_country"`
	// Language is what the customer's browser preferred, language[-region].
	Language *string `json:"language"`
	// Brand is the originating site brand key recorded for customer notices, if any.
	Brand       *string     `json:"brand"`
	Attribution Attribution `json:"attribution"`
}
