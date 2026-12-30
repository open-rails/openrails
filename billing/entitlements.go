package billing

import (
	"time"

	"github.com/google/uuid"
)

// EntitlementGrantID names one entitlement grant window (eg_).
type EntitlementGrantID uuid.UUID

const entitlementGrantIDPrefix = "eg_"

func ParseEntitlementGrantID(s string) (EntitlementGrantID, error) {
	u, err := parsePrefixedID("entitlement grant", entitlementGrantIDPrefix, s)
	return EntitlementGrantID(u), err
}

func (id EntitlementGrantID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id EntitlementGrantID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id EntitlementGrantID) String() string {
	return formatPrefixedID(entitlementGrantIDPrefix, uuid.UUID(id))
}
func (id EntitlementGrantID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *EntitlementGrantID) UnmarshalText(text []byte) error {
	parsed, err := ParseEntitlementGrantID(string(text))
	*id = parsed
	return err
}

// MaxEntitlementChecks bounds the keys of one entitlement check.
const MaxEntitlementChecks = 100

// Bounds of the prefixes of one entitlement check and of the keys answered
// under each.
const (
	MaxEntitlementPrefixes  = 10
	DefaultHeldEntitlements = 1000
	MaxHeldEntitlements     = 10000
)

// CheckEntitlementsParams asks which of up to MaxEntitlementChecks keys
// CustomerID holds at At (zero: now), and which keys they hold under each of up
// to MaxEntitlementPrefixes byte prefixes: at most PrefixLimit per prefix
// (zero: DefaultHeldEntitlements, at most MaxHeldEntitlements). A prefix is
// bytes, not grammar: OpenRails gives it no meaning. Its last byte must be
// printable ASCII (0x21-0x7E). At least one key or prefix is required.
type CheckEntitlementsParams struct {
	CustomerID   CustomerID `json:"customer_id"`
	Entitlements []string   `json:"entitlements"`
	Prefixes     []string   `json:"prefixes,omitempty"`
	PrefixLimit  int        `json:"prefix_limit,omitempty"`
	At           time.Time  `json:"at,omitzero"`
	// IncludeValidity asks a current exact-key check (no At, no Prefixes) for
	// EvaluatedAt and ValidUntil, which a cache may rely on.
	IncludeValidity bool `json:"include_validity,omitempty"`
	// Tenure asks for each key's elapsed access (EntitlementCheck.Tenure),
	// as of At, which must not be in the future.
	Tenure bool `json:"tenure,omitempty"`
}

// EntitlementCheck answers every requested key, and every requested prefix in
// Held ({} when none was asked).
// Quantities answers every requested key with the most seats a held per-seat
// product grants it: null when it is not held per seat. Prefixes carry none.
type EntitlementCheck struct {
	Entitlements map[string]bool             `json:"entitlements"`
	Quantities   map[string]*int             `json:"quantities"`
	Held         map[string]HeldEntitlements `json:"held"`
	// EvaluatedAt is when a check asked for IncludeValidity was answered; null
	// otherwise.
	EvaluatedAt *time.Time `json:"evaluated_at"`
	// ValidUntil is the exclusive deadline for scheduled access changes; null
	// when EvaluatedAt is null or no change is scheduled.
	ValidUntil *time.Time `json:"valid_until"`
	// Tenure is each requested key's elapsed access in whole seconds, as
	// AccessTenure counts it; null unless the check asked for it.
	Tenure map[string]int64 `json:"tenure"`
}

// HeldEntitlements is the keys a customer holds under one prefix, in byte
// order. Truncated: more were held than the limit returned.
type HeldEntitlements struct {
	Keys      []string `json:"keys"`
	Truncated bool     `json:"truncated"`
}

// EntitlementListParams reads the entitlements customers hold at At (zero:
// now), ordered by customer, then by key in byte order. CustomerIDs names 1
// to MaxBatchItems customers; with none, Entitlements names exactly one key
// and the answer is the customers holding it. Entitlements keeps only those
// keys (at most MaxBatchItems): a key absent from the answer is not held.
// Prefix keeps only keys under a byte prefix, which OpenRails gives no
// meaning; its last byte must be printable ASCII (0x21-0x7E).
type EntitlementListParams struct {
	PageRequest
	CustomerIDs  []CustomerID `form:"customer_id,comma"`
	Entitlements []string     `form:"entitlement,comma"`
	Prefix       string       `form:"prefix"`
	At           time.Time    `form:"at"`
}

// CustomerEntitlement is one key a customer holds: a key of a product they
// hold. Quantity is the most seats a held per-seat product grants it; null
// when none is per seat.
type CustomerEntitlement struct {
	CustomerID  CustomerID `json:"customer_id"`
	Entitlement string     `json:"entitlement"`
	Quantity    *int       `json:"quantity"`
}

// EntitlementGrantSourceType is what an entitlement grant window came from.
type EntitlementGrantSourceType string

const (
	EntitlementGrantSourcePurchase     EntitlementGrantSourceType = "purchase"
	EntitlementGrantSourceSubscription EntitlementGrantSourceType = "subscription"
	// EntitlementGrantSourceGrace is the access a failed renewal keeps while it
	// is retried.
	EntitlementGrantSourceGrace EntitlementGrantSourceType = "grace"
	// EntitlementGrantSourceGrant is a free grant by staff or an import.
	EntitlementGrantSourceGrant EntitlementGrantSourceType = "grant"
	// EntitlementGrantSourceBookHistory is a closed historical access window
	// declared by a legacy book import.
	EntitlementGrantSourceBookHistory EntitlementGrantSourceType = "book_history"
)

// GrantReason is why a product was granted free.
type GrantReason string

const (
	GrantReasonComp   GrantReason = "comp"
	GrantReasonStaff  GrantReason = "staff"
	GrantReasonImport GrantReason = "import"
	// GrantReasonMigration marks access carried over from per-key
	// entitlement windows.
	GrantReasonMigration GrantReason = "migration"
)

// EntitlementGrant is one window of a product a customer holds: they hold
// the product's current keys while it is live. SourceID is the source's own
// wire id (pay_ for a purchase, sub_ for a subscription period or grace, the
// idempotency key of a free grant). GrantReason, GrantedBy and Note are set
// for a free grant. A window no source dated starts when OpenRails recorded
// it.
type EntitlementGrant struct {
	ID          EntitlementGrantID         `json:"id"`
	CustomerID  CustomerID                 `json:"customer_id"`
	ProductID   ProductID                  `json:"product_id"`
	ProductKey  string                     `json:"product_key"`
	ProductName string                     `json:"product_name"`
	SourceType  EntitlementGrantSourceType `json:"source_type"`
	SourceID    string                     `json:"source_id"`
	PaymentID   *PaymentID                 `json:"payment_id"`
	// Quantity is the seats the window gives: its per-seat subscription's;
	// null otherwise.
	Quantity     *int         `json:"quantity"`
	GrantReason  *GrantReason `json:"grant_reason"`
	GrantedBy    *string      `json:"granted_by"`
	Note         *string      `json:"note"`
	Status       string       `json:"status"`
	StartsAt     time.Time    `json:"starts_at"`
	EndsAt       *time.Time   `json:"ends_at"`
	RevokedAt    *time.Time   `json:"revoked_at"`
	RevokeReason *string      `json:"revoke_reason"`
	CreatedAt    time.Time    `json:"created_at"`
	UpdatedAt    time.Time    `json:"updated_at"`
}

// RevokeEntitlementGrantParams says why staff take a product back.
type RevokeEntitlementGrantParams struct {
	Reason string `json:"reason"`
}

// CreateEntitlementGrantParams grants a customer a product free. At most one of
// Hours and EndsAt: Hours extends the customer's access to the product, from
// the end of their latest live window of it (or now); EndsAt ends this grant
// at a fixed instant from now; neither grants it indefinitely, with no extra
// permission. Reason defaults to staff; Note is kept with the grant.
type CreateEntitlementGrantParams struct {
	CustomerID CustomerID  `json:"customer_id"`
	ProductID  ProductID   `json:"product_id"`
	Hours      *int        `json:"hours"`
	EndsAt     *time.Time  `json:"ends_at"`
	Reason     GrantReason `json:"reason,omitempty"`
	Note       *string     `json:"note"`
}

// CreateEntitlementGrantBatchParams grants 1 to MaxBatchItems products, across
// any customers, in one transaction. Reusing an Idempotency-Key for other
// items is ErrIdempotencyKeyReused.
type CreateEntitlementGrantBatchParams struct {
	Items []CreateEntitlementGrantParams `json:"items"`
}

// CreateEntitlementGrantBatchResult is every grant, in request order.
type CreateEntitlementGrantBatchResult struct {
	Items []EntitlementGrant `json:"items"`
}

// EntitlementGrantListParams pages entitlement grant windows, newest first, of
// the named customers and products (each 1 to MaxBatchItems; none: any);
// LiveOnly keeps those live now. IDs instead reads 1 to MaxBatchItems named
// windows in one page; unknown ones are absent.
type EntitlementGrantListParams struct {
	PageRequest
	CustomerIDs []CustomerID         `form:"customer_id,comma"`
	ProductIDs  []ProductID          `form:"product_id,comma"`
	LiveOnly    bool                 `form:"live"`
	IDs         []EntitlementGrantID `form:"ids,comma"`
}

// MinAccessRenewalGrace is the shortest notice RequestRenewal gives: no
// customer's access may end sooner after the call.
const MinAccessRenewalGrace = 24 * time.Hour

// AccessRenewalOutcome is what RequestRenewal did (or would do, when DryRun is
// true) for one customer.
type AccessRenewalOutcome string

const (
	// AccessRenewalOutcomeScheduled means the customer's access to ProductID
	// ends at the result's GraceEndsAt, any requested discount is attached,
	// and an access_renewal_required notice is queued when Notify is true and
	// it tells something new.
	AccessRenewalOutcomeScheduled AccessRenewalOutcome = "scheduled"
	// AccessRenewalOutcomeGraceKept means an earlier request already promised
	// the customer access until the result's later GraceEndsAt: their access
	// and discounts are left as they are, and an access_renewal_required
	// notice for the kept GraceEndsAt is queued only when Notify is true and
	// none is already open for it.
	AccessRenewalOutcomeGraceKept AccessRenewalOutcome = "grace_kept"
	// AccessRenewalOutcomeSkippedPaid means the customer paid for the product
	// or another of its tier group and still holds it, by a subscription or a
	// purchase, imported ones included, and was left untouched with no notice.
	AccessRenewalOutcomeSkippedPaid AccessRenewalOutcome = "skipped_paid"
	// AccessRenewalOutcomeSkippedStaff means the customer holds an unexpired
	// staff grant (grant_reason "staff") of the product or another of its
	// tier group and was left untouched with no notice.
	AccessRenewalOutcomeSkippedStaff AccessRenewalOutcome = "skipped_staff"
	// AccessRenewalOutcomeSkippedNoAccess means the customer holds no live
	// free grant of the product, so there is nothing to end: they were given
	// none and told nothing.
	AccessRenewalOutcomeSkippedNoAccess AccessRenewalOutcome = "skipped_no_access"
)

// RequestAccessRenewalParams asks 1 to MaxBatchItems unique customers holding
// ProductID free to subscribe: their access ends at GraceEndsAt, at least
// MinAccessRenewalGrace ahead, unless they do. Notify defaults to true when
// nil and is refused while the merchant's writes are readonly, whose emails
// are held. DryRun computes each customer's outcome, changing and sending
// nothing.
type RequestAccessRenewalParams struct {
	ProductID   ProductID                  `json:"product_id"`
	GraceEndsAt time.Time                  `json:"grace_ends_at"`
	Notify      *bool                      `json:"notify,omitempty"`
	DryRun      bool                       `json:"dry_run,omitempty"`
	Note        *string                    `json:"note,omitempty"`
	Items       []RequestAccessRenewalItem `json:"items"`
}

// RequestAccessRenewalItem names one customer, with an optional GraceEndsAt
// of their own, under the same minimum, an optional discount (whose expiry
// defaults to the customer's deadline), and an optional recurring price whose
// rate the notice shows.
type RequestAccessRenewalItem struct {
	CustomerID        CustomerID `json:"customer_id"`
	GraceEndsAt       *time.Time `json:"grace_ends_at,omitempty"`
	DiscountID        DiscountID `json:"discount_id,omitzero"`
	DiscountExpiresAt *time.Time `json:"discount_expires_at,omitempty"`
	PriceID           PriceID    `json:"price_id,omitzero"`
}

// RequestAccessRenewalResult is the per-customer result of RequestRenewal in
// request order.
type RequestAccessRenewalResult struct {
	DryRun      bool                             `json:"dry_run"`
	GraceEndsAt time.Time                        `json:"grace_ends_at"`
	Items       []RequestAccessRenewalItemResult `json:"items"`
}

// RequestAccessRenewalItemResult is what RequestRenewal did (or would do, when
// DryRun is true) for one customer. GraceEndsAt is when their access ends,
// set when Outcome is scheduled or grace_kept. GrantID is the grace grant,
// null in a preview of a new one. CutGrants are the free grants that would
// have outlasted GraceEndsAt and end now in favour of the grace.
type RequestAccessRenewalItemResult struct {
	CustomerID         CustomerID              `json:"customer_id"`
	Outcome            AccessRenewalOutcome    `json:"outcome"`
	GraceEndsAt        *time.Time              `json:"grace_ends_at"`
	GrantID            *EntitlementGrantID     `json:"grant_id"`
	CutGrants          []AccessRenewalCutGrant `json:"cut_grants"`
	CustomerDiscountID *CustomerDiscountID     `json:"customer_discount_id"`
	DiscountAttached   bool                    `json:"discount_attached"`
	NoticeQueued       bool                    `json:"notice_queued"`
}

// AccessRenewalCutGrant is one free grant a renewal request cuts short: why
// it was given, its note, and when it would have ended (null never).
type AccessRenewalCutGrant struct {
	GrantID EntitlementGrantID `json:"grant_id"`
	Reason  GrantReason        `json:"reason"`
	Note    *string            `json:"note"`
	EndsAt  *time.Time         `json:"ends_at"`
}
