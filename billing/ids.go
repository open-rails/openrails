package billing

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Typed resource identifiers. Each kind has exactly one wire spelling:
// OpenRails-minted resources travel as prefixed text (prod_, sub_,
// pay_, pm_, mdt_, att_, cyc_, psp_, in_, il_) and host-owned identities (CustomerID, MerchantID) as the
// plain UUID. A typed id marshals to that spelling and refuses any other — a
// missing or wrong prefix, or a non-UUID body, is a decoding error. The zero
// id marshals to "" and "" decodes to the zero id; use IsZero (and the json
// omitzero option) rather than pointers for optional request fields.
//
// Database rows store the bare UUID; UUID() and the conversion ProductID(u)
// are the only boundary between the two.
type (
	// CustomerID is the host's stable subject UUID under the bound merchant.
	CustomerID         uuid.UUID
	ProductID          uuid.UUID
	SubscriptionID     uuid.UUID
	SubscriptionItemID uuid.UUID
	PaymentID          uuid.UUID
	PaymentMethodID    uuid.UUID
	// MandateID names one stored-credential agreement on a saved card.
	MandateID uuid.UUID
	// PaymentAttemptID names one authorization a PSP answered.
	PaymentAttemptID uuid.UUID
	// PSPID names one merchant account on a rail.
	PSPID uuid.UUID
	// InvoiceID names one purchase; InvoiceLineID one of its lines.
	InvoiceID     uuid.UUID
	InvoiceLineID uuid.UUID
	// CustomerSessionID names one short-lived browser customer session.
	CustomerSessionID uuid.UUID
	// DiscountID names one reusable discount; DiscountCodeID one promo code; CustomerDiscountID one customer-attached discount; SubscriptionDiscountID one recurring subscription discount attachment.
	DiscountID             uuid.UUID
	DiscountCodeID         uuid.UUID
	CustomerDiscountID     uuid.UUID
	SubscriptionDiscountID uuid.UUID
	// CreditNoteID names one immutable credit note; CreditNoteLineID one of its lines.
	CreditNoteID     uuid.UUID
	CreditNoteLineID uuid.UUID
	// InvoiceTaxLineID names one immutable invoice tax line.
	InvoiceTaxLineID uuid.UUID
	// AddressID names one saved customer postal/shipping address.
	AddressID uuid.UUID
	// ShippingRateID names one manual shipping zone rate.
	ShippingRateID uuid.UUID
	// CustomerPriceOverrideID names one bi-temporal per-customer metered price override.
	CustomerPriceOverrideID uuid.UUID
	// CommitID names one prepaid or postpaid commitment; CommitInstallmentID names one tranche of it.
	CommitID            uuid.UUID
	CommitInstallmentID uuid.UUID
)

const (
	productIDPrefix               = "prod_"
	subscriptionIDPrefix          = "sub_"
	subscriptionItemIDPrefix      = "si_"
	paymentIDPrefix               = "pay_"
	paymentMethodIDPrefix         = "pm_"
	mandateIDPrefix               = "mdt_"
	paymentAttemptIDPrefix        = "att_"
	renewalIDPrefix               = "cyc_"
	pspIDPrefix                   = "psp_"
	invoiceIDPrefix               = "in_"
	invoiceLineIDPrefix           = "il_"
	customerSessionIDPrefix       = "cs_"
	discountIDPrefix              = "dsc_"
	discountCodeIDPrefix          = "dco_"
	customerDiscountIDPrefix      = "cdi_"
	subscriptionDiscountIDPrefix  = "sds_"
	creditNoteIDPrefix            = "cn_"
	creditNoteLineIDPrefix        = "cnl_"
	invoiceTaxLineIDPrefix        = "itl_"
	addressIDPrefix               = "adr_"
	shippingRateIDPrefix          = "shr_"
	customerPriceOverrideIDPrefix = "cpo_"
	commitIDPrefix                = "cmt_"
	commitInstallmentIDPrefix     = "cmi_"
)

// MerchantID is the merchant's own UUID (billing.merchants.id, never an
// AuthKit id). Unlike the ids below it is spelled as the UUID even when zero,
// and "" does not decode: a merchant is never optional on the wire.
type MerchantID uuid.UUID

// ParseMerchantID reads the UUID spelling of a merchant id.
func ParseMerchantID(s string) (MerchantID, error) {
	u, err := uuid.Parse(s)
	if err != nil {
		return MerchantID{}, fmt.Errorf("invalid merchant id %q: %w", s, err)
	}
	return MerchantID(u), nil
}

func (id MerchantID) UUID() uuid.UUID                  { return uuid.UUID(id) }
func (id MerchantID) IsZero() bool                     { return uuid.UUID(id) == uuid.Nil }
func (id MerchantID) String() string                   { return uuid.UUID(id).String() }
func (id MerchantID) MarshalText() ([]byte, error)     { return uuid.UUID(id).MarshalText() }
func (id *MerchantID) UnmarshalText(data []byte) error { return (*uuid.UUID)(id).UnmarshalText(data) }

func ParseProductID(s string) (ProductID, error) {
	u, err := parsePrefixedID("product", productIDPrefix, s)
	return ProductID(u), err
}

func ParseSubscriptionID(s string) (SubscriptionID, error) {
	u, err := parsePrefixedID("subscription", subscriptionIDPrefix, s)
	return SubscriptionID(u), err
}
func ParseSubscriptionItemID(s string) (SubscriptionItemID, error) {
	u, err := parsePrefixedID("subscription item", subscriptionItemIDPrefix, s)
	return SubscriptionItemID(u), err
}
func ParsePaymentID(s string) (PaymentID, error) {
	u, err := parsePrefixedID("payment", paymentIDPrefix, s)
	return PaymentID(u), err
}
func ParsePaymentMethodID(s string) (PaymentMethodID, error) {
	u, err := parsePrefixedID("payment method", paymentMethodIDPrefix, s)
	return PaymentMethodID(u), err
}
func ParseMandateID(s string) (MandateID, error) {
	u, err := parsePrefixedID("mandate", mandateIDPrefix, s)
	return MandateID(u), err
}
func ParseInvoiceID(s string) (InvoiceID, error) {
	u, err := parsePrefixedID("invoice", invoiceIDPrefix, s)
	return InvoiceID(u), err
}
func ParseInvoiceLineID(s string) (InvoiceLineID, error) {
	u, err := parsePrefixedID("invoice line", invoiceLineIDPrefix, s)
	return InvoiceLineID(u), err
}
func ParsePaymentAttemptID(s string) (PaymentAttemptID, error) {
	u, err := parsePrefixedID("payment attempt", paymentAttemptIDPrefix, s)
	return PaymentAttemptID(u), err
}
func ParsePSPID(s string) (PSPID, error) {
	u, err := parsePrefixedID("PSP", pspIDPrefix, s)
	return PSPID(u), err
}
func ParseCustomerSessionID(s string) (CustomerSessionID, error) {
	u, err := parsePrefixedID("customer session", customerSessionIDPrefix, s)
	return CustomerSessionID(u), err
}
func ParseDiscountID(s string) (DiscountID, error) {
	u, err := parsePrefixedID("discount", discountIDPrefix, s)
	return DiscountID(u), err
}
func ParseDiscountCodeID(s string) (DiscountCodeID, error) {
	u, err := parsePrefixedID("discount code", discountCodeIDPrefix, s)
	return DiscountCodeID(u), err
}
func ParseCustomerDiscountID(s string) (CustomerDiscountID, error) {
	u, err := parsePrefixedID("customer discount", customerDiscountIDPrefix, s)
	return CustomerDiscountID(u), err
}
func ParseSubscriptionDiscountID(s string) (SubscriptionDiscountID, error) {
	u, err := parsePrefixedID("subscription discount", subscriptionDiscountIDPrefix, s)
	return SubscriptionDiscountID(u), err
}
func ParseCreditNoteID(s string) (CreditNoteID, error) {
	u, err := parsePrefixedID("credit note", creditNoteIDPrefix, s)
	return CreditNoteID(u), err
}
func ParseCreditNoteLineID(s string) (CreditNoteLineID, error) {
	u, err := parsePrefixedID("credit note line", creditNoteLineIDPrefix, s)
	return CreditNoteLineID(u), err
}
func ParseInvoiceTaxLineID(s string) (InvoiceTaxLineID, error) {
	u, err := parsePrefixedID("invoice tax line", invoiceTaxLineIDPrefix, s)
	return InvoiceTaxLineID(u), err
}
func ParseAddressID(s string) (AddressID, error) {
	u, err := parsePrefixedID("address", addressIDPrefix, s)
	return AddressID(u), err
}
func ParseShippingRateID(s string) (ShippingRateID, error) {
	u, err := parsePrefixedID("shipping rate", shippingRateIDPrefix, s)
	return ShippingRateID(u), err
}
func ParseCustomerPriceOverrideID(s string) (CustomerPriceOverrideID, error) {
	u, err := parsePrefixedID("customer price override", customerPriceOverrideIDPrefix, s)
	return CustomerPriceOverrideID(u), err
}
func ParseCommitID(s string) (CommitID, error) {
	u, err := parsePrefixedID("commit", commitIDPrefix, s)
	return CommitID(u), err
}
func ParseCommitInstallmentID(s string) (CommitInstallmentID, error) {
	u, err := parsePrefixedID("commit installment", commitInstallmentIDPrefix, s)
	return CommitInstallmentID(u), err
}

// ParseCustomerID reads the plain UUID spelling of a customer id.
func ParseCustomerID(s string) (CustomerID, error) {
	u, err := parsePrefixedID("customer", "", s)
	return CustomerID(u), err
}

func (id CustomerID) UUID() uuid.UUID              { return uuid.UUID(id) }
func (id ProductID) UUID() uuid.UUID               { return uuid.UUID(id) }
func (id SubscriptionID) UUID() uuid.UUID          { return uuid.UUID(id) }
func (id SubscriptionItemID) UUID() uuid.UUID      { return uuid.UUID(id) }
func (id PaymentID) UUID() uuid.UUID               { return uuid.UUID(id) }
func (id PaymentMethodID) UUID() uuid.UUID         { return uuid.UUID(id) }
func (id MandateID) UUID() uuid.UUID               { return uuid.UUID(id) }
func (id InvoiceID) UUID() uuid.UUID               { return uuid.UUID(id) }
func (id InvoiceLineID) UUID() uuid.UUID           { return uuid.UUID(id) }
func (id PaymentAttemptID) UUID() uuid.UUID        { return uuid.UUID(id) }
func (id PSPID) UUID() uuid.UUID                   { return uuid.UUID(id) }
func (id CustomerSessionID) UUID() uuid.UUID       { return uuid.UUID(id) }
func (id DiscountID) UUID() uuid.UUID              { return uuid.UUID(id) }
func (id DiscountCodeID) UUID() uuid.UUID          { return uuid.UUID(id) }
func (id CustomerDiscountID) UUID() uuid.UUID      { return uuid.UUID(id) }
func (id SubscriptionDiscountID) UUID() uuid.UUID  { return uuid.UUID(id) }
func (id CreditNoteID) UUID() uuid.UUID            { return uuid.UUID(id) }
func (id CreditNoteLineID) UUID() uuid.UUID        { return uuid.UUID(id) }
func (id InvoiceTaxLineID) UUID() uuid.UUID        { return uuid.UUID(id) }
func (id AddressID) UUID() uuid.UUID               { return uuid.UUID(id) }
func (id ShippingRateID) UUID() uuid.UUID          { return uuid.UUID(id) }
func (id CustomerPriceOverrideID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id CommitID) UUID() uuid.UUID                { return uuid.UUID(id) }
func (id CommitInstallmentID) UUID() uuid.UUID     { return uuid.UUID(id) }

func (id CustomerID) IsZero() bool              { return uuid.UUID(id) == uuid.Nil }
func (id ProductID) IsZero() bool               { return uuid.UUID(id) == uuid.Nil }
func (id SubscriptionID) IsZero() bool          { return uuid.UUID(id) == uuid.Nil }
func (id SubscriptionItemID) IsZero() bool      { return uuid.UUID(id) == uuid.Nil }
func (id PaymentID) IsZero() bool               { return uuid.UUID(id) == uuid.Nil }
func (id PaymentMethodID) IsZero() bool         { return uuid.UUID(id) == uuid.Nil }
func (id MandateID) IsZero() bool               { return uuid.UUID(id) == uuid.Nil }
func (id InvoiceID) IsZero() bool               { return uuid.UUID(id) == uuid.Nil }
func (id InvoiceLineID) IsZero() bool           { return uuid.UUID(id) == uuid.Nil }
func (id PaymentAttemptID) IsZero() bool        { return uuid.UUID(id) == uuid.Nil }
func (id PSPID) IsZero() bool                   { return uuid.UUID(id) == uuid.Nil }
func (id CustomerSessionID) IsZero() bool       { return uuid.UUID(id) == uuid.Nil }
func (id DiscountID) IsZero() bool              { return uuid.UUID(id) == uuid.Nil }
func (id DiscountCodeID) IsZero() bool          { return uuid.UUID(id) == uuid.Nil }
func (id CustomerDiscountID) IsZero() bool      { return uuid.UUID(id) == uuid.Nil }
func (id SubscriptionDiscountID) IsZero() bool  { return uuid.UUID(id) == uuid.Nil }
func (id CreditNoteID) IsZero() bool            { return uuid.UUID(id) == uuid.Nil }
func (id CreditNoteLineID) IsZero() bool        { return uuid.UUID(id) == uuid.Nil }
func (id InvoiceTaxLineID) IsZero() bool        { return uuid.UUID(id) == uuid.Nil }
func (id AddressID) IsZero() bool               { return uuid.UUID(id) == uuid.Nil }
func (id ShippingRateID) IsZero() bool          { return uuid.UUID(id) == uuid.Nil }
func (id CustomerPriceOverrideID) IsZero() bool { return uuid.UUID(id) == uuid.Nil }
func (id CommitID) IsZero() bool                { return uuid.UUID(id) == uuid.Nil }
func (id CommitInstallmentID) IsZero() bool     { return uuid.UUID(id) == uuid.Nil }

// String is the wire spelling; the zero id is "".
func (id CustomerID) String() string { return formatPrefixedID("", uuid.UUID(id)) }
func (id ProductID) String() string  { return formatPrefixedID(productIDPrefix, uuid.UUID(id)) }
func (id SubscriptionID) String() string {
	return formatPrefixedID(subscriptionIDPrefix, uuid.UUID(id))
}
func (id SubscriptionItemID) String() string {
	return formatPrefixedID(subscriptionItemIDPrefix, uuid.UUID(id))
}
func (id PaymentID) String() string { return formatPrefixedID(paymentIDPrefix, uuid.UUID(id)) }
func (id PaymentMethodID) String() string {
	return formatPrefixedID(paymentMethodIDPrefix, uuid.UUID(id))
}
func (id MandateID) String() string     { return formatPrefixedID(mandateIDPrefix, uuid.UUID(id)) }
func (id InvoiceID) String() string     { return formatPrefixedID(invoiceIDPrefix, uuid.UUID(id)) }
func (id InvoiceLineID) String() string { return formatPrefixedID(invoiceLineIDPrefix, uuid.UUID(id)) }
func (id PaymentAttemptID) String() string {
	return formatPrefixedID(paymentAttemptIDPrefix, uuid.UUID(id))
}
func (id PSPID) String() string { return formatPrefixedID(pspIDPrefix, uuid.UUID(id)) }
func (id CustomerSessionID) String() string {
	return formatPrefixedID(customerSessionIDPrefix, uuid.UUID(id))
}
func (id DiscountID) String() string {
	return formatPrefixedID(discountIDPrefix, uuid.UUID(id))
}
func (id DiscountCodeID) String() string {
	return formatPrefixedID(discountCodeIDPrefix, uuid.UUID(id))
}
func (id CustomerDiscountID) String() string {
	return formatPrefixedID(customerDiscountIDPrefix, uuid.UUID(id))
}
func (id SubscriptionDiscountID) String() string {
	return formatPrefixedID(subscriptionDiscountIDPrefix, uuid.UUID(id))
}
func (id CreditNoteID) String() string {
	return formatPrefixedID(creditNoteIDPrefix, uuid.UUID(id))
}
func (id CreditNoteLineID) String() string {
	return formatPrefixedID(creditNoteLineIDPrefix, uuid.UUID(id))
}
func (id InvoiceTaxLineID) String() string {
	return formatPrefixedID(invoiceTaxLineIDPrefix, uuid.UUID(id))
}
func (id AddressID) String() string {
	return formatPrefixedID(addressIDPrefix, uuid.UUID(id))
}
func (id ShippingRateID) String() string {
	return formatPrefixedID(shippingRateIDPrefix, uuid.UUID(id))
}
func (id CustomerPriceOverrideID) String() string {
	return formatPrefixedID(customerPriceOverrideIDPrefix, uuid.UUID(id))
}
func (id CommitID) String() string {
	return formatPrefixedID(commitIDPrefix, uuid.UUID(id))
}
func (id CommitInstallmentID) String() string {
	return formatPrefixedID(commitInstallmentIDPrefix, uuid.UUID(id))
}

func (id CustomerID) MarshalText() ([]byte, error)              { return []byte(id.String()), nil }
func (id ProductID) MarshalText() ([]byte, error)               { return []byte(id.String()), nil }
func (id SubscriptionID) MarshalText() ([]byte, error)          { return []byte(id.String()), nil }
func (id SubscriptionItemID) MarshalText() ([]byte, error)      { return []byte(id.String()), nil }
func (id PaymentID) MarshalText() ([]byte, error)               { return []byte(id.String()), nil }
func (id PaymentMethodID) MarshalText() ([]byte, error)         { return []byte(id.String()), nil }
func (id MandateID) MarshalText() ([]byte, error)               { return []byte(id.String()), nil }
func (id InvoiceID) MarshalText() ([]byte, error)               { return []byte(id.String()), nil }
func (id InvoiceLineID) MarshalText() ([]byte, error)           { return []byte(id.String()), nil }
func (id PaymentAttemptID) MarshalText() ([]byte, error)        { return []byte(id.String()), nil }
func (id PSPID) MarshalText() ([]byte, error)                   { return []byte(id.String()), nil }
func (id CustomerSessionID) MarshalText() ([]byte, error)       { return []byte(id.String()), nil }
func (id DiscountID) MarshalText() ([]byte, error)              { return []byte(id.String()), nil }
func (id DiscountCodeID) MarshalText() ([]byte, error)          { return []byte(id.String()), nil }
func (id CustomerDiscountID) MarshalText() ([]byte, error)      { return []byte(id.String()), nil }
func (id SubscriptionDiscountID) MarshalText() ([]byte, error)  { return []byte(id.String()), nil }
func (id CreditNoteID) MarshalText() ([]byte, error)            { return []byte(id.String()), nil }
func (id CreditNoteLineID) MarshalText() ([]byte, error)        { return []byte(id.String()), nil }
func (id InvoiceTaxLineID) MarshalText() ([]byte, error)        { return []byte(id.String()), nil }
func (id AddressID) MarshalText() ([]byte, error)               { return []byte(id.String()), nil }
func (id ShippingRateID) MarshalText() ([]byte, error)          { return []byte(id.String()), nil }
func (id CustomerPriceOverrideID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id CommitID) MarshalText() ([]byte, error)                { return []byte(id.String()), nil }
func (id CommitInstallmentID) MarshalText() ([]byte, error)     { return []byte(id.String()), nil }

func (id *CustomerID) UnmarshalText(text []byte) error {
	parsed, err := ParseCustomerID(string(text))
	*id = parsed
	return err
}
func (id *ProductID) UnmarshalText(text []byte) error {
	parsed, err := ParseProductID(string(text))
	*id = parsed
	return err
}

func (id *SubscriptionID) UnmarshalText(text []byte) error {
	parsed, err := ParseSubscriptionID(string(text))
	*id = parsed
	return err
}
func (id *SubscriptionItemID) UnmarshalText(text []byte) error {
	parsed, err := ParseSubscriptionItemID(string(text))
	*id = parsed
	return err
}
func (id *PaymentID) UnmarshalText(text []byte) error {
	parsed, err := ParsePaymentID(string(text))
	*id = parsed
	return err
}
func (id *PaymentMethodID) UnmarshalText(text []byte) error {
	parsed, err := ParsePaymentMethodID(string(text))
	*id = parsed
	return err
}
func (id *MandateID) UnmarshalText(text []byte) error {
	parsed, err := ParseMandateID(string(text))
	*id = parsed
	return err
}
func (id *InvoiceID) UnmarshalText(text []byte) error {
	parsed, err := ParseInvoiceID(string(text))
	*id = parsed
	return err
}
func (id *InvoiceLineID) UnmarshalText(text []byte) error {
	parsed, err := ParseInvoiceLineID(string(text))
	*id = parsed
	return err
}
func (id *PaymentAttemptID) UnmarshalText(text []byte) error {
	parsed, err := ParsePaymentAttemptID(string(text))
	*id = parsed
	return err
}
func (id *PSPID) UnmarshalText(text []byte) error {
	parsed, err := ParsePSPID(string(text))
	*id = parsed
	return err
}
func (id *CustomerSessionID) UnmarshalText(text []byte) error {
	parsed, err := ParseCustomerSessionID(string(text))
	*id = parsed
	return err
}
func (id *DiscountID) UnmarshalText(text []byte) error {
	parsed, err := ParseDiscountID(string(text))
	*id = parsed
	return err
}
func (id *DiscountCodeID) UnmarshalText(text []byte) error {
	parsed, err := ParseDiscountCodeID(string(text))
	*id = parsed
	return err
}
func (id *CustomerDiscountID) UnmarshalText(text []byte) error {
	parsed, err := ParseCustomerDiscountID(string(text))
	*id = parsed
	return err
}
func (id *SubscriptionDiscountID) UnmarshalText(text []byte) error {
	parsed, err := ParseSubscriptionDiscountID(string(text))
	*id = parsed
	return err
}
func (id *CreditNoteID) UnmarshalText(text []byte) error {
	parsed, err := ParseCreditNoteID(string(text))
	*id = parsed
	return err
}
func (id *CreditNoteLineID) UnmarshalText(text []byte) error {
	parsed, err := ParseCreditNoteLineID(string(text))
	*id = parsed
	return err
}
func (id *InvoiceTaxLineID) UnmarshalText(text []byte) error {
	parsed, err := ParseInvoiceTaxLineID(string(text))
	*id = parsed
	return err
}
func (id *AddressID) UnmarshalText(text []byte) error {
	parsed, err := ParseAddressID(string(text))
	*id = parsed
	return err
}
func (id *ShippingRateID) UnmarshalText(text []byte) error {
	parsed, err := ParseShippingRateID(string(text))
	*id = parsed
	return err
}
func (id *CustomerPriceOverrideID) UnmarshalText(text []byte) error {
	parsed, err := ParseCustomerPriceOverrideID(string(text))
	*id = parsed
	return err
}
func (id *CommitID) UnmarshalText(text []byte) error {
	parsed, err := ParseCommitID(string(text))
	*id = parsed
	return err
}
func (id *CommitInstallmentID) UnmarshalText(text []byte) error {
	parsed, err := ParseCommitInstallmentID(string(text))
	*id = parsed
	return err
}

func formatPrefixedID(prefix string, u uuid.UUID) string {
	if u == uuid.Nil {
		return ""
	}
	return prefix + u.String()
}

// parsePrefixedID accepts "" (the zero id) or prefix followed by a canonical
// UUID. It never accepts a bare UUID for a prefixed kind, nor a prefixed
// value for a plain one, so a price id can never be read where a product id
// is expected.
func parsePrefixedID(kind, prefix, s string) (uuid.UUID, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return uuid.Nil, nil
	}
	body, ok := strings.CutPrefix(s, prefix)
	if !ok || len(body) != 36 {
		return uuid.Nil, fmt.Errorf("invalid %s id %q: expected %s<uuid>", kind, s, prefix)
	}
	u, err := uuid.Parse(body)
	if err != nil || u == uuid.Nil {
		return uuid.Nil, fmt.Errorf("invalid %s id %q: expected %s<uuid>", kind, s, prefix)
	}
	return u, nil
}

// RenewalID names one paid period that came due: its subscription and the
// instant it came due, spelled cyc_<subscription uuid>_<due in unix
// microseconds>. The zero id is "".
type RenewalID struct {
	Subscription SubscriptionID
	DueAt        time.Time
}

// NewRenewalID is the renewal of subscription due at due.
func NewRenewalID(subscription SubscriptionID, due time.Time) RenewalID {
	return RenewalID{Subscription: subscription, DueAt: due.UTC().Truncate(time.Microsecond)}
}

// ParseRenewalID reads a renewal id's spelling; "" is the zero id.
func ParseRenewalID(s string) (RenewalID, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return RenewalID{}, nil
	}
	body, ok := strings.CutPrefix(s, renewalIDPrefix)
	sub, due, cut := strings.Cut(body, "_")
	u, err := uuid.Parse(sub)
	micros, dueErr := strconv.ParseInt(due, 10, 64)
	if !ok || !cut || len(sub) != 36 || err != nil || u == uuid.Nil || dueErr != nil || strconv.FormatInt(micros, 10) != due {
		return RenewalID{}, fmt.Errorf("invalid renewal id %q: expected %s<subscription uuid>_<due in unix microseconds>", s, renewalIDPrefix)
	}
	return RenewalID{Subscription: SubscriptionID(u), DueAt: time.UnixMicro(micros).UTC()}, nil
}

func (id RenewalID) IsZero() bool { return uuid.UUID(id.Subscription) == uuid.Nil }

// String is the wire spelling; the zero id is "".
func (id RenewalID) String() string {
	if id.IsZero() {
		return ""
	}
	return renewalIDPrefix + uuid.UUID(id.Subscription).String() + "_" + strconv.FormatInt(id.DueAt.UnixMicro(), 10)
}

func (id RenewalID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

func (id *RenewalID) UnmarshalText(text []byte) error {
	parsed, err := ParseRenewalID(string(text))
	*id = parsed
	return err
}
