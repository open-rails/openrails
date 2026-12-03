package intents

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
)

func deletionMethodUnused(ctx context.Context, q *gen.Queries, mid, id uuid.UUID, accepted int64) error {
	paid, err := q.ListSubscriptionsPaidByMethods(ctx, gen.ListSubscriptionsPaidByMethodsParams{MerchantID: mid, PaymentMethodIds: []uuid.UUID{id}})
	if err != nil {
		return err
	}
	for _, row := range paid {
		if status := models.SubscriptionStatus(row.BillingSubscription.Status); status.Live() || status == models.StatusPending {
			return paymentmethods.ErrPaymentMethodInUse
		}
	}
	n, err := q.CountUnresolvedOperationsNamingPaymentMethod(ctx, gen.CountUnresolvedOperationsNamingPaymentMethodParams{MerchantID: mid, PaymentMethodID: id})
	if err != nil {
		return err
	}
	if n > accepted {
		return paymentmethods.ErrPaymentMethodInUse
	}
	n, err = q.CountInFlightChargeIntentsForPaymentMethod(ctx, gen.CountInFlightChargeIntentsForPaymentMethodParams{MerchantID: mid, PaymentMethodID: id})
	if err != nil {
		return err
	}
	if n > 0 {
		return paymentmethods.ErrPaymentMethodInUse
	}
	return nil
}

// sameDeletionTarget reports whether a neutral vault's card is still the one
// its removal was asked for.
func sameDeletionTarget(row gen.BillingPaymentMethod, pm *models.PaymentMethod) bool {
	return row.ID == pm.ID && row.CustomerID == pm.CustomerID && row.PspID == nil && pm.PspID == nil && row.Custodian == pm.Custodian && row.CustodianID == pm.CustodianID && models.DerefStr(row.RailMethodRef) == pm.RailMethodRef && models.DerefStr(row.RailCustomerRef) == pm.RailCustomerRef
}

func (h *HyperSwitchMethodDeleteHandler) admit(ctx context.Context, store *Store, pm *models.PaymentMethod) (gen.BillingProviderIntent, error) {
	var operation gen.BillingProviderIntent
	mid, err := merchant.Require(ctx)
	if err != nil {
		return operation, err
	}
	if pm == nil || pm.CustomerID == uuid.Nil || pm.Custodian != models.CustodianHyperSwitch || pm.CustodianID == uuid.Nil || pm.RailCustomerRef == "" || pm.RailMethodRef == "" || h.Rails == nil {
		return operation, paymentmethods.ErrPaymentMethodDeleteUnsafe
	}
	origin, actor := paymentMethodDeleteAuthority(ctx, pm.CustomerID)
	key := MethodDeleteKey(pm.ID)
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: pm.CustomerID}); err != nil {
			return err
		}
		scoped := store.withTxDB(d)
		prior, err := scoped.GetByIdempotencyKey(ctx, key)
		if err == nil && !revivable(prior) {
			p, err := DecodeHyperSwitchMethodDelete(prior)
			if err != nil {
				return err
			}
			if p.CustomerID != pm.CustomerID || p.PaymentMethodID != pm.ID {
				return paymentmethods.ErrPaymentMethodDeleteUnsafe
			}
			operation = prior
			return nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		handle := paymentmethods.CustodianHandle{Custodian: pm.CustodianID, Method: pm.RailMethodRef}
		if err := paymentmethods.LockCustodianHandles(ctx, q, mid.UUID(), handle); err != nil {
			return err
		}
		current, err := q.LockPaymentMethodForCustodyRemap(ctx, gen.LockPaymentMethodForCustodyRemapParams{MerchantID: mid.UUID(), ID: pm.ID})
		if err != nil {
			return err
		}
		if !sameDeletionTarget(current, pm) || current.NetworkTokenID != nil || current.ChargeVia != "pan_proxy" {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		if err := paymentmethods.RequireCustodianHandleAvailable(ctx, q, mid.UUID(), handle); err != nil {
			return err
		}
		if err := deletionMethodUnused(ctx, q, mid.UUID(), pm.ID, 0); err != nil {
			return err
		}
		aliases, err := q.CountCustodianMethodAliases(ctx, gen.CountCustodianMethodAliasesParams{MerchantID: mid.UUID(), CustodianID: pm.CustodianID, MethodRef: pm.RailMethodRef, CustomerID: pm.CustomerID})
		if err != nil {
			return err
		}
		if aliases.ForeignCustomers != 0 || aliases.Total == 0 {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		if _, err := q.LockCustodianDeletionAccount(ctx, gen.LockCustodianDeletionAccountParams{MerchantID: mid.UUID(), ID: pm.CustodianID}); err != nil {
			return err
		}
		configuration := merchants.Of(h.DB)
		if configuration == nil {
			return merchants.ErrConfigUnavailable
		}
		account, ok, err := configuration.CustodianScopeByID(ctx, mid, pm.CustodianID)
		if err != nil {
			return err
		}
		if !ok {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		binding, err := deletionBinding(account, h.Rails.Config)
		if err != nil {
			return errors.Join(paymentmethods.ErrPaymentMethodProviderUnavailable, err)
		}
		operation, err = scoped.enqueue(ctx, EnqueueParams{MerchantID: mid.UUID(), Provider: models.CustodianHyperSwitch, CustodianID: pm.CustodianID, IntentType: TypeHyperSwitchMethodDelete, IdempotencyKey: key, Origin: origin, Actor: actor, OriginReason: "user payment-method delete", NextAttemptAt: h.Clock.Now().UTC(), Inline: true, Payload: HyperSwitchMethodDeletePayload{CustomerID: pm.CustomerID, PaymentMethodID: pm.ID, DetachOnly: aliases.Total > 1, Instrument: charge.FreezeCustody(current), Binding: binding, Environment: account.Environment}})
		if err != nil {
			return err
		}
		if _, err := DecodeHyperSwitchMethodDelete(operation); err != nil {
			return err
		}
		return removalEnds(ctx, q, mid.UUID(), pm.ID, h.Clock.Now().UTC())
	})
	return operation, err
}

func (h *HyperSwitchMethodDeleteHandler) checkRemoval(ctx context.Context, in gen.BillingProviderIntent, p HyperSwitchMethodDeletePayload) error {
	return h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.CustomerID}); err != nil {
			return err
		}
		handle := paymentmethods.CustodianHandle{Custodian: *in.CustodianID, Method: p.Instrument.RailMethodRef}
		if err := paymentmethods.LockCustodianHandles(ctx, q, in.MerchantID, handle); err != nil {
			return err
		}
		row, err := q.LockPaymentMethodForCustodyRemap(ctx, gen.LockPaymentMethodForCustodyRemapParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID})
		if err != nil {
			return err
		}
		if row.CustomerID != p.CustomerID || !removalOf(in, row) || p.Instrument.Matches(row) != nil {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		aliases, err := q.CountCustodianMethodAliases(ctx, gen.CountCustodianMethodAliasesParams{MerchantID: in.MerchantID, CustodianID: *in.CustodianID, MethodRef: p.Instrument.RailMethodRef, CustomerID: p.CustomerID})
		if err != nil {
			return err
		}
		if aliases.ForeignCustomers != 0 || (!p.DetachOnly && aliases.Total != 1) || (p.DetachOnly && aliases.Total < 2) {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		return deletionMethodUnused(ctx, q, in.MerchantID, p.PaymentMethodID, 1)
	})
}
