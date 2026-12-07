package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// MaxCustomerAddresses is the maximum number of saved addresses one customer
// may hold under a merchant.
const MaxCustomerAddresses = 50

// PostalAddress is a structured postal/shipping address stored on a saved
// customer address. Line1 and Country (ISO 3166-1 alpha-2) are required;
// optional fields are omitted when empty.
type PostalAddress struct {
	Line1      string `json:"line1"`
	Line2      string `json:"line2,omitempty"`
	City       string `json:"city,omitempty"`
	State      string `json:"state,omitempty"`
	PostalCode string `json:"postal_code,omitempty"`
	Country    string `json:"country"`
}

// CustomerAddress is one merchant-scoped saved postal/shipping address for a
// customer. Default is true when this address is the customer's current
// default_address_id.
type CustomerAddress struct {
	ID            AddressID     `json:"id"`
	CustomerID    CustomerID    `json:"customer_id"`
	Label         *string       `json:"label"`
	RecipientName string        `json:"recipient_name"`
	Phone         *string       `json:"phone"`
	Address       PostalAddress `json:"address"`
	Default       bool          `json:"default"`
	CreatedAt     time.Time     `json:"created_at"`
	UpdatedAt     time.Time     `json:"updated_at"`
}

// CustomerAddressList holds all saved addresses for one customer along with
// the customer's current default address pointer (null when unset).
type CustomerAddressList struct {
	Items            []CustomerAddress `json:"items"`
	DefaultAddressID *AddressID        `json:"default_address_id"`
}

// CreateCustomerAddressParams saves a new postal/shipping address for a
// customer. The customer's first saved address automatically becomes the
// default; subsequent addresses become the default when SetDefault is true.
type CreateCustomerAddressParams struct {
	Label         *string       `json:"label,omitempty"`
	RecipientName string        `json:"recipient_name"`
	Phone         *string       `json:"phone,omitempty"`
	Address       PostalAddress `json:"address"`
	SetDefault    bool          `json:"set_default,omitempty"`
}

// UpdateCustomerAddressParams updates the named fields of a saved customer
// address; omitted fields are unchanged. Setting Label or Phone to null (or
// empty) clears the field. SetDefault true makes this address the customer's
// default; SetDefault false clears the default pointer if this address is
// currently the default.
type UpdateCustomerAddressParams struct {
	Label         catalog.Field[string] `json:"label,omitzero"`
	RecipientName *string               `json:"recipient_name,omitempty"`
	Phone         catalog.Field[string] `json:"phone,omitzero"`
	Address       *PostalAddress        `json:"address,omitempty"`
	SetDefault    *bool                 `json:"set_default,omitempty"`
}
