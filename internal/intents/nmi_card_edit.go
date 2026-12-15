package intents

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
)

const (
	TypeNMICardEdit = "nmi_card_edit"
	NMICardEditSent = "card_edit_sent"
)

var ErrCardEditPending = errors.New("an earlier NMI card edit is unresolved")
var ErrCardEditTargetChanged = errors.New("the NMI card's vault binding or status changed")

type NMICardEditPayload struct {
	Vault     string                            `json:"vault"`
	BillingID string                            `json:"billing_id"`
	MethodRef string                            `json:"method_ref"`
	Edit      billing.UpdatePaymentMethodParams `json:"edit"`
}

func (p NMICardEditPayload) Matches(method gen.BillingPaymentMethod, customer, psp uuid.UUID) bool {
	return method.CustomerID == customer && method.Custodian == models.CustodianNMI &&
		method.PspID != nil && *method.PspID == psp && payments.Chargeable(method) &&
		models.DerefStr(method.RailCustomerRef) == p.Vault && models.DerefStr(method.RailMethodRef) == p.MethodRef
}

// EditNMICard accepts one frozen write for the billing entry before running it inline.
func (r *Runner) EditNMICard(ctx context.Context, p EnqueueParams, terms NMICardEditPayload) (gen.BillingAction, error) {
	mid, err := merchant.Require(ctx)
	if err != nil || mid.UUID() != p.MerchantID {
		return gen.BillingAction{}, ErrCardEditTargetChanged
	}
	s := r.Store
	p.IntentType, p.Payload, p.Inline = TypeNMICardEdit, terms, true
	var row gen.BillingAction
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: p.MerchantID, ID: *p.CustomerID}); err != nil {
			return err
		}
		if err := payments.LockNativeVault(ctx, q, p.MerchantID, p.PspID, terms.Vault); err != nil {
			return err
		}
		if err := payments.RequireNativeVaultAvailable(ctx, q, p.MerchantID, p.PspID, terms.Vault, terms.BillingID); err != nil {
			return err
		}
		method, err := q.GetPaymentMethodForUpdate(ctx, gen.GetPaymentMethodForUpdateParams{MerchantID: p.MerchantID, ID: *p.PaymentMethodID})
		if err != nil {
			return err
		}
		if !terms.Matches(method, *p.CustomerID, p.PspID) {
			return ErrCardEditTargetChanged
		}
		if _, err := q.LiveNMICardEdit(ctx, gen.LiveNMICardEditParams{MerchantID: p.MerchantID, PspID: p.PspID, Vault: terms.Vault, MethodRef: terms.BillingID}); err == nil {
			return ErrCardEditPending
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		row, err = s.withTxDB(d).enqueue(ctx, p)
		return err
	})
	if err != nil {
		return row, err
	}
	return r.executeInline(ctx, row)
}
