package service

import (
	"context"
	"errors"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

func (s *Service) editNMICard(ctx context.Context, method gen.BillingPaymentMethod, edit billing.UpdatePaymentMethodParams) error {
	vault, ref := models.DerefStr(method.RailCustomerRef), models.DerefStr(method.RailMethodRef)
	if method.PspID == nil || vault == "" {
		return ErrPaymentMethodNotUsable
	}
	billingID := ref
	if billingID == "" {
		reader, ok := rails.As[rails.CardVaultAdapter](s.rt.Rails, models.RailNMI)
		if !ok {
			return payments.ErrPaymentMethodProviderUnavailable
		}
		card, found, err := reader.ReadVaultedCard(ctx, methodPSPTarget(method, models.RailNMI), vault)
		if err != nil {
			return err
		}
		if !found || !card.HasCard || card.MethodRef == "" {
			return ErrPaymentMethodNotUsable
		}
		billingID = card.MethodRef
	}
	result, err := s.rt.IntentRunner().EditNMICard(ctx, intents.EnqueueParams{
		MerchantID: method.MerchantID, Provider: string(models.RailNMI), PspID: *method.PspID,
		CustomerID: &method.CustomerID, PaymentMethodID: &method.ID, Origin: intents.OriginUser,
		IdempotencyKey: "pmedit:" + uuidutil.NewV7().String(), NextAttemptAt: s.now(),
	}, intents.NMICardEditPayload{Vault: vault, BillingID: billingID, MethodRef: ref, Edit: edit})
	switch {
	case errors.Is(err, intents.ErrCardEditPending):
		return rails.ErrTransportAmbiguous
	case errors.Is(err, intents.ErrCardEditTargetChanged), errors.Is(err, payments.ErrPaymentMethodDeleteProcessing), errors.Is(err, payments.ErrPaymentMethodDeleteUnsafe):
		return ErrPaymentMethodNotUsable
	case err != nil:
		return err
	}
	switch result.Status {
	case intents.StatusSucceeded:
		return nil
	case intents.StatusFailedTerminal:
		return ErrPaymentMethodEditRefused
	case intents.StatusSuperseded:
		return ErrPaymentMethodNotUsable
	case intents.StatusPending, intents.StatusFailedRetryable:
		return payments.ErrPaymentMethodProviderUnavailable
	default:
		return rails.ErrTransportAmbiguous
	}
}
