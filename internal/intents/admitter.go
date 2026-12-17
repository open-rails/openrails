package intents

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Admitter validates intent-specific admission invariants and persists the
// action via Store.InsertAction.
type Admitter func(ctx context.Context, s *Store, p EnqueueParams) (gen.BillingAction, error)

func admitterFor(intentType, rail string) Admitter {
	switch intentType {
	case subscriptions.TypeInitialMembership:
		return func(ctx context.Context, s *Store, p EnqueueParams) (gen.BillingAction, error) {
			return s.enqueueInitialMembership(ctx, p)
		}
	case TypeMethodDelete:
		return admitMethodDelete
	case payments.TypeCardSale:
		return func(ctx context.Context, s *Store, p EnqueueParams) (gen.BillingAction, error) {
			return s.enqueueSale(ctx, p)
		}
	case TypeInvoiceCollection:
		return admitInvoiceCollection
	case subscriptions.TypeSubscriptionCollection:
		return admitSubscriptionCollection
	case subscriptions.TypeManualRebill:
		return admitManualRebill
	case TypeTierChange:
		if rail == string(models.RailNMI) {
			return admitNMITierChange
		}
	}
	return admitDefault
}

func admitDefault(ctx context.Context, s *Store, p EnqueueParams) (gen.BillingAction, error) {
	if p.OperationID != uuid.Nil {
		return gen.BillingAction{}, errors.New("only a sale names its operation id")
	}
	return s.InsertAction(ctx, p)
}

func admitMethodDelete(ctx context.Context, s *Store, p EnqueueParams) (gen.BillingAction, error) {
	if p.Provider == string(models.RailNMI) && p.CustodianID == uuid.Nil {
		return s.enqueueNMIMethodDelete(ctx, p)
	}
	return gen.BillingAction{}, errors.New("custodian deletion requires owned method admission")
}

func admitInvoiceCollection(ctx context.Context, s *Store, p EnqueueParams) (gen.BillingAction, error) {
	if p.OperationID != uuid.Nil {
		return gen.BillingAction{}, errors.New("only a sale names its operation id")
	}
	if p.InvoiceID == nil || *p.InvoiceID == uuid.Nil {
		return gen.BillingAction{}, errors.New("invoice collection requires an invoice")
	}
	target := p.PspID
	if target == uuid.Nil {
		var err error
		target, err = db.RequirePSPID(ctx)
		if err != nil {
			return gen.BillingAction{}, fmt.Errorf("intents: enqueue %s: %w", p.IntentType, err)
		}
		p.PspID = target
	}
	if p.FailoverHop > 0 && p.FailoverGroupID != nil {
		p.operationID = FailoverHopOperationID(*p.FailoverGroupID, p.FailoverHop)
	} else {
		p.operationID = InvoiceCollectionOperationID(p.MerchantID, target, *p.InvoiceID, p.IdempotencyKey)
	}
	return s.InsertAction(ctx, p)
}

// admitSubscriptionCollection admits one engine renewal collection in a single
// pass without re-running PrepareRenewalTerms, reflect.DeepEqual, or
// decode-after-marshal. When the caller already holds the locked transaction
// (s.db.Pool() == nil), it reuses that transaction directly.
func admitSubscriptionCollection(ctx context.Context, s *Store, p EnqueueParams) (gen.BillingAction, error) {
	if p.OperationID != uuid.Nil {
		return gen.BillingAction{}, errors.New("only a sale names its operation id")
	}
	if p.SubscriptionID == nil {
		return gen.BillingAction{}, errors.New("recurring operation requires a subscription")
	}
	payload, ok := p.Payload.(subscriptions.SubscriptionCollectionPayload)
	if !ok || p.PspID == uuid.Nil {
		return gen.BillingAction{}, errors.New("engine admission requires typed system-owned terms")
	}
	validOrigin := (p.Origin == OriginSystem && payload.Initiator == charge.InitiatorMerchant) ||
		(p.Origin == OriginUser && payload.Initiator == charge.InitiatorCustomer && p.Actor == payload.Renewal.CustomerID.String())
	if !validOrigin {
		return gen.BillingAction{}, errors.New("engine admission requires typed system-owned terms")
	}

	admitInTx := func(ctx context.Context, d *db.DB, sub *models.Subscription) (gen.BillingAction, error) {
		if sub.MerchantID != p.MerchantID {
			return gen.BillingAction{}, errors.New("recurring operation merchant does not match subscription")
		}
		bound := s.withTxDB(d)
		if prior, err := bound.GetByIdempotencyKey(ctx, p.IdempotencyKey); err == nil {
			return prior, nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return gen.BillingAction{}, err
		}
		if sub.CollectionPolicy != models.CollectionPolicyEngine || sub.CustomerID != payload.Renewal.CustomerID {
			return gen.BillingAction{}, errors.New("engine operation requires engine scheduling ownership")
		}
		if owner, err := d.Gen(ctx).GetUnresolvedSubscriptionCollection(ctx, gen.GetUnresolvedSubscriptionCollectionParams{
			MerchantID: sub.MerchantID, SubscriptionID: sub.ID,
		}); err == nil {
			return gen.BillingAction{}, fmt.Errorf("subscription already owned by accepted engine operation %s", owner.ID)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return gen.BillingAction{}, err
		}
		if p.CustodianID != uuid.Nil {
			handle := payments.CustodianHandle{Custodian: p.CustodianID, Method: payload.Instrument.RailMethodRef}
			if err := payments.LockCustodianHandles(ctx, d.Gen(ctx), p.MerchantID, handle); err != nil {
				return gen.BillingAction{}, err
			}
			if err := payments.RequireCustodianHandleAvailable(ctx, d.Gen(ctx), p.MerchantID, handle); err != nil {
				return gen.BillingAction{}, err
			}
		}
		if err := checkSubscriptionMutationGuards(ctx, d, sub, false); err != nil {
			return gen.BillingAction{}, err
		}
		if p.FailoverHop > 0 && p.FailoverGroupID != nil {
			p.operationID = FailoverHopOperationID(*p.FailoverGroupID, p.FailoverHop)
		} else {
			p.operationID = subscriptions.SubscriptionCollectionOperationID(p.MerchantID, p.PspID, payload)
		}
		return bound.InsertAction(ctx, p)
	}

	var row gen.BillingAction
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		if s.db.Pool() != nil {
			if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: p.MerchantID, ID: payload.Renewal.CustomerID}); err != nil {
				return err
			}
		}
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, *p.SubscriptionID)
		if err != nil {
			return err
		}
		row, err = admitInTx(ctx, d, sub)
		return err
	})
	return row, err
}

func admitManualRebill(ctx context.Context, s *Store, p EnqueueParams) (gen.BillingAction, error) {
	if p.OperationID != uuid.Nil {
		return gen.BillingAction{}, errors.New("only a sale names its operation id")
	}
	if p.SubscriptionID == nil {
		return gen.BillingAction{}, errors.New("recurring operation requires a subscription")
	}
	var row gen.BillingAction
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, *p.SubscriptionID)
		if err != nil {
			return err
		}
		if sub.MerchantID != p.MerchantID {
			return errors.New("recurring operation merchant does not match subscription")
		}
		bound := s.withTxDB(d)
		if prior, err := bound.GetByIdempotencyKey(ctx, p.IdempotencyKey); err == nil {
			row = prior
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := checkSubscriptionMutationGuards(ctx, d, sub, false); err != nil {
			return err
		}
		row, err = bound.InsertAction(ctx, p)
		return err
	})
	return row, err
}

func admitNMITierChange(ctx context.Context, s *Store, p EnqueueParams) (gen.BillingAction, error) {
	if p.OperationID != uuid.Nil {
		return gen.BillingAction{}, errors.New("only a sale names its operation id")
	}
	if p.SubscriptionID == nil {
		return gen.BillingAction{}, errors.New("recurring operation requires a subscription")
	}
	var row gen.BillingAction
	err := s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, *p.SubscriptionID)
		if err != nil {
			return err
		}
		if sub.MerchantID != p.MerchantID {
			return errors.New("recurring operation merchant does not match subscription")
		}
		bound := s.withTxDB(d)
		if prior, err := bound.GetByIdempotencyKey(ctx, p.IdempotencyKey); err == nil {
			row = prior
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := checkSubscriptionMutationGuards(ctx, d, sub, true); err != nil {
			return err
		}
		row, err = bound.InsertAction(ctx, p)
		if err != nil {
			return err
		}
		// A different subscription can win the merchant-wide key while this
		// subscription is locked. Return its untouched canonical row to the
		// caller's mandatory ownership check before reading its instrument.
		if row.IntentType != p.IntentType || row.SubscriptionID == nil || *row.SubscriptionID != *p.SubscriptionID ||
			(p.PriceID != nil && (row.PriceID == nil || *row.PriceID != *p.PriceID)) {
			return nil
		}
		accepted, err := subscriptions.DecodeNMIUpgradePayload(row)
		if err != nil {
			return err
		}
		method, err := d.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: row.MerchantID, ID: accepted.PaymentMethodID})
		if err != nil {
			return err
		}
		if method.CustomerID.String() != accepted.UserID || method.Rail != row.Rail || !payments.Chargeable(method) {
			return apperr.Conflictf("payment method changed before upgrade admission")
		}
		if accepted.Instrument.Matches(method) != nil || payments.RecheckMandate(ctx, d.Gen(ctx), row.MerchantID, accepted.Instrument.Mandate) != nil {
			return apperr.Conflictf("payment method changed before upgrade admission")
		}
		return nil
	})
	return row, err
}

func checkSubscriptionMutationGuards(ctx context.Context, d *db.DB, sub *models.Subscription, isNMITierChange bool) error {
	// A price migration push writing the schedule finishes first.
	if pushing, err := d.Gen(ctx).SubscriptionSchedulePushInFlight(ctx, gen.SubscriptionSchedulePushInFlightParams{
		MerchantID: sub.MerchantID, SubscriptionID: sub.ID, BeforeID: uuid.Max,
	}); err != nil {
		return err
	} else if pushing {
		return subscriptions.ErrRebillTermsCommitted
	}
	if isNMITierChange {
		return subscriptions.RefuseOwnedRebillTerms(ctx, d, sub)
	}
	if _, err := d.Gen(ctx).GetLiveTierChangeAction(ctx, gen.GetLiveTierChangeActionParams{
		MerchantID: sub.MerchantID, SubscriptionID: sub.ID,
	}); err == nil {
		return subscriptions.ErrRebillTermsCommitted
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}
