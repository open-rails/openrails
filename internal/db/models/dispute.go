package models

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

// Dispute is a stored provider dispute case (inquiry, chargeback, prevented
// dispute, or fraud warning) with orthogonal provider verification tracking.
type Dispute struct {
	MerchantID        uuid.UUID             `json:"-"`
	ID                uuid.UUID             `json:"id"`
	PspID             uuid.UUID             `json:"psp_id"`
	Rail              Rail                  `json:"rail"`
	ProviderRef       string                `json:"provider_ref"`
	CustomerID        *uuid.UUID            `json:"customer_id"`
	PaymentID         *uuid.UUID            `json:"payment_id"`
	Kind              billing.DisputeKind   `json:"kind"`
	Network           billing.CardNetwork   `json:"network"`
	Reason            billing.DisputeReason `json:"reason"`
	ReasonCode        string                `json:"reason_code"`
	ProviderReason    string                `json:"provider_reason"`
	Amount            *int64                `json:"amount"`
	Currency          *string               `json:"currency"`
	Status            billing.DisputeStatus `json:"status"`
	SyncStatus        SyncStatus            `json:"sync_status"`
	SyncCheckedAt     *time.Time            `json:"-"`
	DisputedAt        time.Time             `json:"disputed_at"`
	ChargebackAt      *time.Time            `json:"chargeback_at"`
	ClosedAt          *time.Time            `json:"closed_at"`
	ReversalPaymentID *uuid.UUID            `json:"reversal_payment_id"`
	RecoveryPaymentID *uuid.UUID            `json:"recovery_payment_id"`
	AbsorbedRefundRef string                `json:"-"`
	ObservedVia       string                `json:"-"`
	Actionable        *bool                 `json:"actionable"`
	Response          *string               `json:"response"`
	EndedAt           *time.Time            `json:"-"`
	RespondedAt       *time.Time            `json:"-"`
	CreatedAt         time.Time             `json:"created_at"`
	UpdatedAt         time.Time             `json:"updated_at"`
}
