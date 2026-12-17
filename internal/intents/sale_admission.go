package intents

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func (s *Store) enqueueSale(ctx context.Context, p EnqueueParams) (gen.BillingAction, error) {
	var row gen.BillingAction
	mid, err := merchant.Require(ctx)
	if err != nil || mid.UUID() != p.MerchantID {
		return row, errors.New("sale merchant does not match context")
	}
	raw, err := json.Marshal(p.Payload)
	if err != nil {
		return row, err
	}
	target := p.PspID
	if target == uuid.Nil {
		target, err = db.RequirePSPID(ctx)
		if err != nil {
			return row, err
		}
	}
	// Read only the requested lock coordinates here. Full canonical validation
	// runs against the real inserted/existing row before this transaction commits.
	var terms payments.NMISalePayload
	if err := json.Unmarshal(raw, &terms); err != nil {
		return row, err
	}
	customer, err := uuid.Parse(terms.UserID)
	if err != nil || customer == uuid.Nil || (terms.InvoiceID == uuid.Nil) == (terms.CheckoutSessionID == uuid.Nil) || p.PriceID != nil || terms.Instrument.PSPID != target || p.OperationID == uuid.Nil {
		return row, errors.New("sale admission coordinates contradict requested purchase")
	}
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: p.MerchantID, ID: customer}); err != nil {
			return err
		}
		store := s.withTxDB(d)
		previous, err := store.GetByIdempotencyKey(ctx, p.IdempotencyKey)
		if err == nil {
			accepted, err := payments.DecodeNMISalePayload(previous)
			if err != nil {
				return err
			}
			if previous.ID != p.OperationID || !sameSaleAdmission(accepted, terms) {
				return apperr.Conflictf("purchase key belongs to another accepted purchase")
			}
			row = previous
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// An invoice's new card is saved by the sale itself: no method exists yet.
		if !terms.NewCard {
			method, err := d.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: p.MerchantID, ID: terms.PaymentMethodID})
			if err != nil {
				return err
			}
			if method.CustomerID != customer || !payments.Chargeable(method) {
				return apperr.Conflictf("sale instrument changed before admission")
			}
			if method.Rail != p.Provider {
				if err := payments.MayCharge(ctx, d.Gen(ctx), method, target); err != nil {
					return apperr.Conflictf("sale instrument changed before admission")
				}
			}
			if err := terms.Instrument.Matches(method); err != nil {
				return err
			}
			if err := payments.RecheckMandate(ctx, d.Gen(ctx), p.MerchantID, terms.Instrument.Mandate); err != nil {
				return err
			}
		}
		p.operationID = p.OperationID
		p.CustomerID = &customer
		p.InvoiceID = uuidPtrOrNil(terms.InvoiceID)
		amount := terms.Amount
		p.Amount = &amount
		p.Currency = terms.Currency
		row, err = store.enqueue(ctx, p)
		if err != nil {
			return err
		}
		if row.ID != p.OperationID {
			return apperr.Conflictf("purchase key belongs to another accepted purchase")
		}
		// The sale is its payable's collection from its acceptance, on the
		// application's clock (created_at is the database's): the live
		// collection index refuses a second while it runs.
		n, err := d.Gen(ctx).BindActionCollection(ctx, gen.BindActionCollectionParams{MerchantID: p.MerchantID, ID: row.ID, CustomerID: customer,
			InvoiceID: uuidPtrOrNil(terms.InvoiceID), CheckoutSessionID: uuidPtrOrNil(terms.CheckoutSessionID), Amount: terms.Amount, Currency: terms.Currency, Now: terms.AcceptedAt})
		if err != nil {
			return err
		}
		if n != 1 {
			return apperr.Conflictf("purchase key belongs to another accepted purchase")
		}
		if row, err = store.Get(ctx, row.ID); err != nil {
			return err
		}
		accepted, err := payments.DecodeNMISalePayload(row)
		if err != nil {
			return err
		}
		if !sameSaleAdmission(accepted, terms) {
			return apperr.Conflictf("purchase key belongs to another accepted purchase")
		}
		return nil
	})
	return row, err
}

func sameSaleAdmission(accepted, terms payments.NMISalePayload) bool {
	return accepted.InvoiceID == terms.InvoiceID &&
		accepted.CheckoutSessionID == terms.CheckoutSessionID && accepted.UserID == terms.UserID &&
		accepted.RequestFingerprint == terms.RequestFingerprint && accepted.PaymentMethodID == terms.PaymentMethodID &&
		accepted.Instrument.PSPID == terms.Instrument.PSPID
}
