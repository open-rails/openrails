package billing

import (
	"time"

	"github.com/google/uuid"
)

// ProviderIntentID names one queued provider operation; on the wire
// "pin_<uuid>".
type ProviderIntentID uuid.UUID

const providerIntentIDPrefix = "pin_"

func ParseProviderIntentID(s string) (ProviderIntentID, error) {
	u, err := parsePrefixedID("provider intent", providerIntentIDPrefix, s)
	return ProviderIntentID(u), err
}

func (id ProviderIntentID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id ProviderIntentID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id ProviderIntentID) String() string {
	return formatPrefixedID(providerIntentIDPrefix, uuid.UUID(id))
}
func (id ProviderIntentID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *ProviderIntentID) UnmarshalText(b []byte) error {
	v, err := ParseProviderIntentID(string(b))
	*id = v
	return err
}

// ProviderIntentStatus is where a provider operation stands.
type ProviderIntentStatus string

const (
	ProviderIntentPending  ProviderIntentStatus = "pending"
	ProviderIntentInFlight ProviderIntentStatus = "in_flight"
	// ProviderIntentRequiresAction waits on the customer: a payment page or
	// wallet collection until it expires.
	ProviderIntentRequiresAction  ProviderIntentStatus = "requires_action"
	ProviderIntentSucceeded       ProviderIntentStatus = "succeeded"
	ProviderIntentUnknown         ProviderIntentStatus = "unknown_needs_verify"
	ProviderIntentFailedRetryable ProviderIntentStatus = "failed_retryable"
	ProviderIntentFailed          ProviderIntentStatus = "failed_terminal"
	// ProviderIntentSuperseded never ran: superseded, or canceled by an
	// operator.
	ProviderIntentSuperseded ProviderIntentStatus = "superseded"
	ProviderIntentExpired    ProviderIntentStatus = "expired"
)

// ProviderIntentOrigin is who wanted a provider operation.
type ProviderIntentOrigin string

const (
	ProviderIntentOriginUser     ProviderIntentOrigin = "user"
	ProviderIntentOriginAdmin    ProviderIntentOrigin = "admin"
	ProviderIntentOriginSystem   ProviderIntentOrigin = "system"
	ProviderIntentOriginProvider ProviderIntentOrigin = "provider"
)

// ProviderIntent is one outbound provider operation OpenRails queued. Type
// names what it does, for example nmi_delete_subscription.
type ProviderIntent struct {
	ID                ProviderIntentID     `json:"id"`
	Type              string               `json:"type"`
	Rail              Rail                 `json:"rail"`
	Status            ProviderIntentStatus `json:"status"`
	PSPID             *PSPID               `json:"psp_id"`
	SubscriptionID    *SubscriptionID      `json:"subscription_id"`
	Origin            ProviderIntentOrigin `json:"origin"`
	OriginReason      *string              `json:"origin_reason"`
	LastFailureReason *string              `json:"last_failure_reason"`
	// BlockedBy is the cause a pending operation waits on (merchant.readonly,
	// merchant.limited, merchant.rebills, merchant.destructive, breaker:<scope>,
	// psp.credentials:<psp>, psp.unavailable:<psp>): it runs once the cause
	// is fixed, and is null while nothing holds it.
	BlockedBy *string   `json:"blocked_by"`
	CreatedAt time.Time `json:"created_at"`
}

// CancelProviderIntentsParams names the merchant's queued provider operations
// to cancel: any of IDs, a type and an origin reason, combined, at least one
// given. Reason is required. DryRun reports what would be canceled and
// changes nothing.
type CancelProviderIntentsParams struct {
	IDs          []ProviderIntentID `json:"ids"`
	Type         string             `json:"type"`
	OriginReason string             `json:"origin_reason"`
	Reason       string             `json:"reason"`
	DryRun       bool               `json:"dry_run"`
}

// CanceledProviderIntent is one canceled operation, with its status before.
type CanceledProviderIntent struct {
	ProviderIntent
	WasStatus ProviderIntentStatus `json:"was_status"`
}

// ProviderIntentCancelResult is what a cancel did: the operations it
// canceled (or, dry, would cancel), and the matching ones it left because they
// may be executing or reached their provider (in flight, unknown or past a
// submission).
type ProviderIntentCancelResult struct {
	Canceled []CanceledProviderIntent `json:"canceled"`
	Skipped  []ProviderIntent         `json:"skipped"`
	DryRun   bool                     `json:"dry_run"`
}
