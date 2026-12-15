package subscriptions

import (
	"context"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ApplyPaymentMethodEdit projects the customer's edit onto the locked card and its agreements.
func (s *SubscriptionLifecycleService) ApplyPaymentMethodEdit(ctx context.Context, d *db.DB, locked gen.BillingPaymentMethod, edit billing.UpdatePaymentMethodParams, now time.Time) error {
	q := d.Gen(ctx)
	expMonth, expYear := 0, 0
	if edit.ExpMonth != nil && edit.ExpYear != nil {
		expMonth, expYear = *edit.ExpMonth, *edit.ExpYear
	}
	billingUpdated := false
	if edit.BillingDetails != nil {
		current, err := models.BillingDetailsFromColumn(locked.BillingDetails)
		if err != nil {
			return err
		}
		raw, err := models.BillingDetailsColumn(models.MergeBillingDetails(current, edit.BillingDetails))
		if err != nil {
			return err
		}
		n, err := q.SetPaymentMethodBillingDetails(ctx, gen.SetPaymentMethodBillingDetailsParams{MerchantID: locked.MerchantID, ID: locked.ID, BillingDetails: raw, UpdatedAt: now})
		if err != nil {
			return err
		}
		billingUpdated = n > 0
	}
	cardChanged := false
	if expMonth > 0 {
		life, _, err := s.ApplyCardLifecycle(ctx, d, payments.CardEvent{MerchantID: locked.MerchantID, PaymentMethodID: locked.ID,
			Source: payments.SourceCustomerEdit, Card: payments.Card{Card: models.Card{ExpMonth: expMonth, ExpYear: expYear}}, At: now})
		if err != nil {
			return err
		}
		cardChanged = life.Change != ""
	}
	if billingUpdated && !cardChanged {
		if err := hostevents.RecordPaymentMethod(ctx, q, locked.MerchantID, billing.HostEventPaymentMethodUpdated, billing.PaymentMethodHostEvent{
			PaymentMethodID: billing.PaymentMethodID(locked.ID),
			CustomerID:      billing.CustomerID(locked.CustomerID),
			Rail:            billing.Rail(locked.Rail),
			Status:          locked.Status,
			CardBrand:       models.DerefStr(locked.CardBrand),
			CardLast4:       models.DerefStr(locked.CardLast4),
			CardExpMonth:    locked.CardExpMonth,
			CardExpYear:     locked.CardExpYear,
			Change:          "billing_details",
		}, now, "payment_method.updated:"+locked.ID.String()+":billing:"+uuidutil.NewV7().String()); err != nil {
			return err
		}
	}
	if edit.Reusable != nil {
		if !*edit.Reusable {
			return payments.RevokeMandateReuse(ctx, q, locked.MerchantID, locked.ID, now)
		}
		psp, err := payments.RoutePSP(ctx, payments.CustodyOf(d), locked)
		if err != nil {
			return err
		}
		return payments.ReuseMandate(ctx, q, locked.MerchantID, locked.CustomerID, locked.ID, psp, locked.Rail, now)
	}
	return nil
}
