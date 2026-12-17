package checkout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
)

// instrumentFenceParams parameterizes shared pre-submission instrument
// re-validation inside an active merchant transaction.
type instrumentFenceParams struct {
	MerchantID      uuid.UUID
	CustomerID      uuid.UUID
	PaymentMethodID uuid.UUID
	Instrument      payments.FrozenInstrument

	// Optional instrument constraints.
	LockProxiedHandle  bool
	MissingAsChanged   bool
	RequirePANProxy    bool
	ExpectedRail       string
	CheckMayCharge     bool
	RequireAgreement   bool
	ExtraMandate       *charge.Mandate
	PortableSubID      *uuid.UUID
	CheckCustodianBind bool
	Custodians         *custodians.Registry
	DeploymentURL      string
	CustodianBinding   custodians.FrozenBinding
}

// ValidateAndFenceInstrument runs the shared payment-method, mandate, and
// custodian-binding re-checks inside the caller's locked transaction.
func ValidateAndFenceInstrument(ctx context.Context, txdb *db.DB, q *gen.Queries, p instrumentFenceParams) (gen.BillingPaymentMethod, error) {
	var method gen.BillingPaymentMethod
	if p.LockProxiedHandle && p.Instrument.Proxied() {
		handle := payments.CustodianHandle{Custodian: p.Instrument.CustodianID, Method: p.Instrument.RailMethodRef}
		if err := payments.LockCustodianHandles(ctx, q, p.MerchantID, handle); err != nil {
			return method, err
		}
		if err := payments.RequireCustodianHandleAvailable(ctx, q, p.MerchantID, handle); err != nil {
			return method, errors.Join(payments.ErrInstrumentChanged, err)
		}
	}

	method, err := q.GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{
		MerchantID: p.MerchantID,
		ID:         p.PaymentMethodID,
	})
	if err != nil {
		if p.MissingAsChanged && errors.Is(err, pgx.ErrNoRows) {
			return method, payments.ErrInstrumentChanged
		}
		return method, err
	}

	if method.CustomerID != p.CustomerID || !payments.Chargeable(method) {
		return method, payments.ErrInstrumentChanged
	}
	if p.RequirePANProxy && method.ChargeVia != "pan_proxy" {
		return method, payments.ErrInstrumentChanged
	}
	if p.ExpectedRail != "" && normalizeRail(method.Rail) != p.ExpectedRail {
		return method, payments.ErrInstrumentChanged
	}
	if err := p.Instrument.Matches(method); err != nil {
		return method, err
	}

	if p.CheckMayCharge {
		if err := payments.MayCharge(ctx, q, method, p.Instrument.PSPID); errors.Is(err, payments.ErrPSPCannotCharge) {
			return method, fmt.Errorf("%w: %w", payments.ErrInstrumentChanged, err)
		} else if err != nil {
			return method, err
		}
	}
	if p.RequireAgreement {
		if err := requireCollectionAgreement(ctx, q, payments.CustodyOf(txdb), method, false); err != nil {
			if errors.Is(err, payments.ErrAgreementRequired) {
				return method, fmt.Errorf("%w: %w", payments.ErrInstrumentChanged, err)
			}
			return method, err
		}
	}
	if p.ExtraMandate != nil {
		if err := payments.RecheckMandate(ctx, q, p.MerchantID, p.ExtraMandate); err != nil {
			return method, err
		}
	}

	if p.PortableSubID != nil {
		if desc, ok := custodians.DescriptorOf(method.Custodian); ok && desc.PortableAcrossPSPs {
			agreement, err := payments.SubscriptionAgreement(ctx, q, p.MerchantID, p.CustomerID, *p.PortableSubID, method.ID)
			if err != nil {
				return method, errors.Join(payments.ErrInstrumentChanged, err)
			}
			if *payments.MandateLineage(agreement) != *p.Instrument.Mandate {
				return method, payments.ErrInstrumentChanged
			}
			if err := charge.ValidateRecurringAccount(agreement.PspID, p.Instrument.PSPID); err != nil {
				return method, err
			}
		} else if err := payments.RecheckMandate(ctx, q, p.MerchantID, p.Instrument.Mandate); err != nil {
			return method, errors.Join(payments.ErrInstrumentChanged, err)
		}
	} else if err := payments.RecheckMandate(ctx, q, p.MerchantID, p.Instrument.Mandate); err != nil {
		return method, errors.Join(payments.ErrInstrumentChanged, err)
	}

	if p.CheckCustodianBind {
		if err := payments.RecheckCustodianBinding(ctx, p.Custodians, q, payments.CustodyOf(txdb), method, p.Instrument.PSPID, p.DeploymentURL, p.CustodianBinding); err != nil {
			return method, err
		}
	}
	return method, nil
}

// lockAndCheckCollectibleInvoice locks the customer and invoice inside txdb
// and verifies whether the invoice is still collectible for this action.
// Returns (row, readyToOwn, notCollectible, err).
func lockAndCheckCollectibleInvoice(
	ctx context.Context,
	q *gen.Queries,
	in gen.BillingAction,
	p intents.InvoiceCollectionPayload,
) (gen.BillingInvoice, bool, bool, error) {
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.CustomerID}); err != nil {
		return gen.BillingInvoice{}, false, false, err
	}
	row, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: in.MerchantID, ID: p.InvoiceID})
	if err != nil {
		return gen.BillingInvoice{}, false, false, fmt.Errorf("lock order: %w", err)
	}
	if row.ReopensPaymentID != nil {
		pending, err := q.ReopenedDebtPendingRefund(ctx, gen.ReopenedDebtPendingRefundParams{MerchantID: in.MerchantID, ChargebackID: *row.ReopensPaymentID})
		if err != nil || pending {
			return row, false, false, err
		}
	}
	if collectionLive(row, in.ID) {
		return row, true, false, nil
	}
	due := collectible(row)
	if due <= 0 || due != p.Amount || (row.Status != string(billing.InvoiceOpen) && row.Status != string(billing.InvoiceUncollectible)) {
		return row, false, true, nil
	}
	if row.PaymentStatus == string(billing.PaymentIntentProcessing) {
		return row, false, false, nil
	}
	if row.PaymentStatus == string(billing.PaymentIntentRequiresAction) && row.CollectionID != nil {
		waiting, werr := q.GetCollection(ctx, gen.GetCollectionParams{MerchantID: in.MerchantID, ID: *row.CollectionID})
		if werr != nil && !errors.Is(werr, pgx.ErrNoRows) {
			return row, false, false, werr
		}
		if werr == nil && waiting.Status == models.OperationRequiresAction {
			return row, false, false, nil
		}
	}
	return row, true, false, nil
}

// bindCollectibleInvoice marks invoice collection live when not already bound.
func bindCollectibleInvoice(ctx context.Context, txdb *db.DB, row gen.BillingInvoice, in gen.BillingAction, p intents.InvoiceCollectionPayload, now time.Time) error {
	if collectionLive(row, in.ID) {
		return nil
	}
	return usage.StartCollection(ctx, txdb, row, in.ID, p.Instrument.PSPID, p.PaymentMethodID, p.Amount, now)
}
