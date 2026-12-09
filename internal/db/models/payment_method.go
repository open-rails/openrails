package models

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/open-rails/openrails/billing"

	"github.com/google/uuid"
)

// PaymentMethod is a stored payment method on any rail.
type PaymentMethod struct {
	ID uuid.UUID `json:"id"`
	// CustomerID is the host's subject UUID within MerchantID.
	CustomerID uuid.UUID `json:"customer_id,omitempty"`
	Rail       Rail      `json:"rail"` // Rail: nmi, ccbill, solana

	// PspID is the PSP whose own vault holds the card, the only PSP that may
	// charge it; nil for a neutral vault's card (custodians.Custodian).
	PspID *uuid.UUID `json:"psp_id"`

	// Rail handles: a customer-scope ref and an instrument-scope ref. For NMI
	// the customer-scope ref is per card: OpenRails mints one vault customer
	// per card, so the person exists only as the local customer_id.
	RailCustomerRef string `json:"-"` // NMI customer_vault_id (per card); "" for Stripe, see psp_customers
	RailMethodRef   string `json:"-"` // instrument-scope handle (NMI billing_id — legacy imports only; Stripe pm_, Spreedly/HyperSwitch token)

	// CustodianID is the vault holding the card and Custodian its kind (the
	// Custodian* constants). CCBill and Solana store no instrument: no
	// payment_methods row.
	Custodian   string    `json:"-"`
	CustodianID uuid.UUID `json:"-"`

	// Neutral-vault fields: Fingerprint is the vault's stable PAN
	// fingerprint; ChargeVia routes pan_proxy|network_token.
	Fingerprint          string `json:"-"`
	NetworkTokenID       string `json:"-"`
	NetworkTokenStatus   string `json:"-"`
	NetworkTokenPAR      string `json:"-"`
	NetworkTransactionID string `json:"-"`
	ChargeVia            string `json:"-"`

	// Status is active, closed, replaced or removed; only active is charged
	// and the others are final.
	Status        string     `json:"status"`
	SyncStatus    SyncStatus `json:"sync_status"`
	SyncCheckedAt *time.Time `json:"-"`
	ReplacedByID  *uuid.UUID `json:"-"`
	// SetupRef is the provider's setup awaiting the customer while Status is
	// requires_action.
	SetupRef string `json:"-"`
	// Capture retains the private, encrypted authority of a custodian card save.
	Capture json.RawMessage `json:"-"`
	// ContactCardholderAt is when the issuer last asked for the cardholder.
	ContactCardholderAt *time.Time `json:"-"`

	// Erasure & retention state.
	ErasureOperationID *uuid.UUID `json:"-"`
	ErasedAt           *time.Time `json:"-"`
	ErasedBy           string     `json:"-"`
	ErasureReason      string     `json:"-"`
	RetentionDueAt     *time.Time `json:"-"`
	VaultEnvironment   string     `json:"-"`

	Card           Card                    `json:"card"`
	BillingDetails *billing.BillingDetails `json:"billing_details,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// Relationships
	Subscriptions []*Subscription `json:"subscriptions,omitempty"`
}

// Chargeable reports whether the method can be charged now: active and neither
// erased nor fenced for erasure.
func (pm *PaymentMethod) Chargeable() bool {
	return pm.Status == "active" && pm.ErasedAt == nil && pm.ErasureOperationID == nil
}

// HoldingPSP is the PSP whose own vault holds the card; uuid.Nil for a
// neutral vault's card.
func (pm *PaymentMethod) HoldingPSP() uuid.UUID {
	if pm.PspID == nil {
		return uuid.Nil
	}
	return *pm.PspID
}

// InPSPVault reports a card in a PSP's own vault, chargeable by that PSP alone.
func (pm *PaymentMethod) InPSPVault() bool { return pm.PspID != nil }

// Card is a stored card's display facts. A zero field is one the provider did
// not report.
type Card struct {
	Brand string `json:"brand"`
	Last4 string `json:"last4"`
	// ExpMonth (1-12) and ExpYear (four digits) are both set or both zero.
	ExpMonth int `json:"exp_month"`
	ExpYear  int `json:"exp_year"`
}

// Expired reports whether the card's expiry month ended before now.
func (c Card) Expired(now time.Time) bool {
	return c.ExpYear != 0 && !now.Before(c.ExpiresAt())
}

// ExpiresAt is the first instant after the expiry month (UTC); zero when the
// expiry is unknown.
func (c Card) ExpiresAt() time.Time {
	if c.ExpYear == 0 || c.ExpMonth < 1 || c.ExpMonth > 12 {
		return time.Time{}
	}
	return time.Date(c.ExpYear, time.Month(c.ExpMonth), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
}

// ParseCard reads the display facts a provider or custodian reports: a brand,
// a last four or masked number, and an expiry spelled MMYY, MM/YY, MM-YY or
// MM/YYYY. A fact that does not parse is left unknown, never guessed.
func ParseCard(brand, number, expiry string) Card {
	c := Card{Brand: cardBrand(brand), Last4: cardLast4(number)}
	c.ExpMonth, c.ExpYear = cardExpiry(expiry)
	return c
}

func cardBrand(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" || len(v) > 30 {
		return ""
	}
	for _, r := range v {
		if !unicode.IsLetter(r) && r != ' ' && r != '-' && r != '_' {
			return ""
		}
	}
	return v
}

func cardLast4(v string) string {
	var digits []rune
	for _, r := range v {
		if r >= '0' && r <= '9' {
			digits = append(digits, r)
		}
	}
	if len(digits) < 4 {
		return ""
	}
	return string(digits[len(digits)-4:])
}

func cardExpiry(v string) (month, year int) {
	v = strings.TrimSpace(v)
	if len(v) == 4 && !strings.ContainsAny(v, "/-") {
		v = v[:2] + "/" + v[2:]
	}
	sep := "/"
	if strings.Contains(v, "-") {
		sep = "-"
	}
	m, y, ok := strings.Cut(v, sep)
	m, y = strings.TrimSpace(m), strings.TrimSpace(y)
	if !ok || len(m) < 1 || len(m) > 2 || (len(y) != 2 && len(y) != 4) || !allDigits(m) || !allDigits(y) {
		return 0, 0
	}
	month, _ = strconv.Atoi(m)
	year, _ = strconv.Atoi(y)
	if len(y) == 2 {
		year += 2000
	}
	if month < 1 || month > 12 || year < 2001 || year > 2099 {
		return 0, 0
	}
	return month, year
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// CardFromDetails reads a card's wire shape, keeping only well-formed facts.
func CardFromDetails(d *billing.CardDetails) Card {
	if d == nil {
		return Card{}
	}
	deref := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	c := ParseCard(deref(d.Brand), deref(d.Last4), "")
	if len(deref(d.Last4)) != 4 {
		c.Last4 = ""
	}
	if d.ExpMonth != nil && d.ExpYear != nil && *d.ExpMonth >= 1 && *d.ExpMonth <= 12 && *d.ExpYear >= 2000 && *d.ExpYear <= 2199 {
		c.ExpMonth, c.ExpYear = *d.ExpMonth, *d.ExpYear
	}
	return c
}

// Details is the card's wire shape; nil when nothing is known about it.
func (c Card) Details() *billing.CardDetails {
	if c == (Card{}) {
		return nil
	}
	out := &billing.CardDetails{}
	if c.Brand != "" {
		out.Brand = &c.Brand
	}
	if c.Last4 != "" {
		out.Last4 = &c.Last4
	}
	if c.ExpYear != 0 {
		month, year := c.ExpMonth, c.ExpYear
		out.ExpMonth, out.ExpYear = &month, &year
	}
	return out
}

// CardFromColumns reads a card's nullable columns.
func CardFromColumns(brand, last4 *string, month, year *int16) Card {
	c := Card{}
	if brand != nil {
		c.Brand = *brand
	}
	if last4 != nil {
		c.Last4 = *last4
	}
	if month != nil && year != nil {
		c.ExpMonth, c.ExpYear = int(*month), int(*year)
	}
	return c
}

// Columns is the card as its nullable columns: NULL for an unreported field.
func (c Card) Columns() (brand, last4 *string, month, year *int16) {
	if c.Brand != "" {
		brand = &c.Brand
	}
	if c.Last4 != "" {
		last4 = &c.Last4
	}
	if c.ExpMonth >= 1 && c.ExpMonth <= 12 && c.ExpYear >= 2000 && c.ExpYear <= 2199 {
		m, y := int16(c.ExpMonth), int16(c.ExpYear) // #nosec G115 -- bounded above
		month, year = &m, &y
	}
	return brand, last4, month, year
}

// Custodian kinds (custodians.kind, payment_methods.custodian); the DB CHECK
// pins the same set.
const (
	// CustodianNMI and CustodianStripe: a PSP's own vault, an NMI
	// customer_vault_id in its gateway or a Stripe pm_ on its account's
	// customer; only that PSP charges the card.
	CustodianNMI    = "nmi"
	CustodianStripe = "stripe"
	// CustodianBasisTheory: the PAN lives in the Basis Theory vault and is
	// proxied to the processor at charge time.
	CustodianBasisTheory = "basis_theory"
	CustodianHyperSwitch = "hyperswitch"
	// CustodianPlatform: the deployment's platform vault holds the card in the
	// merchant's partition; never a merchant declaration.
	CustodianPlatform = "platform"
)

// Custodians lists the custodian kinds in stable order.
func Custodians() []string {
	return []string{CustodianNMI, CustodianStripe, CustodianBasisTheory, CustodianHyperSwitch, CustodianPlatform}
}

// PSPVault reports a PSP's own vault kind: its cards are charged by the PSP
// it is bound to alone.
func PSPVault(kind string) bool { return kind == CustodianNMI || kind == CustodianStripe }

// PaymentMethodCharge is a payment method's last-charge health, derived from
// payments at query time, never stored.
type PaymentMethodCharge struct {
	LastChargedAt time.Time
	Status        string // completed | failed: the latest charge attempt's outcome
}

// BillingDetailsColumn is payment_methods.billing_details for d: its
// non-empty fields, trimmed; NULL when none.
func BillingDetailsColumn(d *billing.BillingDetails) ([]byte, error) {
	d = NormalizeBillingDetails(d)
	if d == nil {
		return nil, nil
	}
	put := func(m map[string]any, key string, v *string) {
		if v != nil {
			m[key] = *v
		}
	}
	out := map[string]any{}
	put(out, "name", d.Name)
	put(out, "email", d.Email)
	put(out, "phone", d.Phone)
	if a := d.Address; a != nil {
		address := map[string]any{}
		put(address, "line1", a.Line1)
		put(address, "line2", a.Line2)
		put(address, "city", a.City)
		put(address, "state", a.State)
		put(address, "postal_code", a.PostalCode)
		put(address, "country", a.Country)
		out["address"] = address
	}
	return json.Marshal(out)
}

// BillingDetailsFromColumn reads payment_methods.billing_details.
func BillingDetailsFromColumn(raw []byte) (*billing.BillingDetails, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var d billing.BillingDetails
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("models: decode payment_methods.billing_details: %w", err)
	}
	return NormalizeBillingDetails(&d), nil
}

// NormalizeBillingDetails trims d's fields and drops the empty ones; nil when
// none is left.
func NormalizeBillingDetails(d *billing.BillingDetails) *billing.BillingDetails {
	if d == nil {
		return nil
	}
	out := &billing.BillingDetails{Name: trimmed(d.Name), Email: trimmed(d.Email), Phone: trimmed(d.Phone)}
	if a := d.Address; a != nil {
		addr := &billing.BillingAddress{Line1: trimmed(a.Line1), Line2: trimmed(a.Line2), City: trimmed(a.City),
			State: trimmed(a.State), PostalCode: trimmed(a.PostalCode), Country: trimmed(a.Country)}
		if *addr != (billing.BillingAddress{}) {
			out.Address = addr
		}
	}
	if *out == (billing.BillingDetails{}) {
		return nil
	}
	return out
}

// MergeBillingDetails applies a customer's edit to a card's billing details:
// a field given replaces, an empty one clears, an absent one stays.
func MergeBillingDetails(cur, edit *billing.BillingDetails) *billing.BillingDetails {
	out := billing.BillingDetails{}
	if cur != nil {
		out = *cur
		if cur.Address != nil {
			addr := *cur.Address
			out.Address = &addr
		}
	}
	if edit == nil {
		return NormalizeBillingDetails(&out)
	}
	set := func(dst **string, v *string) {
		if v != nil {
			value := *v
			*dst = &value
		}
	}
	set(&out.Name, edit.Name)
	set(&out.Email, edit.Email)
	set(&out.Phone, edit.Phone)
	if a := edit.Address; a != nil {
		if out.Address == nil {
			out.Address = &billing.BillingAddress{}
		}
		set(&out.Address.Line1, a.Line1)
		set(&out.Address.Line2, a.Line2)
		set(&out.Address.City, a.City)
		set(&out.Address.State, a.State)
		set(&out.Address.PostalCode, a.PostalCode)
		set(&out.Address.Country, a.Country)
	}
	return NormalizeBillingDetails(&out)
}

func trimmed(s *string) *string {
	if s == nil {
		return nil
	}
	if v := strings.TrimSpace(*s); v != "" {
		return &v
	}
	return nil
}
