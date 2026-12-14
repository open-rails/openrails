package billing

import (
	"time"

	"github.com/google/uuid"
)

// IncidentID names one incident; on the wire "inc_<uuid>".
type IncidentID uuid.UUID

const incidentIDPrefix = "inc_"

func ParseIncidentID(s string) (IncidentID, error) {
	u, err := parsePrefixedID("incident", incidentIDPrefix, s)
	return IncidentID(u), err
}

func (id IncidentID) UUID() uuid.UUID              { return uuid.UUID(id) }
func (id IncidentID) IsZero() bool                 { return uuid.UUID(id) == uuid.Nil }
func (id IncidentID) String() string               { return formatPrefixedID(incidentIDPrefix, uuid.UUID(id)) }
func (id IncidentID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *IncidentID) UnmarshalText(b []byte) error {
	v, err := ParseIncidentID(string(b))
	*id = v
	return err
}

// IncidentStatus is where an incident stands: open; resolved (its cause
// cleared, or a person resolved it); dismissed (a person accepted it, with
// why: it resolves when its items clear).
type IncidentStatus string

const (
	IncidentOpen      IncidentStatus = "open"
	IncidentResolved  IncidentStatus = "resolved"
	IncidentDismissed IncidentStatus = "dismissed"
)

// IncidentScope is whose incidents a list reads: the merchant's, or the
// deployment's (a root: permission's alone).
type IncidentScope string

const (
	IncidentScopeMerchant   IncidentScope = "merchant"
	IncidentScopeDeployment IncidentScope = "deployment"
)

// Incident is one episode of one problem OpenRails found, about one subject
// within its type and PSP: a merchant's, or the deployment's (Deployment),
// with the items it is about (ListIncidentItems). It needs a person
// (NeedsPerson), or OpenRails is repairing it. Fix says who acts and what
// they do; a person acknowledges, snoozes, dismisses (with why) or resolves
// it.
type Incident struct {
	ID         IncidentID `json:"id"`
	Deployment bool       `json:"deployment"`
	Type       string     `json:"type"`
	Label      string     `json:"label"`
	Fix        string     `json:"fix"`
	Provider   *string    `json:"provider"`
	PSPID      *PSPID     `json:"psp_id"`
	// Subject is what it is about within its type and PSP: empty for one per
	// type and PSP.
	Subject     string         `json:"subject"`
	Severity    string         `json:"severity"`
	Status      IncidentStatus `json:"status"`
	NeedsPerson bool           `json:"needs_person"`
	// ItemKey is the item it holds open last seen, else the one last seen;
	// OpenItems how many it holds open; ItemsDropped how many past its cap it
	// did not store.
	ItemKey      string `json:"item_key"`
	OpenItems    int64  `json:"open_items"`
	ItemsDropped int64  `json:"items_dropped"`
	// Episode counts its openings; OpenedAt is when this one opened.
	Episode        int32          `json:"episode"`
	OpenedAt       time.Time      `json:"opened_at"`
	LastSeenAt     time.Time      `json:"last_seen_at"`
	AcknowledgedAt *time.Time     `json:"acknowledged_at"`
	AcknowledgedBy *string        `json:"acknowledged_by"`
	SnoozedUntil   *time.Time     `json:"snoozed_until"`
	Action         *string        `json:"action"`
	Evidence       map[string]any `json:"evidence"`
	// Actions are what a person may approve on it
	// (POST /v1/incidents/{id}/actions/{action}).
	Actions    []string   `json:"actions"`
	ResolvedAt *time.Time `json:"resolved_at"`
	ResolvedBy *string    `json:"resolved_by"`
	// Reason is why a person resolved or dismissed it, or why an action
	// failed.
	Reason *string `json:"reason"`
	// Hold is the class of work an open incident of its type holds (writes,
	// psp, destructive, erasures, control, solana_plan): what it holds waits
	// on it and runs when it closes, and its evidence counts it (operations,
	// by_type, reads). Null for a type that holds nothing.
	Hold *string `json:"hold"`
	// HoldOpenedByCaller blocks self-clearance of breaker and erasure holds.
	HoldOpenedByCaller bool `json:"hold_opened_by_caller"`
	// ExpiresAt is when an episode its type resolves by timeout ends by
	// itself (a breaker trip, a day after it tripped).
	ExpiresAt *time.Time `json:"expires_at"`
	// Import is the import that last raised it.
	Import    *PSPImportID `json:"import_id"`
	CreatedAt time.Time    `json:"created_at"`
	UpdatedAt time.Time    `json:"updated_at"`
}

// IncidentListParams pages incidents: open ones unless Status names another,
// most severe first, then oldest; a snoozed one only with IncludeSnoozed.
// Scope deployment lists the deployment's, which needs a root: permission.
// Type is one incident type or a prefix ending in ".*" ("pull.*" lists what
// PSP reads found). NeedsPerson keeps the open ones that need a person;
// Acknowledged those a person did (true) or did not (false) acknowledge.
//
// IDs instead reads 1 to MaxBatchItems named incidents of the scope in one
// page, open or closed; unknown ones are absent.
type IncidentListParams struct {
	PageRequest
	IDs            []IncidentID   `form:"ids,comma"`
	Scope          IncidentScope  `form:"scope"`
	Status         IncidentStatus `form:"status"`
	Severity       string         `form:"severity"`
	Type           string         `form:"type"`
	PSPID          PSPID          `form:"psp_id"`
	IncludeSnoozed bool           `form:"include_snoozed"`
	NeedsPerson    bool           `form:"needs_person"`
	Acknowledged   *bool          `form:"acknowledged"`
}

// IncidentItem is one record an incident is about: open until it clears.
type IncidentItem struct {
	Key         string         `json:"key"`
	Body        map[string]any `json:"body"`
	FirstSeenAt time.Time      `json:"first_seen_at"`
	LastSeenAt  time.Time      `json:"last_seen_at"`
	ClearedAt   *time.Time     `json:"cleared_at"`
	// DismissedAt is when a person dismissed the item (DismissedBy): it is
	// not raised again.
	DismissedAt *time.Time `json:"dismissed_at"`
	DismissedBy *string    `json:"dismissed_by"`
	// Action is the action a person approved on it (ActedBy, ActedAt);
	// Operations the provider operations it queued: the item clears once
	// every one succeeded.
	Action     *string               `json:"action"`
	ActedBy    *string               `json:"acted_by"`
	ActedAt    *time.Time            `json:"acted_at"`
	Operations []ProviderOperationID `json:"operation_ids"`
	// ActionFailed: every operation Action queued ended, and FailedOperations
	// did not succeed (failed, superseded or expired). When every one
	// failed, a refund_charge, cancel_and_refund or cancel_provider_schedule
	// is offered again, its retry keyed to the attempt; otherwise the item is
	// dismissed once handled.
	ActionFailed     bool                  `json:"action_failed"`
	FailedOperations []ProviderOperationID `json:"failed_operation_ids"`
	// Actions are the incident's actions a person may approve on it now (an
	// open item of a merchant's open incident, not acted on, or a refund or
	// cancel whose every operation failed): those its own recommendation
	// names, and those that take none.
	Actions []string `json:"actions"`
}

// IncidentItemListParams pages an incident's items in key order: the open
// ones unless IncludeCleared.
type IncidentItemListParams struct {
	PageRequest
	IncludeCleared bool `form:"include_cleared"`
}

// SnoozeIncidentParams hides an open incident until Until (null wakes it),
// unless it grows graver or opens again.
type SnoozeIncidentParams struct {
	Until *time.Time `json:"until"`
}

// DismissIncidentParams closes an open incident as accepted, saying why: it
// is told no more, and resolves when its items clear. Item instead dismisses
// that one item: it clears and is never raised again.
type DismissIncidentParams struct {
	Reason string `json:"reason"`
	Item   string `json:"item,omitzero"`
}

// ResolveIncidentParams resolves an open (or dismissed) incident: a person
// handled its cause. Item instead clears that one item.
type ResolveIncidentParams struct {
	Reason string `json:"reason"`
	Item   string `json:"item,omitzero"`
}

// IncidentActionParams approves one of an incident's actions, saying why.
// Items names the items it acts on. With no Items, charge_from_now and
// end_subscription accept Expect to act on every open item. With neither,
// an item action acts on the incident's one open item.
// Operations names the operations for release_held and discard_held. With
// no Operations, they act on every held operation, which must number Expect.
// TransactionID is the PSP transaction confirm_sale names, and only it.
type IncidentActionParams struct {
	Reason        string                `json:"reason"`
	Items         []string              `json:"items,omitzero"`
	Operations    []ProviderOperationID `json:"operations,omitzero"`
	Expect        *int                  `json:"expect,omitzero"`
	TransactionID string                `json:"transaction_id,omitzero"`
}

// IncidentActionResult is the incident after an approved action and what
// the action did: one entry per item or operation, in the order named.
type IncidentActionResult struct {
	Incident Incident             `json:"incident"`
	Done     []IncidentActionDone `json:"done"`
}

// IncidentActionDone is what an action did to one item or operation: Key is
// the item's key or the operation's id; Outcome completed (its item
// cleared), queued (its item clears once its Operations succeeded) or
// skipped (Detail says why); Execution what it did. An item acted on before
// with the action answers what its record states, with an empty Execution.
type IncidentActionDone struct {
	Key        string                `json:"key"`
	Outcome    IncidentActionOutcome `json:"outcome"`
	Operations []ProviderOperationID `json:"operation_ids"`
	Detail     *string               `json:"detail"`
	Execution  map[string]any        `json:"execution"`
}

// IncidentActionOutcome is what an action did to one item or operation.
type IncidentActionOutcome string

const (
	IncidentActionCompleted IncidentActionOutcome = "completed"
	IncidentActionQueued    IncidentActionOutcome = "queued"
	IncidentActionSkipped   IncidentActionOutcome = "skipped"
)

// CodeIncidentFactsMoved: an action's re-check found the facts its incident
// states no longer hold (a charge already refunded at the PSP, a schedule
// already stopped); nothing was sent.
const CodeIncidentFactsMoved ErrorCode = "incident_facts_moved"

// CodeExpectedCountMismatch: an action on every open item or held operation
// found a different count than expected and acted on none.
const CodeExpectedCountMismatch ErrorCode = "expected_count_mismatch"
