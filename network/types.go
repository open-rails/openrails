package network

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
)

// Typed resource identifiers for the opt-in network schema. Each kind has a
// single prefixed wire spelling (prf_, nadr_, npm_, nlk_). The zero ID
// marshals to "" and "" decodes to the zero ID.
type (
	ProfileID       uuid.UUID
	AddressID       uuid.UUID
	PaymentMethodID uuid.UUID
	LinkID          uuid.UUID
)

const (
	profileIDPrefix       = "prf_"
	addressIDPrefix       = "nadr_"
	paymentMethodIDPrefix = "npm_"
	linkIDPrefix          = "nlk_"
)

func ParseProfileID(s string) (ProfileID, error) {
	u, err := parsePrefixedID("network profile", profileIDPrefix, s)
	return ProfileID(u), err
}

func ParseAddressID(s string) (AddressID, error) {
	u, err := parsePrefixedID("network address", addressIDPrefix, s)
	return AddressID(u), err
}

func ParsePaymentMethodID(s string) (PaymentMethodID, error) {
	u, err := parsePrefixedID("network payment method", paymentMethodIDPrefix, s)
	return PaymentMethodID(u), err
}

func ParseLinkID(s string) (LinkID, error) {
	u, err := parsePrefixedID("network link", linkIDPrefix, s)
	return LinkID(u), err
}

func (id ProfileID) UUID() uuid.UUID       { return uuid.UUID(id) }
func (id AddressID) UUID() uuid.UUID       { return uuid.UUID(id) }
func (id PaymentMethodID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id LinkID) UUID() uuid.UUID          { return uuid.UUID(id) }

func (id ProfileID) IsZero() bool       { return uuid.UUID(id) == uuid.Nil }
func (id AddressID) IsZero() bool       { return uuid.UUID(id) == uuid.Nil }
func (id PaymentMethodID) IsZero() bool { return uuid.UUID(id) == uuid.Nil }
func (id LinkID) IsZero() bool          { return uuid.UUID(id) == uuid.Nil }

func (id ProfileID) String() string { return formatPrefixedID(profileIDPrefix, uuid.UUID(id)) }
func (id AddressID) String() string { return formatPrefixedID(addressIDPrefix, uuid.UUID(id)) }
func (id PaymentMethodID) String() string {
	return formatPrefixedID(paymentMethodIDPrefix, uuid.UUID(id))
}
func (id LinkID) String() string { return formatPrefixedID(linkIDPrefix, uuid.UUID(id)) }

func (id ProfileID) MarshalText() ([]byte, error)       { return []byte(id.String()), nil }
func (id AddressID) MarshalText() ([]byte, error)       { return []byte(id.String()), nil }
func (id PaymentMethodID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id LinkID) MarshalText() ([]byte, error)          { return []byte(id.String()), nil }

func (id *ProfileID) UnmarshalText(text []byte) error {
	parsed, err := ParseProfileID(string(text))
	*id = parsed
	return err
}

func (id *AddressID) UnmarshalText(text []byte) error {
	parsed, err := ParseAddressID(string(text))
	*id = parsed
	return err
}

func (id *PaymentMethodID) UnmarshalText(text []byte) error {
	parsed, err := ParsePaymentMethodID(string(text))
	*id = parsed
	return err
}

func (id *LinkID) UnmarshalText(text []byte) error {
	parsed, err := ParseLinkID(string(text))
	*id = parsed
	return err
}

func formatPrefixedID(prefix string, u uuid.UUID) string {
	if u == uuid.Nil {
		return ""
	}
	return prefix + u.String()
}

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

// Profile is a deployment-global customer profile in the opt-in network layer.
// Subject and ClaimedAt are nil for unclaimed guest profiles created from a
// guest checkout email; saved addresses and saved payment methods strictly
// require a claimed profile.
type Profile struct {
	ID                     ProfileID        `json:"id"`
	Issuer                 string           `json:"issuer"`
	TenantID               uuid.UUID        `json:"tenant_id"`
	Subject                *uuid.UUID       `json:"subject,omitempty"`
	Email                  string           `json:"email,omitempty"`
	Phone                  string           `json:"phone,omitempty"`
	FullName               string           `json:"full_name,omitempty"`
	DefaultAddressID       *AddressID       `json:"default_address_id,omitempty"`
	DefaultPaymentMethodID *PaymentMethodID `json:"default_payment_method_id,omitempty"`
	TermsVersion           string           `json:"terms_version,omitempty"`
	ClaimedAt              *time.Time       `json:"claimed_at,omitempty"`
	Status                 ProfileStatus    `json:"status"`
	CreatedAt              time.Time        `json:"created_at"`
	UpdatedAt              time.Time        `json:"updated_at"`
}

// Claimed reports whether the profile has been claimed by a verified subject.
func (p Profile) Claimed() bool {
	return p.ClaimedAt != nil && p.Subject != nil
}

// Address is a saved shipping or billing address belonging to a claimed network profile.
type Address struct {
	ID            AddressID              `json:"id"`
	ProfileID     ProfileID              `json:"profile_id"`
	Label         string                 `json:"label,omitempty"`
	RecipientName string                 `json:"recipient_name,omitempty"`
	Phone         string                 `json:"phone,omitempty"`
	Address       billing.BillingAddress `json:"address"`
	Default       bool                   `json:"default"`
	CreatedAt     time.Time              `json:"created_at"`
	UpdatedAt     time.Time              `json:"updated_at"`
}

// AddressList holds a profile's saved addresses alongside its default address pointer.
type AddressList struct {
	Items            []Address  `json:"items"`
	DefaultAddressID *AddressID `json:"default_address_id,omitempty"`
}

// PaymentMethod is a network-vaulted payment method belonging to a claimed
// network profile. VaultTokenRef is internal custody metadata and is always
// omitted from JSON serialization and string formatting.
type PaymentMethod struct {
	ID             PaymentMethodID `json:"id"`
	ProfileID      ProfileID       `json:"profile_id"`
	VaultNamespace string          `json:"vault_namespace"`
	VaultTokenRef  string
	CardBrand      string                  `json:"card_brand,omitempty"`
	CardLast4      string                  `json:"card_last4,omitempty"`
	CardExpMonth   int                     `json:"card_exp_month,omitempty"`
	CardExpYear    int                     `json:"card_exp_year,omitempty"`
	Fingerprint    string                  `json:"fingerprint,omitempty"`
	BillingDetails *billing.BillingDetails `json:"billing_details,omitempty"`
	TermsVersion   string                  `json:"terms_version,omitempty"`
	Status         PaymentMethodStatus     `json:"status"`
	Default        bool                    `json:"default"`
	CreatedAt      time.Time               `json:"created_at"`
	RemovedAt      *time.Time              `json:"removed_at,omitempty"`
}

type paymentMethodWire struct {
	ID             PaymentMethodID         `json:"id"`
	ProfileID      ProfileID               `json:"profile_id"`
	VaultNamespace string                  `json:"vault_namespace"`
	CardBrand      string                  `json:"card_brand,omitempty"`
	CardLast4      string                  `json:"card_last4,omitempty"`
	CardExpMonth   int                     `json:"card_exp_month,omitempty"`
	CardExpYear    int                     `json:"card_exp_year,omitempty"`
	Fingerprint    string                  `json:"fingerprint,omitempty"`
	BillingDetails *billing.BillingDetails `json:"billing_details,omitempty"`
	TermsVersion   string                  `json:"terms_version,omitempty"`
	Status         PaymentMethodStatus     `json:"status"`
	Default        bool                    `json:"default"`
	CreatedAt      time.Time               `json:"created_at"`
	RemovedAt      *time.Time              `json:"removed_at,omitempty"`
}

// MarshalJSON redacts VaultTokenRef so vault references never cross wire boundaries.
func (pm PaymentMethod) MarshalJSON() ([]byte, error) {
	return json.Marshal(paymentMethodWire{
		ID:             pm.ID,
		ProfileID:      pm.ProfileID,
		VaultNamespace: pm.VaultNamespace,
		CardBrand:      pm.CardBrand,
		CardLast4:      pm.CardLast4,
		CardExpMonth:   pm.CardExpMonth,
		CardExpYear:    pm.CardExpYear,
		Fingerprint:    pm.Fingerprint,
		BillingDetails: pm.BillingDetails,
		TermsVersion:   pm.TermsVersion,
		Status:         pm.Status,
		Default:        pm.Default,
		CreatedAt:      pm.CreatedAt,
		RemovedAt:      pm.RemovedAt,
	})
}

// UnmarshalJSON decodes the public wire representation while never accepting VaultTokenRef from JSON.
func (pm *PaymentMethod) UnmarshalJSON(data []byte) error {
	var w paymentMethodWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*pm = PaymentMethod{
		ID:             w.ID,
		ProfileID:      w.ProfileID,
		VaultNamespace: w.VaultNamespace,
		CardBrand:      w.CardBrand,
		CardLast4:      w.CardLast4,
		CardExpMonth:   w.CardExpMonth,
		CardExpYear:    w.CardExpYear,
		Fingerprint:    w.Fingerprint,
		BillingDetails: w.BillingDetails,
		TermsVersion:   w.TermsVersion,
		Status:         w.Status,
		Default:        w.Default,
		CreatedAt:      w.CreatedAt,
		RemovedAt:      w.RemovedAt,
	}
	return nil
}

// String redacts VaultTokenRef from log or debug output.
func (pm PaymentMethod) String() string {
	return fmt.Sprintf("PaymentMethod{ID:%s ProfileID:%s Status:%s Brand:%s Last4:%s}", pm.ID, pm.ProfileID, pm.Status, pm.CardBrand, pm.CardLast4)
}

// GoString redacts VaultTokenRef from %#v formatting.
func (pm PaymentMethod) GoString() string { return pm.String() }

// PaymentMethodList holds a profile's non-removed payment methods alongside its default pointer.
type PaymentMethodList struct {
	Items                  []PaymentMethod  `json:"items"`
	DefaultPaymentMethodID *PaymentMethodID `json:"default_payment_method_id,omitempty"`
}

// CustomerLink records a network profile's explicit link to a merchant-scoped
// billing.CustomerID. Each (ProfileID, MerchantID) pair uses a distinct random
// billing.CustomerID so merchants cannot correlate shoppers across stores.
type CustomerLink struct {
	ID           LinkID             `json:"id"`
	ProfileID    ProfileID          `json:"profile_id"`
	MerchantID   billing.MerchantID `json:"merchant_id"`
	CustomerID   billing.CustomerID `json:"customer_id"`
	Method       LinkMethod         `json:"method"`
	TermsVersion string             `json:"terms_version,omitempty"`
	Status       LinkStatus         `json:"status"`
	LinkedAt     time.Time          `json:"linked_at"`
	RevokedAt    *time.Time         `json:"revoked_at,omitempty"`
	RevokedBy    LinkRevokedBy      `json:"revoked_by,omitempty"`
}

// ProvisionedMethod tracks a merchant-scoped billing.PaymentMethodID provisioned
// from a network payment method (for example, to back recurring mandates).
type ProvisionedMethod struct {
	ProfileID              ProfileID               `json:"profile_id"`
	NetworkPaymentMethodID PaymentMethodID         `json:"network_payment_method_id"`
	MerchantID             billing.MerchantID      `json:"merchant_id"`
	CustomerID             billing.CustomerID      `json:"customer_id"`
	PaymentMethodID        billing.PaymentMethodID `json:"payment_method_id"`
	Removed                bool                    `json:"removed"`
	CreatedAt              time.Time               `json:"created_at"`
	RemovedAt              *time.Time              `json:"removed_at,omitempty"`
}

// ClaimedProfileInput identifies a verified subject when creating or loading a claimed profile.
type ClaimedProfileInput struct {
	Issuer       string
	TenantID     uuid.UUID
	Subject      uuid.UUID
	Email        string
	Phone        string
	FullName     string
	TermsVersion string
}

// UnclaimedGuestInput identifies a guest checkout email when creating or loading an unclaimed profile.
type UnclaimedGuestInput struct {
	Issuer       string
	TenantID     uuid.UUID
	Email        string
	Phone        string
	FullName     string
	TermsVersion string
}

// ClaimGuestProfileInput binds a verified subject to an existing unclaimed guest profile.
type ClaimGuestProfileInput struct {
	ProfileID    ProfileID
	Issuer       string
	TenantID     uuid.UUID
	Subject      uuid.UUID
	Email        string
	TermsVersion string
}

// UpdateProfileParams updates contact details on an active profile. Nil fields are left unchanged.
type UpdateProfileParams struct {
	Email        *string
	Phone        *string
	FullName     *string
	TermsVersion *string
}

// CreateAddressParams creates a saved address for a claimed profile.
type CreateAddressParams struct {
	Label         string
	RecipientName string
	Phone         string
	Address       billing.BillingAddress
	SetDefault    bool
}

// UpdateAddressParams updates an existing saved address. Nil fields are left unchanged.
type UpdateAddressParams struct {
	Label         *string
	RecipientName *string
	Phone         *string
	Address       *billing.BillingAddress
	SetDefault    *bool
}

// SavePaymentMethodParams stores a network-vaulted payment method for a claimed profile.
type SavePaymentMethodParams struct {
	VaultNamespace string
	VaultTokenRef  string
	CardBrand      string
	CardLast4      string
	CardExpMonth   int
	CardExpYear    int
	Fingerprint    string
	BillingDetails *billing.BillingDetails
	TermsVersion   string
	SetDefault     bool
}

// EnsureLinkParams creates or returns the active link between a profile and a merchant.
// When CustomerID is zero, the store mints a fresh random billing.CustomerID.
type EnsureLinkParams struct {
	ProfileID    ProfileID
	MerchantID   billing.MerchantID
	CustomerID   billing.CustomerID
	Method       LinkMethod
	TermsVersion string
}

// MerchantRetirementResult summarizes network rows updated when a merchant is retired.
type MerchantRetirementResult struct {
	LinksRevoked                    int64
	ProvisionedMethodsMarkedRemoved int64
}

// CustomerErasureResult summarizes network rows updated when a merchant erases a customer.
type CustomerErasureResult struct {
	LinksRevoked                    int64
	ProvisionedMethodsMarkedRemoved int64
}

var iso2CountryPattern = regexp.MustCompile(`^[A-Z]{2}$`)

// NormalizeAddress validates and canonicalizes a network address:
// Line1 must be non-empty, Country must be an ISO 3166-1 alpha-2 code (normalized
// uppercase), and only BillingAddress fields are kept.
func NormalizeAddress(in billing.BillingAddress) (billing.BillingAddress, error) {
	line1, err := cleanRequiredText(in.Line1, "address.line1", 255)
	if err != nil {
		return billing.BillingAddress{}, err
	}
	countryRaw, err := cleanRequiredText(in.Country, "address.country", 2)
	if err != nil {
		return billing.BillingAddress{}, fmt.Errorf("%w: address.country must be a 2-letter ISO 3166-1 alpha-2 code", ErrInvalid)
	}
	country := strings.ToUpper(countryRaw)
	if !iso2CountryPattern.MatchString(country) {
		return billing.BillingAddress{}, fmt.Errorf("%w: address.country must be a 2-letter ISO 3166-1 alpha-2 code", ErrInvalid)
	}
	line2, err := cleanOptionalText(in.Line2, "address.line2", 255)
	if err != nil {
		return billing.BillingAddress{}, err
	}
	city, err := cleanOptionalText(in.City, "address.city", 128)
	if err != nil {
		return billing.BillingAddress{}, err
	}
	state, err := cleanOptionalText(in.State, "address.state", 64)
	if err != nil {
		return billing.BillingAddress{}, err
	}
	postalCode, err := cleanOptionalText(in.PostalCode, "address.postal_code", 32)
	if err != nil {
		return billing.BillingAddress{}, err
	}
	return billing.BillingAddress{
		Line1:      &line1,
		Line2:      line2,
		City:       city,
		State:      state,
		PostalCode: postalCode,
		Country:    &country,
	}, nil
}

func cleanRequiredText(v *string, field string, maxLen int) (string, error) {
	if v == nil {
		return "", fmt.Errorf("%w: %s is required", ErrInvalid, field)
	}
	s := strings.TrimSpace(*v)
	if s == "" {
		return "", fmt.Errorf("%w: %s is required", ErrInvalid, field)
	}
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("%w: %s contains invalid characters", ErrInvalid, field)
	}
	if utf8.RuneCountInString(s) > maxLen {
		return "", fmt.Errorf("%w: %s exceeds %d characters", ErrInvalid, field, maxLen)
	}
	return s, nil
}

func cleanOptionalText(v *string, field string, maxLen int) (*string, error) {
	if v == nil {
		return nil, nil
	}
	s := strings.TrimSpace(*v)
	if s == "" {
		return nil, nil
	}
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return nil, fmt.Errorf("%w: %s contains invalid characters", ErrInvalid, field)
	}
	if utf8.RuneCountInString(s) > maxLen {
		return nil, fmt.Errorf("%w: %s exceeds %d characters", ErrInvalid, field, maxLen)
	}
	return &s, nil
}
