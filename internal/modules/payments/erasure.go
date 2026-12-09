package payments

import (
	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
)

// ErasureOrigin identifies who initiated a card's erasure; persisted on
// billing.payment_methods.erased_by.
type ErasureOrigin string

const (
	ErasureByCustomer  ErasureOrigin = "customer"
	ErasureByStaff     ErasureOrigin = "staff"
	ErasureByRetention ErasureOrigin = "retention"
	ErasureByProvider  ErasureOrigin = "provider"
	ErasureByPurge     ErasureOrigin = "purge"
)

// ErasureReason explains why a card credential was erased; persisted on
// billing.payment_methods.erasure_reason.
type ErasureReason string

const (
	ErasureReasonOwnerRequest     ErasureReason = "owner_request"
	ErasureReasonClosed           ErasureReason = "closed"
	ErasureReasonCompromised      ErasureReason = "compromised"
	ErasureReasonExpired          ErasureReason = "expired"
	ErasureReasonMerchantPurge    ErasureReason = "merchant_purge"
	ErasureReasonProviderDetached ErasureReason = "provider_detached"
)

// EraseRequest describes one payment method to erase from its vault.
type EraseRequest struct {
	PaymentMethod *models.PaymentMethod
	// By names who initiated the erasure. When empty on an inline request,
	// authority is derived from ctx (customer vs staff).
	By ErasureOrigin
	// Reason explains why the credential is being erased. Defaults to
	// ErasureReasonOwnerRequest for customer/staff and ErasureReasonMerchantPurge
	// for purge.
	Reason ErasureReason
	// Inline executes the erasure synchronously in the caller's request
	// (owner/staff DELETE); false enqueues durable background work for the
	// worker runner (retention sweep, merchant purge).
	Inline bool
}

// EraseResult is the per-item outcome of a batch Erase call.
type EraseResult struct {
	PaymentMethodID uuid.UUID
	OperationID     uuid.UUID
	Outcome         PaymentMethodDeleteOutcome
	Err             error
}
