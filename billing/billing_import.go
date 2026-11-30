package billing

import (
	"strings"
	"time"
)

// DeclaredBilling is one batch of a merchant's book from another billing
// system: only what its provider cannot tell OpenRails. Customers, their links
// to provider records, which product each provider subscription grants, how
// and why one ended, comps and one-off sales' access. It carries no money and
// no provider-statable dates: a read of the provider supplies those.
//
// A book is keyed by its rows' source ids and may be posted again at any time:
// each run creates what is new and fills in what the book owns (an end's cancel
// type and feedback, an end no provider read has settled), and never changes a
// fact a provider read established. A book never cancels anything: a row it
// omits is not visited.
type DeclaredBilling struct {
	// AsOf is when the source's book was read. A comp that names no start
	// starts here.
	AsOf time.Time `json:"as_of"`
	// DefaultPSP attributes every provider row that names no PSP of its own. A
	// row that resolves to neither refuses the whole book.
	DefaultPSP     PSPRef                  `json:"default_psp,omitzero"`
	Customers      []DeclaredCustomer      `json:"customers,omitempty"`
	PaymentMethods []DeclaredPaymentMethod `json:"payment_methods,omitempty"`
	// PSPCustomers link customers to their customer objects at a PSP, so
	// later provider events on them attribute to the customer.
	PSPCustomers  []DeclaredPSPCustomer  `json:"psp_customers,omitempty"`
	Subscriptions []DeclaredSubscription `json:"subscriptions,omitempty"`
	// AdminGrants are comped access windows with no payment behind them.
	AdminGrants []DeclaredAdminGrant `json:"admin_grants,omitempty"`
	// Purchases are one-off sales: the access each grants. Their money is read
	// from the provider by transaction id.
	Purchases []DeclaredPurchase `json:"purchases,omitempty"`
}

// DeclaredCustomer ensures a customer row for a host subject. Who the
// customer is comes from the host's directory, never the import.
type DeclaredCustomer struct {
	Customer CustomerID `json:"customer"`
}

// PSPRef names the PSP a declared row belongs to: the psps row id, or the
// merchant's manifest PSP key. Exactly one form is set.
type PSPRef struct {
	ID  *PSPID `json:"id,omitempty"`
	Key string `json:"key,omitempty"`
}

// ParsePSPRef reads a PSP named by id (psp_…) or key: the inverse of
// String. A psp_ prefix that is no id is an error.
func ParsePSPRef(s string) (PSPRef, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, pspIDPrefix) {
		return PSPRef{Key: s}, nil
	}
	id, err := ParsePSPID(s)
	if err != nil {
		return PSPRef{}, err
	}
	return PSPRef{ID: &id}, nil
}

// IsZero reports whether the ref names nothing.
func (r PSPRef) IsZero() bool {
	return (r.ID == nil || r.ID.IsZero()) && strings.TrimSpace(r.Key) == ""
}

func (r PSPRef) String() string {
	if r.ID != nil && !r.ID.IsZero() {
		return r.ID.String()
	}
	return strings.TrimSpace(r.Key)
}

// DeclaredPaymentMethod is a reference to a card a PSP stores for the
// customer, idempotent by (psp, rail_customer_ref, rail_method_ref). Its
// display facts are read from the provider.
type DeclaredPaymentMethod struct {
	Customer CustomerID `json:"customer"`
	Rail     Rail       `json:"rail"`
	// PSP is the account holding the vault entry; falls back to DefaultPSP.
	PSP             PSPRef `json:"psp,omitzero"`
	RailCustomerRef string `json:"rail_customer_ref"`
	RailMethodRef   string `json:"rail_method_ref"`
}

// DeclaredPSPCustomer is a customer's customer object at one PSP (a Stripe
// cus_), on a rail that has one. It is recorded unless the customer already
// maps another one there: that one is kept and Reasons[SourceID] says so. A
// ref another customer holds refuses the book.
type DeclaredPSPCustomer struct {
	SourceID string     `json:"source_id,omitempty"`
	Customer CustomerID `json:"customer"`
	Rail     Rail       `json:"rail"`
	// PSP is the account holding the customer; falls back to DefaultPSP.
	PSP               PSPRef `json:"psp,omitzero"`
	RemoteCustomerRef string `json:"remote_customer_ref"`
}

// DeclaredSubscription is a provider subscription (NMI, Stripe or CCBill) and
// what it grants. It lands unverified, awaiting its provider's read, which
// states its start, period, terms and payments; with End it lands canceled.
type DeclaredSubscription struct {
	// SourceID is the host's stable id of the subscription.
	SourceID string     `json:"source_id"`
	Customer CustomerID `json:"customer"`
	// Price is the provider price of its PSP mapping what the subscription
	// bills; a source that does not know it names the Product it grants
	// instead. Exactly one of the two is set.
	Price              PriceID   `json:"price,omitzero"`
	Product            ProductID `json:"product,omitzero"`
	Rail               Rail      `json:"rail"`
	RailSubscriptionID string    `json:"rail_subscription_id"`
	// PSP is the merchant account owning this subscription at the provider;
	// falls back to DefaultPSP.
	PSP PSPRef `json:"psp,omitzero"`
	// End is how the subscription ended, when its source recorded that it did.
	End *DeclaredEnd `json:"end,omitempty"`
}

// DeclaredEnd is how a subscription ended, as its source recorded it. Each
// field is optional: what the source did not record stays unknown, never
// defaulted.
type DeclaredEnd struct {
	// At is when its access ended.
	At time.Time `json:"at,omitzero"`
	// CanceledAt is when the cancel was decided, never after AsOf or At.
	CanceledAt *time.Time `json:"canceled_at,omitempty"`
	// CancelType is why it ended.
	CancelType CancelType `json:"cancel_type,omitempty"`
	// Feedback is what the customer said when they left, verbatim.
	Feedback string `json:"feedback,omitempty"`
}

// CancelType is why a subscription ended, as a book states it.
type CancelType string

const (
	// CancelTypeUser: the customer canceled.
	CancelTypeUser CancelType = "user"
	// CancelTypeMerchant: the merchant canceled it.
	CancelTypeMerchant CancelType = "merchant"
	// CancelTypeExpired: a payment failed and was not recovered.
	CancelTypeExpired CancelType = "expired"
	// CancelTypeChargeback: a chargeback ended it.
	CancelTypeChargeback CancelType = "chargeback"
)

// DeclaredAdminGrant is a comped product window with no payment behind it,
// keyed by SourceID within the merchant and landed once. A zero StartsAt
// starts at the book's AsOf; a nil EndsAt is indefinite. Omitting a grant does
// not remove it.
type DeclaredAdminGrant struct {
	Customer CustomerID `json:"customer"`
	Product  ProductID  `json:"product"`
	SourceID string     `json:"source_id"`
	StartsAt time.Time  `json:"starts_at,omitzero"`
	EndsAt   *time.Time `json:"ends_at,omitempty"`
}

// DeclaredPurchase is a one-off sale: the access each of its lines grants
// from PaidAt, keyed by SourceID. TransactionID is the provider's id of the
// payment (a Solana signature on Solana); its amount is read from the
// provider.
type DeclaredPurchase struct {
	SourceID string     `json:"source_id"`
	Customer CustomerID `json:"customer"`
	Rail     Rail       `json:"rail"`
	// PSP is the account that took the payment; falls back to DefaultPSP.
	PSP           PSPRef                 `json:"psp,omitzero"`
	TransactionID string                 `json:"transaction_id"`
	PaidAt        time.Time              `json:"paid_at"`
	Lines         []DeclaredPurchaseLine `json:"lines"`
}

// DeclaredPurchaseLine is one product a purchase granted. AccessEndsAt ends
// its access; nil is indefinite.
type DeclaredPurchaseLine struct {
	Product      ProductID  `json:"product"`
	AccessEndsAt *time.Time `json:"access_ends_at,omitempty"`
}

// BillingImportResult reports each source id's outcome: Imported created it,
// Updated filled in what the book owns, Skipped found nothing new, Blocked
// did not land it. Reasons says why a source was blocked, or why a book fact
// was not applied. Customers and payment methods are idempotent upserts.
type BillingImportResult struct {
	Imported []string          `json:"imported"`
	Updated  []string          `json:"updated"`
	Skipped  []string          `json:"skipped"`
	Blocked  []string          `json:"blocked"`
	Reasons  map[string]string `json:"reasons"`
}
