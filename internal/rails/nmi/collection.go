package nmi

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

var (
	_ rails.CollectionAdapterProvider = (*Rail)(nil)
	_ rails.RecurringEngineAdapter    = (*Rail)(nil)
	_ rails.RefundReadinessChecker    = (*Rail)(nil)
)

// CheckRefundReady verifies that the NMI PSP is armed and not disarmed by
// provider posture before reserving an admin refund locally.
func (r *Rail) CheckRefundReady(ctx context.Context, target rails.PSPTarget) error {
	var pspID *uuid.UUID
	if target.ID != uuid.Nil {
		id := target.ID
		pspID = &id
	}
	client, ok, err := r.armer().ResolveNMIClient(ctx, target.MerchantID.UUID(), pspID)
	if err != nil || !ok || client == nil {
		return fmt.Errorf("nmi refunds are unavailable: the payment's rail account is not armed: %w", rails.ErrAccountNotArmed)
	}
	if !client.Live() && !client.LoopbackFixture {
		if status, known := providerposture.Process().Lookup(client.PostureKey()); known && !status.Armed() {
			return fmt.Errorf("nmi refunds are unavailable: the account's %s environment is not verified (%s): %w", client.Environment, status.Verdict.String(), rails.ErrAccountNotArmed)
		}
	}
	return nil
}

// PrepareCollection validates and prepares an unscheduled NMI vault invoice
// collection charge.
func (r *Rail) PrepareCollection(ctx context.Context, target rails.PSPTarget, req rails.CollectionChargeRequest) (rails.PreparedCollectionCharge, error) {
	currency := moneyutil.NormalizeCurrency(req.Currency)
	if err := moneyutil.RequireFiatCurrency(currency); err != nil {
		return nil, fmt.Errorf("nmi collection: refusing to charge without an established currency: %w", err)
	}
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	if client.ReadOnly {
		return nil, fmt.Errorf("nmi client is read-only (readonly write posture): %w", rails.ErrProviderReadOnly)
	}
	customerRef := strings.TrimSpace(req.RailCustomerRef)
	if customerRef == "" {
		return nil, errors.New("nmi payment method missing customer vault id")
	}
	if req.AmountCents <= 0 {
		return nil, errors.New("nmi collection: amount must be positive")
	}
	if req.Mandate == nil || strings.TrimSpace(req.Mandate.InitialTransactionID) == "" {
		return nil, errors.New("nmi collection: stored-credential mandate is required")
	}
	initiator := charge.InitiatorMerchant
	agreement := charge.AgreementUnscheduled
	if req.CustomerInitiated {
		initiator = charge.InitiatorCustomer
		agreement = charge.AgreementCardOnFile
	}
	chargeReq := charge.Request{
		Instrument: charge.Instrument{
			PaymentMethodID: req.PaymentMethodID,
			Rail:            string(models.RailNMI),
			CustomerRef:     customerRef,
			MethodRef:       strings.TrimSpace(req.RailMethodRef),
		},
		AmountMinor: req.AmountCents,
		Currency:    currency,
		Description: req.Description,
		OrderRef:    req.IdempotencyKey,
		Context: charge.Context{
			Initiator: initiator,
			Agreement: agreement,
			Cites:     req.Mandate,
		},
	}
	charger := NewDirectCharger(client)
	return func(ctx context.Context) (rails.CollectionChargeResult, error) {
		res, err := charger.Charge(ctx, chargeReq)
		if err != nil {
			return rails.CollectionChargeResult{}, err
		}
		return rails.CollectionChargeResult{
			Rail:           string(models.RailNMI),
			TransactionID:  res.TransactionID,
			TokenType:      res.TokenType,
			Declined:       res.Declined,
			FailureCode:    res.FailureCode,
			FailureMessage: res.FailureMessage,
		}, nil
	}, nil
}

// ReadCollectionReceipt reads back qualified NMI sale evidence on the accepted PSP.
func (r *Rail) ReadCollectionReceipt(ctx context.Context, target rails.PSPTarget, query rails.CollectionReceiptQuery) (rails.CollectionReceiptRead, bool, error) {
	facts, found, err := r.ReadCardSaleReceipt(ctx, target, query)
	if err != nil || !found {
		return rails.CollectionReceiptRead{}, found, err
	}
	return rails.CollectionReceiptRead{NMI: &facts}, true, nil
}

// ConfirmCollectionNotExecuted closes only provider-provable nonexecution.
// NMI search absence is never authoritative proof of nonexecution.
func (r *Rail) ConfirmCollectionNotExecuted(ctx context.Context, target rails.PSPTarget, _, _ string, query rails.CollectionReceiptQuery) error {
	facts, found, err := r.ReadCardSaleReceipt(ctx, target, query)
	if errors.Is(err, rails.ErrReceiptMismatch) {
		return fmt.Errorf("provider evidence contradicts the operation: %w", err)
	}
	if err != nil {
		return err
	}
	if found {
		return fmt.Errorf("provider shows successful sale %s; nonexecution is contradicted", facts.TransactionID)
	}
	return errors.New("NMI search absence cannot prove nonexecution after possible submission")
}

// ReadObservedUsageReceipt qualifies one observed full NMI invoice sale.
func (r *Rail) ReadObservedUsageReceipt(ctx context.Context, target rails.PSPTarget, transactionID string) (rails.InvoiceSaleEvidence, error) {
	if target.MerchantID.UUID() == uuid.Nil || target.ID == uuid.Nil {
		return rails.InvoiceSaleEvidence{}, errors.New("observed usage receipt requires merchant and PSP")
	}
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return rails.InvoiceSaleEvidence{}, err
	}
	owner, account := client.AccountIdentity()
	if owner != target.MerchantID.UUID() || account != target.ID {
		return rails.InvoiceSaleEvidence{}, errors.New("NMI reader is armed for another provider account")
	}
	return client.ReadInvoiceSaleEvidence(ctx, transactionID)
}

// FindObservedUsageReceipt searches the authenticated NMI account's history
// for an invoice payment during usage recovery.
func (r *Rail) FindObservedUsageReceipt(ctx context.Context, target rails.PSPTarget, invoiceID uuid.UUID) (rails.InvoiceSaleEvidence, bool, error) {
	if target.MerchantID.UUID() == uuid.Nil || target.ID == uuid.Nil {
		return rails.InvoiceSaleEvidence{}, false, errors.New("observed usage receipt requires merchant and PSP")
	}
	client, err := r.nmiClientForTarget(ctx, target)
	if err != nil {
		return rails.InvoiceSaleEvidence{}, false, err
	}
	owner, account := client.AccountIdentity()
	if owner != target.MerchantID.UUID() || account != target.ID {
		return rails.InvoiceSaleEvidence{}, false, errors.New("NMI reader is armed for another provider account")
	}
	return client.FindInvoiceSaleEvidence(ctx, invoiceID)
}

// PrepareRecurringCharge prepares a direct NMI recurring engine charger.
func (r *Rail) PrepareRecurringCharge(ctx context.Context, target rails.PSPTarget, customerRef, methodRef string) (rails.RecurringCharger, error) {
	var pspID *uuid.UUID
	if target.ID != uuid.Nil {
		id := target.ID
		pspID = &id
	}
	client, armed, err := r.armer().ResolveNMIClient(ctx, target.MerchantID.UUID(), pspID)
	if err != nil {
		return nil, err
	}
	if !armed || client == nil {
		return nil, errors.New("engine NMI account unavailable")
	}
	if err := client.PrepareRecurringSale(ctx, customerRef, methodRef); err != nil {
		return nil, err
	}
	return NewDirectCharger(client), nil
}
