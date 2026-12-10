package billing

import (
	"strings"
	"time"
)

// DeclaredBilling is one batch of a merchant's book from another billing
// system: only what its provider cannot tell OpenRails. Customers, their links
// to provider records, which product each provider subscription grants, how
// and why one ended, comps and one-off sales' access. It carries no money;
// optional pre-import subscription starts and closed historical access windows
// reconstruct history until a read of the provider settles live truth.
//
// A book is keyed by its rows' source ids, a provider subscription by its PSP
// and provider id, and is a delta: post only what is new or changed, as often
// as needed. Each run creates what is new and
// updates what the book owns (how and why a subscription ended, comps, card
// and customer links); it never changes a fact a read of the provider
// established, and a row it omits is not visited. A book never cancels
// anything at a provider.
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
	// CreatedAt is when the customer signed up in the source, never after
	// AsOf. It dates the customer: a later book may move it earlier, never
	// later, and it is never after the customer's first record in OpenRails
	// (a subscription's start, a payment, a grant or access).
	CreatedAt *time.Time `json:"created_at,omitempty"`
	// Contact is who the customer is in the source, kept as its contact
	// (dated AsOf: a newer directory report wins, and an erased contact stays
	// erased). A field it leaves empty keeps the kept value; a username
	// another of the merchant's customers holds is left out
	// (ImportReasonUsernameTaken, keyed by the customer's id).
	Contact *DeclaredContact `json:"contact,omitempty"`
}

// DeclaredContact is a customer's contact as its source records it.
type DeclaredContact struct {
	// Email is an address the person proved: a PSP import links a provider's
	// cards and subscriptions to the customer holding it. Omit one your
	// system never verified.
	Email    string `json:"email,omitempty"`
	Username string `json:"username,omitempty"`
	Name     string `json:"name,omitempty"`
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
// display facts are read from the provider. One another customer holds is
// refused alone (ImportReasonForeignCustomer), never reassigned.
// A source id re-sent with other references moves its active card to them.
type DeclaredPaymentMethod struct {
	SourceID string     `json:"source_id"`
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

// DeclaredAccessWindow is a closed historical access interval recorded by
// the host for an imported subscription (StartsAt < EndsAt <= min(AsOf, now)).
type DeclaredAccessWindow struct {
	StartsAt time.Time `json:"starts_at"`
	EndsAt   time.Time `json:"ends_at"`
}

// DeclaredSubscription is a provider subscription (NMI, Stripe or CCBill) and
// what it grants. It lands unverified, awaiting its provider's read, which
// states its start, period, terms and payments; with End it lands canceled.
type DeclaredSubscription struct {
	// SourceID correlates the host's declared row with its import result.
	SourceID string     `json:"source_id"`
	Customer CustomerID `json:"customer"`
	// Price is the provider price of its PSP mapping what the subscription
	// bills; a source that does not know it names the Product it grants
	// instead. Exactly one of the two is set.
	Price   PriceID   `json:"price,omitzero"`
	Product ProductID `json:"product,omitzero"`
	Rail    Rail      `json:"rail"`
	// RailSubscriptionID and the PSP identify the provider subscription. A
	// source that lost it names RailTransactionID instead, one charge of the
	// subscription (NMI): it lands as any other, holding its access, its
	// record PSPImportAwaitingSchedule until a read of the provider finds the
	// schedule that charge billed; later books name it by its SourceID.
	// Exactly one is set.
	RailSubscriptionID string `json:"rail_subscription_id,omitempty"`
	RailTransactionID  string `json:"rail_transaction_id,omitempty"`
	// PSP is the merchant account owning this subscription at the provider;
	// falls back to DefaultPSP.
	PSP PSPRef `json:"psp,omitzero"`
	// StartedAt is when the subscription began in the source, never in the
	// future and never after AsOf or End.At. Used to reconstruct pre-import
	// MRR history while awaiting a provider read; once a read settles the
	// subscription, the provider's facts govern.
	StartedAt *time.Time `json:"started_at,omitempty"`
	// History is closed historical access intervals recorded by the host
	// (StartsAt < EndsAt <= min(AsOf, now)) for reconstructing pre-import
	// membership history. Historical windows never grant live or future access.
	History []DeclaredAccessWindow `json:"history,omitempty"`
	// End is how the subscription ended, when its source recorded that it did.
	End *DeclaredEnd `json:"end,omitempty"`
}

// DeclaredEnd is how a subscription ended, as its source recorded it. Each
// field is optional: what the source did not record stays unknown, never
// defaulted. A later book's CancelType and CanceledAt replace an earlier
// one's; At applies only while no read of the provider has settled the
// subscription. An end of a subscription a read holds live ends nothing:
// it is kept for when a read ends it (ImportReasonLiveAtProvider). A book
// older (AsOf) than the subscription's latest applied declaration moves no
// end and only fills what that left unrecorded (ImportReasonSuperseded).
type DeclaredEnd struct {
	// At is when its access ended.
	At time.Time `json:"at,omitzero"`
	// CanceledAt is when the cancel was decided, never after AsOf or At.
	CanceledAt *time.Time `json:"canceled_at,omitempty"`
	// CancelType is why it ended. A customer's own words are not billing
	// facts: the host records them in User Intelligence, never here.
	CancelType CancelType `json:"cancel_type,omitempty"`
}

// CancelType is why a subscription ended. A book states one of the first
// four.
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
	// CancelTypeUpgrade: a tier upgrade superseded it.
	CancelTypeUpgrade CancelType = "upgrade"
	// CancelTypeProvider: its provider ended it.
	CancelTypeProvider CancelType = "provider"
	// CancelTypeAbandoned: its first payment never completed.
	CancelTypeAbandoned CancelType = "abandoned"
	// CancelTypeUnknown: its source recorded the end, not why.
	CancelTypeUnknown CancelType = "unknown"
)

// DeclaredAdminGrant is a comped product window with no payment behind it,
// keyed by SourceID within the merchant. A zero StartsAt starts at the book's
// AsOf; a nil EndsAt is indefinite. A later book may change the window (it
// takes effect from when it lands) or end it; naming only SourceID and EndsAt
// ends a comp an earlier book landed (an unknown SourceID is skipped). A
// window that ends by its start grants nothing. The comp's current window
// posted again changes nothing, and a revocation stands; once a book ended the
// comp, a window posted again, its earlier one included, grants from when it
// lands. Omitting a grant does not remove it.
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
// Updated changed what the book owns, Skipped found nothing new, Blocked did
// not land it. Reasons says why a source was blocked, or what of a landed one
// was not applied, each as "<ImportReason>: <detail>".
type BillingImportResult struct {
	Imported []string          `json:"imported"`
	Updated  []string          `json:"updated"`
	Skipped  []string          `json:"skipped"`
	Blocked  []string          `json:"blocked"`
	Reasons  map[string]string `json:"reasons"`
}

// ImportReason is the stable code that begins each BillingImportResult
// reason ("<code>: <detail>"): ImportReasonOf reads it back.
type ImportReason string

// Permanent refusals: the row lands only once the book or the merchant's
// catalog changes.
const (
	// ImportReasonInvalid: the row is malformed (a field missing or out of
	// range, a source id repeated in the book).
	ImportReasonInvalid ImportReason = "invalid"
	// ImportReasonUnknownPrice: no price of the merchant has this id.
	ImportReasonUnknownPrice ImportReason = "unknown_price"
	// ImportReasonUnknownProduct: no product of the merchant has this id.
	ImportReasonUnknownProduct ImportReason = "unknown_product"
	// ImportReasonPriceNotPSPs: the price is OpenRails' own, or not bound to
	// the row's PSP.
	ImportReasonPriceNotPSPs ImportReason = "price_not_psps"
	// ImportReasonForeignCustomer: another customer holds the provider object.
	ImportReasonForeignCustomer ImportReason = "foreign_customer"
	// ImportReasonSourceMoved: the source id landed as another object, or
	// names another customer or product than it did.
	ImportReasonSourceMoved ImportReason = "source_moved"
)

// Transient refusals: the same row may land in a later book.
const (
	// ImportReasonScheduleHeld: another subscription landed its provider
	// schedule meanwhile.
	ImportReasonScheduleHeld ImportReason = "schedule_held"
	// ImportReasonDeleting: the card is being deleted at its provider.
	ImportReasonDeleting ImportReason = "deleting"
)

// Notes on a landed or skipped row: nothing to retry.
const (
	// ImportReasonProviderRead: a read of its provider settled the row
	// first; the book's end time was not applied.
	ImportReasonProviderRead ImportReason = "provider_read"
	// ImportReasonLiveAtProvider: the book ends a subscription its provider's
	// read holds live. Why it ended is kept for when a read ends it, the
	// subscription is read again, and an operator finding says so.
	ImportReasonLiveAtProvider ImportReason = "live_at_provider"
	// ImportReasonSuperseded: a declaration of the subscription newer than
	// the book's AsOf landed first. The book's end was not applied; why it
	// ended and when the cancel was decided fill only what that left
	// unrecorded, now or, while it is live, when its provider ends it.
	ImportReasonSuperseded ImportReason = "superseded"
	// ImportReasonPSPCustomerKept: the customer already maps another customer
	// object on this PSP, which is kept.
	ImportReasonPSPCustomerKept ImportReason = "psp_customer_kept"
	// ImportReasonTermsKept: a later book names other terms than the row
	// holds (a subscription's price or product, a purchase's lines); they
	// are kept.
	ImportReasonTermsKept ImportReason = "terms_kept"
	// ImportReasonUsernameTaken: another of the merchant's customers holds the
	// contact's username; the rest of the contact landed.
	ImportReasonUsernameTaken ImportReason = "username_taken"
	// ImportReasonUnresolved: a read of its provider could not settle the row
	// (for one named by a charge, find the schedule it billed); the detail says
	// why. It waits, unchanged, and an operator finding names it.
	ImportReasonUnresolved ImportReason = "unresolved"
)

// ImportReasonOf is the code a reason begins with, "" when it has none.
func ImportReasonOf(reason string) ImportReason {
	code, _, ok := strings.Cut(reason, ":")
	if !ok {
		return ""
	}
	return ImportReason(code)
}

// Transient reports a refusal a later book may land.
func (r ImportReason) Transient() bool {
	return r == ImportReasonScheduleHeld || r == ImportReasonDeleting
}
