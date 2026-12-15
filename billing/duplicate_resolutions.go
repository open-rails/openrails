package billing

import (
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

// DuplicateResolutionID names one duplicate-billing credit resolution; on the
// wire "dupr_<uuid>".
type DuplicateResolutionID uuid.UUID

const duplicateResolutionIDPrefix = "dupr_"

func ParseDuplicateResolutionID(s string) (DuplicateResolutionID, error) {
	u, err := parsePrefixedID("duplicate resolution", duplicateResolutionIDPrefix, s)
	return DuplicateResolutionID(u), err
}

func (id DuplicateResolutionID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id DuplicateResolutionID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id DuplicateResolutionID) String() string {
	return formatPrefixedID(duplicateResolutionIDPrefix, uuid.UUID(id))
}
func (id DuplicateResolutionID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *DuplicateResolutionID) UnmarshalText(text []byte) error {
	parsed, err := ParseDuplicateResolutionID(string(text))
	*id = parsed
	return err
}

// DuplicateResolutionStatus is where a duplicate-billing credit resolution stands.
type DuplicateResolutionStatus string

const (
	DuplicateResolutionCredited          DuplicateResolutionStatus = "credited"
	DuplicateResolutionPartiallyRefunded DuplicateResolutionStatus = "partially_refunded"
	DuplicateResolutionRefunded          DuplicateResolutionStatus = "refunded"
)

// DuplicateResolution records a stopped duplicate subscription whose overlap
// overpayment was credited to the kept subscription's customer and tracks any
// operator-approved cash refund conversions.
type DuplicateResolution struct {
	ID                      DuplicateResolutionID     `json:"id"`
	IncidentID              *IncidentID               `json:"incident_id"`
	CustomerID              CustomerID                `json:"customer_id"`
	KeptSubscriptionID      SubscriptionID            `json:"kept_subscription_id"`
	DuplicateSubscriptionID SubscriptionID            `json:"duplicate_subscription_id"`
	CreditGrantID           CreditGrantID             `json:"credit_grant_id"`
	Currency                catalog.Currency          `json:"currency"`
	CreditAmount            catalog.Decimal           `json:"credit_amount"`
	RemainingCredit         catalog.Decimal           `json:"remaining_credit"`
	RefundedAmount          catalog.Decimal           `json:"refunded_amount"`
	PendingRefundAmount     catalog.Decimal           `json:"pending_refund_amount"`
	Refundable180dAmount    catalog.Decimal           `json:"refundable_180d_amount"`
	Refundable180dCount     int                       `json:"refundable_180d_count"`
	Status                  DuplicateResolutionStatus `json:"status"`
	CreatedAt               time.Time                 `json:"created_at"`
	RefundedAt              *time.Time                `json:"refunded_at"`
	UpdatedAt               time.Time                 `json:"updated_at"`
}

// DuplicateResolutionListParams filters ListDuplicateResolutions.
type DuplicateResolutionListParams struct {
	CustomerID CustomerID                `form:"customer_id"`
	IncidentID IncidentID                `form:"incident_id"`
	Status     DuplicateResolutionStatus `form:"status"`
	PageRequest
}

// ConvertDuplicateResolutionToRefundParams asks to debit remaining duplicate
// credit and convert up to the 180-day eligible duplicate charges into cash
// refunds.
type ConvertDuplicateResolutionToRefundParams struct {
	Reason string `json:"reason,omitempty"`
}

// DuplicateResolutionRefundOutcome describes the refund reservations sharing
// one outcome and their total in the resolution's currency.
type DuplicateResolutionRefundOutcome struct {
	Amount    catalog.Decimal `json:"amount"`
	RefundIDs []PaymentID     `json:"refund_ids"`
}

// DuplicateResolutionRefundResult reports what ConvertDuplicateResolutionToRefund
// settled as cash, still reserved for a refund, and returned to credit.
type DuplicateResolutionRefundResult struct {
	Resolution      DuplicateResolution              `json:"resolution"`
	Settled         DuplicateResolutionRefundOutcome `json:"settled"`
	Pending         DuplicateResolutionRefundOutcome `json:"pending"`
	Returned        DuplicateResolutionRefundOutcome `json:"returned"`
	RemainingCredit catalog.Decimal                  `json:"remaining_credit"`
	// AlreadySpent reports that no resolution credit was spendable at confirmation.
	AlreadySpent bool `json:"already_spent"`
}
