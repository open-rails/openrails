package stripe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

var _ rails.CollectionAdapterProvider = (*Rail)(nil)

// PrepareCollection prepares a Stripe Invoicing collection charge on a saved
// Stripe payment method and merchant-scoped Stripe customer.
func (r *Rail) PrepareCollection(ctx context.Context, target rails.PSPTarget, req rails.CollectionChargeRequest) (rails.PreparedCollectionCharge, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return nil, err
	}
	paymentMethodID := strings.TrimSpace(req.RailMethodRef)
	if paymentMethodID == "" || strings.HasPrefix(paymentMethodID, "stripe:") {
		return nil, errors.New("stripe payment method missing reusable payment_method id")
	}
	if err := moneyutil.RequireFiatCurrency(req.Currency); err != nil {
		return nil, fmt.Errorf("stripe collection: refusing to charge without an established currency: %w", err)
	}
	customerID := req.ProviderCustomerRef
	if customerID == "" {
		return nil, errors.New("Stripe collection requires the frozen provider customer and method")
	}
	openRailsInvoiceID := ""
	if req.InvoiceID != nil {
		openRailsInvoiceID = req.InvoiceID.String()
	}
	params := StripeInvoiceCollectionParams{
		CustomerID:          customerID,
		PaymentMethodID:     paymentMethodID,
		AmountCents:         req.AmountCents,
		Currency:            req.Currency,
		Description:         req.Description,
		IdempotencyKey:      strings.TrimSpace(req.IdempotencyKey),
		OpenRailsInvoiceID:  openRailsInvoiceID,
		OpenRailsMerchantID: req.MerchantID.String(),
		OpenRailsCustomerID: req.CustomerID.String(),
	}
	return func(ctx context.Context) (rails.CollectionChargeResult, error) {
		result, err := svc.CollectInvoice(ctx, params)
		if err != nil {
			refused, ok := stripeDefinitiveRefusal(err)
			if !ok {
				return rails.CollectionChargeResult{}, err
			}
			// A refusal is definitive only once nothing of this operation can
			// still be charged at Stripe: the sequence may have left a draft or
			// open invoice behind. Cleanup failure keeps the outcome unknown.
			if cerr := svc.CleanupCollection(ctx, customerID, params.IdempotencyKey); cerr != nil {
				return rails.CollectionChargeResult{}, fmt.Errorf("stripe refused (%v) but its objects could not be cleaned up: %w", err, cerr)
			}
			return refused, nil
		}
		transactionID := strings.TrimSpace(result.ChargeID)
		if transactionID == "" {
			transactionID = strings.TrimSpace(result.PaymentIntentID)
		}
		return rails.CollectionChargeResult{
			Rail:              string(models.RailStripe),
			TransactionID:     transactionID,
			ExternalInvoiceID: strings.TrimSpace(result.InvoiceID),
		}, nil
	}, nil
}

// ReadCollectionReceipt reads back the collected Stripe invoice for reconciliation.
func (r *Rail) ReadCollectionReceipt(ctx context.Context, target rails.PSPTarget, query rails.CollectionReceiptQuery) (rails.CollectionReceiptRead, bool, error) {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return rails.CollectionReceiptRead{}, false, err
	}
	accountMerchant, accountPSP := svc.AccountIdentity()
	if accountMerchant != target.MerchantID.UUID() || accountPSP != target.ID {
		return rails.CollectionReceiptRead{}, false, errors.New("Stripe reader is armed for another provider account")
	}
	facts, found, err := svc.GetCollectedInvoice(ctx, query.Reference)
	if err != nil || !found {
		return rails.CollectionReceiptRead{}, found, err
	}
	return rails.CollectionReceiptRead{Stripe: &facts}, true, nil
}

// ConfirmCollectionNotExecuted cleans up Stripe collection objects under the
// operation's key and verifies they cannot be charged.
func (r *Rail) ConfirmCollectionNotExecuted(ctx context.Context, target rails.PSPTarget, providerCustomerRef, operationKey string, _ rails.CollectionReceiptQuery) error {
	svc, err := r.accountService(ctx, target)
	if err != nil {
		return err
	}
	return svc.CleanupCollection(ctx, providerCustomerRef, operationKey)
}

// ReadObservedUsageReceipt is NMI-only; Stripe returns an error.
func (r *Rail) ReadObservedUsageReceipt(context.Context, rails.PSPTarget, string) (rails.InvoiceSaleEvidence, error) {
	return rails.InvoiceSaleEvidence{}, errors.New("observed usage receipt recovery is not supported on Stripe")
}

// FindObservedUsageReceipt is NMI-only; Stripe returns (zero, false, nil).
func (r *Rail) FindObservedUsageReceipt(context.Context, rails.PSPTarget, uuid.UUID) (rails.InvoiceSaleEvidence, bool, error) {
	return rails.InvoiceSaleEvidence{}, false, nil
}

// stripeDefinitiveRefusal classifies a Stripe error answer. A 4xx other than
// an idempotency conflict or rate limit is a parsed refusal.
func stripeDefinitiveRefusal(err error) (rails.CollectionChargeResult, bool) {
	var apiErr *StripeAPIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode < 400 || apiErr.StatusCode >= 500 {
		return rails.CollectionChargeResult{}, false
	}
	switch apiErr.StatusCode {
	case http.StatusConflict, http.StatusTooManyRequests:
		return rails.CollectionChargeResult{}, false
	}
	code := apiErr.FailureCode()
	message := apiErr.Error()
	return rails.CollectionChargeResult{
		Rail:           string(models.RailStripe),
		Declined:       true,
		FailureCode:    &code,
		FailureMessage: &message,
		Advice:         apiErr.AdviceCode,
		NetworkAdvice:  apiErr.NetworkAdviceCode,
		IssuerCode:     apiErr.NetworkDeclineCode,
	}, true
}
