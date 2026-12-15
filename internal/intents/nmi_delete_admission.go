package intents

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
)

func (s *Store) enqueueNMIMethodDelete(ctx context.Context, p EnqueueParams) (gen.BillingAction, error) {
	var row gen.BillingAction
	mid, err := merchant.Require(ctx)
	if err != nil || mid.UUID() != p.MerchantID {
		return row, payments.ErrPaymentMethodDeleteUnsafe
	}
	raw, err := json.Marshal(p.Payload)
	if err != nil {
		return row, err
	}
	var terms NMIPaymentMethodDeletePayload
	if err = json.Unmarshal(raw, &terms); err != nil {
		return row, err
	}
	customer, err := uuid.Parse(terms.UserID)
	if err != nil || customer == uuid.Nil || p.Provider != "nmi" || terms.PaymentMethodID == uuid.Nil || !methodDeleteKeyMatches(p.IdempotencyKey, terms.PaymentMethodID) || p.CustodianID != uuid.Nil || p.SubscriptionID != nil || p.PaymentID != nil || p.PriceID != nil || p.ExpiresAt != nil {
		return row, payments.ErrPaymentMethodDeleteUnsafe
	}
	if err := validatePaymentMethodDeleteAuthority(ctx, p); err != nil {
		return row, err
	}
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		store := s.withTxDB(d)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: p.MerchantID, ID: customer}); err != nil {
			return err
		}
		prior, err := store.GetByIdempotencyKey(ctx, p.IdempotencyKey)
		if err == nil && !revivable(prior) {
			accepted, err := decodeNMIVaultDeletePayload(prior)
			if err != nil {
				return err
			}
			requested := accepted
			requested.BillingEntryOnly = terms.BillingEntryOnly
			requested.ErasedBy = terms.ErasedBy
			requested.ErasureReason = terms.ErasureReason
			if requested != terms || prior.PspID == nil || *prior.PspID != p.PspID || prior.Rail != p.Provider {
				return payments.ErrPaymentMethodDeleteUnsafe
			}
			row = prior
			return nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := payments.LockNativeVault(ctx, q, p.MerchantID, p.PspID, terms.RailCustomerRef); err != nil {
			return err
		}
		if err := payments.RequireNativeVaultAvailable(ctx, q, p.MerchantID, p.PspID, terms.RailCustomerRef, terms.RailMethodRef); err != nil {
			return err
		}
		method, err := q.LockPaymentMethodForCustodyRemap(ctx, gen.LockPaymentMethodForCustodyRemapParams{MerchantID: p.MerchantID, ID: terms.PaymentMethodID})
		if err != nil {
			return err
		}
		if method.CustomerID != customer || method.Custodian != models.CustodianNMI || method.PspID == nil || *method.PspID != p.PspID || method.Rail != p.Provider || models.DerefStr(method.RailCustomerRef) != terms.RailCustomerRef || models.DerefStr(method.RailMethodRef) != terms.RailMethodRef || method.ErasedAt != nil {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		if method.VaultEnvironment != nil && terms.VaultEnvironment != "" && *method.VaultEnvironment != terms.VaultEnvironment {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		psp, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: p.MerchantID, ID: p.PspID})
		if err != nil {
			return err
		}
		if method.VaultEnvironment != nil && *method.VaultEnvironment != "" && *method.VaultEnvironment != psp.Environment {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		autonomous := terms.ErasedBy == string(payments.ErasureByRetention)
		if err := CheckDeletionMethodUnused(ctx, q, p.MerchantID, method.ID, 0, autonomous, p.NextAttemptAt); err != nil {
			return err
		}
		aliases, err := q.CountNativeVaultAliases(ctx, gen.CountNativeVaultAliasesParams{MerchantID: p.MerchantID, PspID: p.PspID, CustomerRef: terms.RailCustomerRef, ExcludeID: method.ID})
		if err != nil {
			return err
		}
		terms.BillingEntryOnly = aliases > 0
		if terms.BillingEntryOnly && terms.RailMethodRef == "" {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		billingID := ""
		if terms.BillingEntryOnly {
			billingID = terms.RailMethodRef
		}
		if _, err := q.LiveNMICardEdit(ctx, gen.LiveNMICardEditParams{MerchantID: p.MerchantID, PspID: p.PspID, Vault: terms.RailCustomerRef, MethodRef: billingID}); err == nil {
			return payments.ErrPaymentMethodDeleteProcessing
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if terms.VaultEnvironment == "" && method.VaultEnvironment != nil {
			terms.VaultEnvironment = *method.VaultEnvironment
		}
		p.Payload = terms
		row, err = store.enqueue(ctx, p)
		if err != nil {
			return err
		}
		return removalEnds(ctx, q, p.MerchantID, method.ID, row.ID, p.NextAttemptAt)
	})
	return row, err
}
