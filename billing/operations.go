package billing

import (
	"time"

	"github.com/google/uuid"
)

// NotificationID names one notification, in the merchant's inbox or a
// customer's; on the wire "ntf_<uuid>".
type NotificationID uuid.UUID

const notificationIDPrefix = "ntf_"

func ParseNotificationID(s string) (NotificationID, error) {
	u, err := parsePrefixedID("notification", notificationIDPrefix, s)
	return NotificationID(u), err
}

func (id NotificationID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id NotificationID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id NotificationID) String() string {
	return formatPrefixedID(notificationIDPrefix, uuid.UUID(id))
}
func (id NotificationID) MarshalText() ([]byte, error) {
	return []byte(id.String()), nil
}
func (id *NotificationID) UnmarshalText(b []byte) error {
	v, err := ParseNotificationID(string(b))
	*id = v
	return err
}

// UnreadCount is how many notifications are unread.
type UnreadCount struct {
	UnreadCount int64 `json:"unread_count"`
}

// WorkerHealth is one background job kind as River's tables hold it, an
// operator's read (the server's ListWorkerHealth, openrails workers).
// LastError is a job's error text, which can name any merchant's records.
type WorkerHealth struct {
	Kind string `json:"kind"`
	// TimeoutSeconds is the kind's budget. PeriodSeconds is its cadence; null
	// for a kind that runs when queued.
	TimeoutSeconds int64  `json:"timeout_seconds"`
	PeriodSeconds  *int64 `json:"period_seconds"`
	// Overrunning jobs are running past their timeout: River cancels a live
	// one and rescues one whose process died.
	Overrunning int64 `json:"overrunning"`
	Retryable   int64 `json:"retryable"`
	// Discarded jobs ran out of attempts; River keeps them a week.
	Discarded int64 `json:"discarded"`
	// LastCompletedAt is a periodic kind's last completion in this River
	// schema; a pass leased to another fleet completes in that fleet's.
	LastCompletedAt *time.Time `json:"last_completed_at"`
	LastError       *string    `json:"last_error"`
	// TerminalFailures lists the latest unrecovered host wake failure per merchant.
	TerminalFailures []WorkerTerminalFailure `json:"terminal_failures,omitempty"`
}

// WorkerTerminalFailure is a retained River failure awaiting a successful wake.
type WorkerTerminalFailure struct {
	MerchantID MerchantID `json:"merchant_id"`
	Cause      string     `json:"cause"`
	FailedAt   time.Time  `json:"failed_at"`
}
