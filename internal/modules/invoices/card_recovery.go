package invoices

import (
	"context"
	"time"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// restoreInvoiceCard completes card storage after the invoice already granted its
// paid access. The caller holds the customer and invoice locks. A later customer
// decision, including a revoked agreement, takes precedence over this retry.
// The restored subscriptions follow the default the card becomes, or keep it
// as their own (adoptCard).
func (s *Service) restoreInvoiceCard(ctx context.Context, d *db.DB, invoice *Invoice, paid *Charge, now time.Time) error {
	q := d.Gen(ctx)
	repo := subscriptions.NewSubscriptionRepo(d)
	var restored []*models.Subscription
	for _, line := range invoice.Lines {
		if line.SubscriptionID == nil {
			continue
		}
		sub, err := repo.GetByIDForUpdate(ctx, *line.SubscriptionID)
		if err != nil {
			return err
		}
		if sub.CustomerID != invoice.CustomerID || sub.PspID != paid.PSPID || sub.CollectionPolicy != models.CollectionPolicyEngine || sub.Status != models.StatusPastDue || sub.PaymentMethodID != nil {
			continue
		}
		c, hasCase, err := subscriptions.LockCase(ctx, d, sub)
		if err != nil {
			return err
		}
		if collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, hasCase) != models.DunningStateAwaitingMethod {
			continue
		}
		history, err := q.HasSubscriptionMandate(ctx, gen.HasSubscriptionMandateParams{MerchantID: invoice.MerchantID, CustomerID: invoice.CustomerID, SubscriptionID: sub.ID})
		if err != nil {
			return err
		}
		if history {
			continue
		}
		if _, err := payments.CreateMandate(ctx, q, payments.MandateAgreement{MerchantID: invoice.MerchantID, CustomerID: invoice.CustomerID, PaymentMethodID: paid.PaymentMethodID, PSPID: paid.PSPID,
			Rail: paid.Rail, Kind: charge.AgreementRecurring, SubscriptionID: &sub.ID, Lineage: paid.lineage(), AcceptedAt: now}); err != nil {
			return err
		}
		if !hasCase {
			// This invoice already paid for the current period and no renewal
			// invoice has opened yet. Keeping its card completes enrollment.
			_, err = subscriptions.Transition(sub, lifecycle.Reinstate{PeriodStart: *sub.CurrentPeriodStartsAt, PeriodEnd: *sub.CurrentPeriodEndsAt}, now)
		} else {
			err = subscriptions.ReplaceMethod(ctx, d, sub, now)
		}
		if err != nil {
			return err
		}
		if err := repo.UpdateAt(ctx, sub, now); err != nil {
			return err
		}
		if err := subscriptions.ResolveMethodNotice(ctx, d, sub, now); err != nil {
			return err
		}
		if err := s.Memberships.EnsureRenewalGrace(ctx, d, sub); err != nil {
			return err
		}
		restored = append(restored, sub)
	}
	if paid.Reuse && (len(restored) > 0 || invoice.PaymentMethodID == nil) {
		if err := payments.RecordStoredMandate(ctx, q, payments.StoredMandate{MerchantID: invoice.MerchantID, CustomerID: invoice.CustomerID, PaymentMethodID: paid.PaymentMethodID, PSPID: paid.PSPID,
			Rail: paid.Rail, Lineage: *paid.lineage(), AcceptedAt: now}); err != nil {
			return err
		}
	}
	if len(restored) == 0 {
		return nil
	}
	own, err := s.adoptCard(ctx, d, invoice, paid)
	if err != nil || !own {
		return err
	}
	// Kept as their own: the adoption wrote nothing.
	for _, sub := range restored {
		sub.PaymentMethodID = &paid.PaymentMethodID
		if err := repo.UpdateAt(ctx, sub, now); err != nil {
			return err
		}
	}
	return nil
}
