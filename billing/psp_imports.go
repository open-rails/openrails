package billing

import (
	"time"

	"github.com/google/uuid"
)

// PSPImportID names one pull of a PSP's subscribers (pim_).
type PSPImportID uuid.UUID

// PSPImportRecordID names one provider object an import staged (pir_).
type PSPImportRecordID uuid.UUID

const (
	pspImportIDPrefix       = "pim_"
	pspImportRecordIDPrefix = "pir_"
)

func ParsePSPImportID(s string) (PSPImportID, error) {
	u, err := parsePrefixedID("PSP import", pspImportIDPrefix, s)
	return PSPImportID(u), err
}

func (id PSPImportID) UUID() uuid.UUID              { return uuid.UUID(id) }
func (id PSPImportID) IsZero() bool                 { return uuid.UUID(id) == uuid.Nil }
func (id PSPImportID) String() string               { return formatPrefixedID(pspImportIDPrefix, uuid.UUID(id)) }
func (id PSPImportID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *PSPImportID) UnmarshalText(text []byte) error {
	parsed, err := ParsePSPImportID(string(text))
	*id = parsed
	return err
}

func ParsePSPImportRecordID(s string) (PSPImportRecordID, error) {
	u, err := parsePrefixedID("PSP import record", pspImportRecordIDPrefix, s)
	return PSPImportRecordID(u), err
}

func (id PSPImportRecordID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id PSPImportRecordID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id PSPImportRecordID) String() string {
	return formatPrefixedID(pspImportRecordIDPrefix, uuid.UUID(id))
}
func (id PSPImportRecordID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *PSPImportRecordID) UnmarshalText(text []byte) error {
	parsed, err := ParsePSPImportRecordID(string(text))
	*id = parsed
	return err
}

// CodePSPImportInProgress: one import per PSP pulls or applies at a time.
const CodePSPImportInProgress ErrorCode = "psp_import_in_progress"

// ErrPSPImportInProgress matches the in-progress refusal of CreatePSPImport,
// from the API or in process: retry once the PSP's import finishes.
var ErrPSPImportInProgress error = newCodedError(CodePSPImportInProgress, ErrConflict)

// PSPImportStatus is where an import is: its pull, then its landing.
type PSPImportStatus string

const (
	PSPImportPulling  PSPImportStatus = "pulling"
	PSPImportPulled   PSPImportStatus = "pulled"
	PSPImportApplying PSPImportStatus = "applying"
	PSPImportApplied  PSPImportStatus = "applied"
	// PSPImportFailed names its error; a person creates the import again.
	PSPImportFailed PSPImportStatus = "failed"
)

// PSPImportErrorCode is why a failed import stopped when pulling it again
// would stop the same way.
type PSPImportErrorCode string

const (
	// PSPImportCredentialsRejected: the provider refused the PSP's
	// credentials.
	PSPImportCredentialsRejected PSPImportErrorCode = "psp_credentials_rejected"
	// PSPImportNotReadable: the PSP is gone, its rail has no import, or a
	// credential the pull needs is not declared.
	PSPImportNotReadable PSPImportErrorCode = "psp_not_readable"
	// PSPImportRosterImplausible: the NMI roster listed under a tenth of the
	// PSP's live subscriptions; the import staged nothing.
	PSPImportRosterImplausible PSPImportErrorCode = "pull_roster_implausible"
)

// PSPImportRecordKind is what an import record represents.
type PSPImportRecordKind string

const (
	// PSPImportCustomer is a provider customer (an NMI vault, a Stripe
	// customer) with its saved cards.
	PSPImportCustomer      PSPImportRecordKind = "customer"
	PSPImportSubscription  PSPImportRecordKind = "subscription"
	PSPImportTransaction   PSPImportRecordKind = "transaction"
	PSPImportPaymentMethod PSPImportRecordKind = "payment_method"
	PSPImportGrant         PSPImportRecordKind = "grant"
	PSPImportPurchase      PSPImportRecordKind = "purchase"
)

// PSPImportRecordStatus is how far a staged object got.
type PSPImportRecordStatus string

const (
	// PSPImportUnmatched: no rule or link names its customer.
	PSPImportUnmatched PSPImportRecordStatus = "unmatched"
	// PSPImportConflict: rules name different customers, or what OpenRails
	// holds contradicts it; Reason says how.
	PSPImportConflict PSPImportRecordStatus = "conflict"
	PSPImportLinked   PSPImportRecordStatus = "linked"
	// PSPImportLanded: an apply landed it (a customer and its cards).
	PSPImportLanded PSPImportRecordStatus = "landed"
	// PSPImportAwaitingSchedule: a subscription a book named only by one of
	// its charges, until a read of its provider finds its schedule.
	PSPImportAwaitingSchedule PSPImportRecordStatus = "awaiting_schedule"
	// PSPImportAwaitingRead: a subscription landed, awaiting a read of its
	// provider; PSPImportRead once one settled it.
	PSPImportAwaitingRead PSPImportRecordStatus = "awaiting_read"
	PSPImportRead         PSPImportRecordStatus = "read"
	// PSPImportUnresolved: a read of its provider could not find it.
	PSPImportUnresolved PSPImportRecordStatus = "unresolved"
	// PSPImportBlocked: linked, but it did not land; Reason says why.
	PSPImportBlocked PSPImportRecordStatus = "blocked"
)

// PSPImportRuleVia is where a rule looks a fact's value up.
type PSPImportRuleVia string

const (
	// PSPImportViaDirectory matches an email or username against the
	// merchant's directory: exactly one customer must hold it.
	PSPImportViaDirectory PSPImportRuleVia = "directory"
	// PSPImportViaCustomerID takes the value itself as the customer id.
	PSPImportViaCustomerID PSPImportRuleVia = "customer_id"
)

// PSPImportRule links a staged object to a customer by one of its facts.
// Pattern, when set, is the fact's shape with one {key} placeholder (e.g.
// "shipment-{key}"); the captured key is what is looked up. Every rule that
// matches must name the same customer.
type PSPImportRule struct {
	Fact    string           `json:"fact"`
	Pattern string           `json:"pattern,omitempty"`
	Via     PSPImportRuleVia `json:"via"`
}

// DefaultPSPImportRules link a staged object by the directory's email: the
// rules of a PSP's first import when it names none.
func DefaultPSPImportRules() []PSPImportRule {
	return []PSPImportRule{{Fact: "email", Via: PSPImportViaDirectory}}
}

// CreatePSPImportParams starts pulling one PSP: one import per PSP pulls or
// applies at a time. HistorySince bounds the transaction history read, at
// most ten years back; nil reads from the earliest customer or subscription
// the provider lists, or ten years back if that is earlier. Rules
// nil takes the rules of the PSP's latest import, so a reconcile links as the
// import before it did; a PSP's first import takes DefaultPSPImportRules.
type CreatePSPImportParams struct {
	PSP          PSPRef          `json:"psp"`
	HistorySince *time.Time      `json:"history_since,omitempty"`
	Rules        []PSPImportRule `json:"rules,omitempty"`
}

// UpdatePSPImportParams replaces an import's rules; nil keeps them.
type UpdatePSPImportParams struct {
	Rules *[]PSPImportRule `json:"rules,omitempty"`
}

// PSPImportCount is how many staged objects of a kind are in a status.
type PSPImportCount struct {
	Kind    PSPImportRecordKind   `json:"kind"`
	Status  PSPImportRecordStatus `json:"status"`
	Records int                   `json:"records"`
}

// PSPImport is one PSP's pull and landing. HistoryThrough is how far its
// transaction history has been read. Its subscriptions land on the provider
// prices mapping their plans: ListPSPImportPlans lists the plans to map.
// ErrorCode, when set on a failed import, names a cause only a configuration
// change fixes.
type PSPImport struct {
	ID             PSPImportID         `json:"id"`
	PSP            PSPID               `json:"psp"`
	Rail           Rail                `json:"rail"`
	Status         PSPImportStatus     `json:"status"`
	HistorySince   *time.Time          `json:"history_since"`
	HistoryThrough *time.Time          `json:"history_through"`
	PulledAt       *time.Time          `json:"pulled_at"`
	AppliedAt      *time.Time          `json:"applied_at"`
	Error          *string             `json:"error"`
	ErrorCode      *PSPImportErrorCode `json:"error_code"`
	Rules          []PSPImportRule     `json:"rules"`
	Counts         []PSPImportCount    `json:"counts"`
	CreatedAt      time.Time           `json:"created_at"`
	UpdatedAt      time.Time           `json:"updated_at"`
}

// PSPImportFact is one identity fact a provider holds for an object.
type PSPImportFact struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// PSPImportRecord is one staged provider object. Ref is the provider's id;
// CustomerRef and SubscriptionRef name the provider objects it belongs to.
type PSPImportRecord struct {
	ID              PSPImportRecordID     `json:"id"`
	Import          PSPImportID           `json:"import"`
	Kind            PSPImportRecordKind   `json:"kind"`
	Ref             string                `json:"ref"`
	CustomerRef     *string               `json:"customer_ref"`
	SubscriptionRef *string               `json:"subscription_ref"`
	OccurredAt      *time.Time            `json:"occurred_at"`
	Facts           []PSPImportFact       `json:"facts"`
	Status          PSPImportRecordStatus `json:"status"`
	Customer        *CustomerID           `json:"customer"`
	// LinkedVia is how the customer was found: rule:<n>, manual, or the
	// customer or subscription record it belongs to.
	LinkedVia *string `json:"linked_via"`
	// ManualPrice is the provider price picked by hand for a subscription
	// whose provider names no plan (CCBill).
	ManualPrice *PriceID  `json:"manual_price"`
	Reason      *string   `json:"reason"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// PSPImportListParams lists the merchant's imports, newest first: one PSP's
// (by id or key) when set.
type PSPImportListParams struct {
	PageRequest
	// IDs instead reads 1 to MaxBatchItems named imports in one page.
	IDs []PSPImportID `form:"ids,comma"`
	// PSP names one PSP by id (psp_…) or key.
	PSP string `form:"psp"`
}

// PSPImportRecordListParams filters an import's records, in id order.
type PSPImportRecordListParams struct {
	PageRequest
	// IDs instead reads 1 to MaxBatchItems named records in one page.
	IDs    []PSPImportRecordID   `form:"ids,comma"`
	Status PSPImportRecordStatus `form:"status"`
	Kind   PSPImportRecordKind   `form:"kind"`
}

// PSPImportPlan is a plan an import's staged subscriptions name, read from
// what it staged: its terms as the newest of them states them (null when
// none does), how many name it, and the live provider price mapping it. Null
// is unmapped: they stay blocked until a provider price maps it.
type PSPImportPlan struct {
	Ref           string                `json:"ref"`
	Name          *string               `json:"name"`
	Terms         *ProviderCatalogTerms `json:"terms"`
	Subscriptions int                   `json:"subscriptions"`
	Price         *PriceID              `json:"price"`
}

// PSPImportPlanListParams lists an import's plans in ref order; Mapped
// filters when set.
type PSPImportPlanListParams struct {
	PageRequest
	Mapped *bool `form:"mapped"`
}

// PSPImportLink links a record to a customer by hand; a null customer
// removes the link.
type PSPImportLink struct {
	Record   PSPImportRecordID `json:"record"`
	Customer *CustomerID       `json:"customer"`
}

// PSPImportPriceLink picks the provider price a subscription of a CCBill
// import lands on, instead of matching its rebill: a live provider price
// bound to the import's PSP. A null price clears the pick.
type PSPImportPriceLink struct {
	Record PSPImportRecordID `json:"record"`
	Price  *PriceID          `json:"price"`
}

// LinkPSPImportParams applies the import's rules again, with these links and
// price picks. Every record not yet imported is decided again.
type LinkPSPImportParams struct {
	Links  []PSPImportLink      `json:"links,omitempty"`
	Prices []PSPImportPriceLink `json:"prices,omitempty"`
}
