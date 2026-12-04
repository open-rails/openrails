package intents

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// MethodDeleteCodec inspects stored method_delete rows without a DB, HTTP
// client, or wired adapter handler. Every MethodDeleteAdapter satisfies it.
type MethodDeleteCodec interface {
	ValidateRequest(in gen.BillingProviderIntent) error
	MatchesCard(in gen.BillingProviderIntent, pm *models.PaymentMethod) bool
	TargetCard(in gen.BillingProviderIntent) (paymentMethodID, customerID uuid.UUID, ok bool)
	ValidateArchived(in gen.BillingProviderIntent) (paymentMethodID, customerID uuid.UUID, err error)
}

// DecodeNMIVaultDeletePayload decodes and validates an NMI native-vault card
// removal intent payload.
func DecodeNMIVaultDeletePayload(intent gen.BillingProviderIntent) (NMIPaymentMethodDeletePayload, error) {
	var p NMIPaymentMethodDeletePayload
	if len(intent.Payload) == 0 {
		return p, errors.New("nmi vault delete intent has no payload")
	}
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return p, fmt.Errorf("decode nmi vault delete payload: %w", err)
	}
	if p.PaymentMethodID == uuid.Nil || p.BillingEntryOnly && p.RailMethodRef == "" {
		return p, errors.New("nmi vault delete payload is incomplete")
	}
	return p, nil
}

type nmiMethodDeleteCodec struct{}

func (nmiMethodDeleteCodec) ValidateRequest(in gen.BillingProviderIntent) error {
	_, err := DecodeNMIVaultDeletePayload(in)
	return err
}

func (nmiMethodDeleteCodec) MatchesCard(in gen.BillingProviderIntent, pm *models.PaymentMethod) bool {
	p, err := DecodeNMIVaultDeletePayload(in)
	return err == nil && p.PaymentMethodID == pm.ID && p.UserID == pm.CustomerID.String()
}

func (nmiMethodDeleteCodec) TargetCard(in gen.BillingProviderIntent) (uuid.UUID, uuid.UUID, bool) {
	p, err := DecodeNMIVaultDeletePayload(in)
	if err != nil || in.IntentType != TypeMethodDelete || in.Rail != string(models.RailNMI) || in.PspID == nil || *in.PspID == uuid.Nil || in.CustodianID != nil || !methodDeleteKeyMatches(in.IdempotencyKey, p.PaymentMethodID) {
		return uuid.Nil, uuid.Nil, false
	}
	customer, err := uuid.Parse(p.UserID)
	if err != nil || customer == uuid.Nil {
		return uuid.Nil, uuid.Nil, false
	}
	return p.PaymentMethodID, customer, true
}

func (nmiMethodDeleteCodec) ValidateArchived(in gen.BillingProviderIntent) (uuid.UUID, uuid.UUID, error) {
	invalid := errors.New("invalid terminal payment-method deletion")
	p, err := DecodeNMIVaultDeletePayload(in)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	customer, err := uuid.Parse(p.UserID)
	if err != nil || in.Rail != string(models.RailNMI) || customer == uuid.Nil || in.PspID == nil || *in.PspID == uuid.Nil || in.CustodianID != nil || !methodDeleteKeyMatches(in.IdempotencyKey, p.PaymentMethodID) {
		return uuid.Nil, uuid.Nil, invalid
	}
	var receipt struct {
		Deleted       bool   `json:"deleted"`
		Absent        bool   `json:"verified_absent"`
		EntryAbsent   bool   `json:"verified_entry_absent"`
		AlreadyAbsent bool   `json:"already_absent"`
		NoReference   bool   `json:"no_rail_customer_ref"`
		Vault         string `json:"vault_id"`
		Billing       string `json:"billing_id"`
		Scoped        string `json:"scoped_to_billing_entry"`
	}
	if json.Unmarshal(in.ResultEvidence, &receipt) != nil {
		return uuid.Nil, uuid.Nil, invalid
	}
	if receipt.NoReference {
		if p.RailCustomerRef != "" || receipt.Deleted || receipt.Absent || receipt.EntryAbsent || receipt.AlreadyAbsent {
			return uuid.Nil, uuid.Nil, invalid
		}
	} else if !(receipt.Deleted || receipt.Absent || receipt.EntryAbsent || receipt.AlreadyAbsent) || receipt.Vault != p.RailCustomerRef || receipt.Billing != "" && receipt.Billing != p.RailMethodRef || receipt.Scoped != "" && receipt.Scoped != p.RailMethodRef {
		return uuid.Nil, uuid.Nil, invalid
	}
	if !deletedMethodActorMatches(in, customer) {
		return uuid.Nil, uuid.Nil, invalid
	}
	return p.PaymentMethodID, customer, nil
}

// DeletedMethod validates a terminal instrument decision without requiring the
// removed row. Archives use its immutable customer/ID to explain nullable history.
func DeletedMethod(in gen.BillingProviderIntent) (uuid.UUID, uuid.UUID, error) {
	invalid := errors.New("invalid terminal payment-method deletion")
	if in.ID == uuid.Nil || in.MerchantID == uuid.Nil || in.IntentType != TypeMethodDelete || in.Status != StatusSucceeded {
		return uuid.Nil, uuid.Nil, invalid
	}
	adapter, ok := methodDeleteCodec(in.Rail)
	if !ok {
		return uuid.Nil, uuid.Nil, invalid
	}
	return adapter.ValidateArchived(in)
}

func deletedMethodActorMatches(in gen.BillingProviderIntent, customer uuid.UUID) bool {
	switch Origin(in.Origin) {
	case OriginUser:
		if in.Actor == nil {
			return false
		}
		actor, err := uuid.Parse(*in.Actor)
		return err == nil && actor == customer
	case OriginAdmin, OriginSystem:
		return true
	default:
		return false
	}
}

// DecodeMethodDeleteRequest reads a payment-method removal's accepted request
// whatever became of it: a removal that never ran, expired or was set aside
// keeps only that.
func DecodeMethodDeleteRequest(in gen.BillingProviderIntent) error {
	if in.IntentType != TypeMethodDelete {
		return errors.New("not a payment-method removal")
	}
	adapter, ok := methodDeleteCodec(in.Rail)
	if !ok {
		return errors.New("not a payment-method removal")
	}
	return adapter.ValidateRequest(in)
}
