package billing

import (
	"time"

	"github.com/google/uuid"
)

// ProviderOperationID names one queued provider operation; on the wire
// "pin_<uuid>".
type ProviderOperationID uuid.UUID

const providerOperationIDPrefix = "pin_"

func ParseProviderOperationID(s string) (ProviderOperationID, error) {
	u, err := parsePrefixedID("provider operation", providerOperationIDPrefix, s)
	return ProviderOperationID(u), err
}

func (id ProviderOperationID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id ProviderOperationID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id ProviderOperationID) String() string {
	return formatPrefixedID(providerOperationIDPrefix, uuid.UUID(id))
}
func (id ProviderOperationID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *ProviderOperationID) UnmarshalText(b []byte) error {
	v, err := ParseProviderOperationID(string(b))
	*id = v
	return err
}

// ProviderOperationStatus is where a provider operation stands.
type ProviderOperationStatus string

const (
	ProviderOperationPending  ProviderOperationStatus = "pending"
	ProviderOperationInFlight ProviderOperationStatus = "in_flight"
	// ProviderOperationRequiresAction waits on the customer: a payment page or
	// wallet collection until it expires.
	ProviderOperationRequiresAction  ProviderOperationStatus = "requires_action"
	ProviderOperationSucceeded       ProviderOperationStatus = "succeeded"
	ProviderOperationUnknown         ProviderOperationStatus = "unknown_needs_verify"
	ProviderOperationFailedRetryable ProviderOperationStatus = "failed_retryable"
	ProviderOperationFailed          ProviderOperationStatus = "failed_terminal"
	// ProviderOperationSuperseded never ran: superseded, or canceled by an
	// operator.
	ProviderOperationSuperseded ProviderOperationStatus = "superseded"
	ProviderOperationExpired    ProviderOperationStatus = "expired"
)

// ProviderOperationOrigin is who wanted a provider operation.
type ProviderOperationOrigin string

const (
	ProviderOperationOriginUser     ProviderOperationOrigin = "user"
	ProviderOperationOriginAdmin    ProviderOperationOrigin = "admin"
	ProviderOperationOriginSystem   ProviderOperationOrigin = "system"
	ProviderOperationOriginProvider ProviderOperationOrigin = "provider"
)

// ProviderOperation is one outbound provider operation OpenRails queued. Type
// names what it does, for example provider_cancel.
type ProviderOperation struct {
	ID                ProviderOperationID     `json:"id"`
	Type              string                  `json:"type"`
	Rail              Rail                    `json:"rail"`
	Status            ProviderOperationStatus `json:"status"`
	PSPID             *PSPID                  `json:"psp_id"`
	SubscriptionID    *SubscriptionID         `json:"subscription_id"`
	Origin            ProviderOperationOrigin `json:"origin"`
	OriginReason      *string                 `json:"origin_reason"`
	LastFailureReason *string                 `json:"last_failure_reason"`
	// BlockedBy is the holding incident a pending operation waits on (a
	// merchant's control, a breaker trip, a PSP's credentials or silence...),
	// the merchant's or the deployment's: it runs once the incident closes,
	// and is null while nothing holds it.
	BlockedBy *IncidentID `json:"blocked_by"`
	CreatedAt time.Time   `json:"created_at"`
}

// CancelProviderOperationsParams names the merchant's queued provider operations
// to cancel: any of IDs, a type and an origin reason, combined, at least one
// given. Reason is required. DryRun reports what would be canceled and
// changes nothing.
type CancelProviderOperationsParams struct {
	IDs          []ProviderOperationID `json:"ids"`
	Type         string                `json:"type"`
	OriginReason string                `json:"origin_reason"`
	Reason       string                `json:"reason"`
	DryRun       bool                  `json:"dry_run"`
}

// CanceledProviderOperation is one canceled operation, with its status before.
type CanceledProviderOperation struct {
	ProviderOperation
	WasStatus ProviderOperationStatus `json:"was_status"`
}

// ProviderOperationCancelResult is what a cancel did: the operations it
// canceled (or, dry, would cancel), and the matching ones it left because they
// may be executing or reached their provider (in flight, unknown or past a
// submission).
type ProviderOperationCancelResult struct {
	Canceled []CanceledProviderOperation `json:"canceled"`
	Skipped  []ProviderOperation         `json:"skipped"`
	DryRun   bool                        `json:"dry_run"`
}
