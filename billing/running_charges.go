package billing

import (
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

// A usage session bills a customer at a rate per hour from StartedAt until it
// is stopped: round_half_up(RatePerHour x whole seconds / 3600), per second,
// no minimum. Nothing is written while it runs, and a stop only records its
// instant. What it has accrued is taken off the customer's available balance
// on every read (CreditBalance.AccruedAmount), and reaches the balance in the usage
// postings: once a day, through midnight in the merchant's
// accounting.timezone, and before a usage invoice bills or a credit grant it
// draws is expired, revoked or refunded.

// UsageSessionID names one usage session; on the wire "us_<uuid>".
type UsageSessionID uuid.UUID

const usageSessionIDPrefix = "us_"

func ParseUsageSessionID(s string) (UsageSessionID, error) {
	u, err := parsePrefixedID("usage session", usageSessionIDPrefix, s)
	return UsageSessionID(u), err
}

func (id UsageSessionID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id UsageSessionID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id UsageSessionID) String() string {
	return formatPrefixedID(usageSessionIDPrefix, uuid.UUID(id))
}
func (id UsageSessionID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *UsageSessionID) UnmarshalText(text []byte) error {
	parsed, err := ParseUsageSessionID(string(text))
	*id = parsed
	return err
}

type UsageSessionStatus string

const (
	UsageSessionRunning UsageSessionStatus = "running"
	UsageSessionStopped UsageSessionStatus = "stopped"
)

// MaxUsageSessionRatePerHour bounds RatePerHour, in native units.
const MaxUsageSessionRatePerHour = 1_000_000_000_000

// StartUsageSessionParams starts charging a customer RatePerHour, in native
// units of Currency, from StartedAt.
//
// Reference is the host's name for what it charges for: 1 to 255 bytes, unique
// per merchant, and the session's identity. Starting it again with the same
// terms answers the session; with a changed term it is ErrIdempotencyKeyReused.
//
// StartedAt is the host's instant, now when nil: at most 60 seconds ahead of
// OpenRails' clock and 35 days behind it.
//
// MinimumAmount above 0 refuses the start (ErrInsufficientCredits, nothing
// written) unless the customer's capacity covers it; 0 never refuses. It is a
// gate for this call, not a term of the session.
//
// OverdraftAmount is how far below zero the session lets a prepaid customer's
// capacity reach before the customer counts as depleted; among a customer's
// usage sessions the smallest applies. Resource is attribution only.
type StartUsageSessionParams struct {
	Reference       string           `json:"reference"`
	CustomerID      CustomerID       `json:"customer_id"`
	Currency        catalog.Currency `json:"currency"`
	RatePerHour     catalog.Decimal  `json:"rate_per_hour"`
	StartedAt       *time.Time       `json:"started_at,omitempty"`
	MinimumAmount   catalog.Decimal  `json:"minimum_amount,omitempty"`
	OverdraftAmount catalog.Decimal  `json:"overdraft_amount,omitempty"`
	Resource        string           `json:"resource,omitempty"`
}

// StopUsageSessionParams stops a usage session at StoppedAt, the host's
// instant (now when nil): at most 60 seconds ahead of OpenRails' clock, and
// not before the session started or was last posted. Stopping a stopped session
// at the same instant, or with none, answers it; at another instant it is
// ErrIdempotencyKeyReused.
type StopUsageSessionParams struct {
	StoppedAt *time.Time `json:"stopped_at,omitempty"`
}

// UsageSession is one session that runs, or ran, at a rate. ChargedAmount is
// what it has charged as of AsOf: now while it runs, StoppedAt once stopped,
// when it is final. PostedAmount is the part the balance took; the rest is
// held against the customer's balance.
type UsageSession struct {
	ID              UsageSessionID     `json:"id"`
	Reference       string             `json:"reference"`
	CustomerID      CustomerID         `json:"customer_id"`
	Currency        catalog.Currency   `json:"currency"`
	RatePerHour     catalog.Decimal    `json:"rate_per_hour"`
	Status          UsageSessionStatus `json:"status"`
	StartedAt       time.Time          `json:"started_at"`
	StoppedAt       *time.Time         `json:"stopped_at"`
	ChargedAmount   catalog.Decimal    `json:"charged_amount"`
	PostedAmount    catalog.Decimal    `json:"posted_amount"`
	AsOf            time.Time          `json:"as_of"`
	OverdraftAmount catalog.Decimal    `json:"overdraft_amount"`
	Resource        *string            `json:"resource"`
	CreatedAt       time.Time          `json:"created_at"`
	UpdatedAt       time.Time          `json:"updated_at"`
}

// UsageSessionListParams pages the merchant's usage sessions, newest first:
// of CustomerID and in Status when set. Depleted lists only the usage sessions
// of customers whose capacity has run out: confirm with GetCreditBalance, then stop
// what they pay for.
type UsageSessionListParams struct {
	PageRequest
	CustomerID CustomerID         `form:"customer_id"`
	Status     UsageSessionStatus `form:"status"`
	Depleted   bool               `form:"depleted"`
}
