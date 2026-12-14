package invoices

import (
	"context"
	"time"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/subscriptionlog"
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
		beforeVersion := sub.RowVersion
		fromDunning := models.DunningStateAwaitingMethod
		decision := "method_replaced"
		if !hasCase {
			decision = "reinstate"
		}
		by := subscriptionlog.By(ctx, decision)
		by.FromDunningState = string(fromDunning)
		if hasCase {
			if err := subscriptions.ReplaceMethod(ctx, d, sub, now); err != nil {
				return err
			}
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     sub.MerchantID,
			SubscriptionID: sub.ID,
			FactType:       subscriptionlog.FactPaymentMethodUpdated,
			EffectiveAt:    now.UTC(),
			ObservedAt:     now.UTC(),
			DedupeKey:      "card_recovery_pm:" + invoice.ID.String() + ":" + paid.PaymentMethodID.String(),
			Source:         subscriptionlog.NormalizeFactSource(by.Origin, "system"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			Payload: map[string]any{
				"replaced": true,
			},
		}); err != nil {
			return err
		}
		if !hasCase {
			// This invoice already paid for the current period and no renewal
			// invoice has opened yet. Keeping its card completes enrollment.
			payload := map[string]any{}
			if sub.CurrentPeriodStartsAt != nil {
				payload["period_start"] = sub.CurrentPeriodStartsAt.UTC()
			}
			if sub.CurrentPeriodEndsAt != nil {
				payload["period_end"] = sub.CurrentPeriodEndsAt.UTC()
			}
			if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
				MerchantID:     sub.MerchantID,
				SubscriptionID: sub.ID,
				FactType:       subscriptionlog.FactReinstateRequested,
				EffectiveAt:    now.UTC(),
				ObservedAt:     now.UTC(),
				DedupeKey:      "card_recovery_reinstate:" + invoice.ID.String() + ":" + paid.PaymentMethodID.String(),
				Source:         subscriptionlog.NormalizeFactSource(by.Origin, "system"),
				Actor:          by.Actor,
				Executor:       by.Executor,
				OperationID:    by.OperationID,
				Payload:        payload,
			}); err != nil {
				return err
			}
		}
		if _, err := subscriptions.ReprojectEngine(ctx, d, sub, now, by); err != nil {
			return err
		}
		if sub.RowVersion == beforeVersion && sub.Status == models.StatusPastDue {
			var toDunning models.DunningState
			if sub.DunningState != nil {
				toDunning = *sub.DunningState
			}
			if fromDunning != toDunning {
				if err := subscriptions.RecordCasePhaseChange(ctx, d, sub, fromDunning, toDunning, now, by); err != nil {
					return err
				}
			}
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
		by := subscriptionlog.By(ctx, "")
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:      sub.MerchantID,
			SubscriptionID:  sub.ID,
			FactType:        subscriptionlog.FactPaymentMethodUpdated,
			EffectiveAt:     now.UTC(),
			ObservedAt:      now.UTC(),
			DedupeKey:       "card_recovery_own:" + invoice.ID.String() + ":" + paid.PaymentMethodID.String(),
			Source:          subscriptionlog.NormalizeFactSource(by.Origin, "system"),
			Actor:           by.Actor,
			Executor:        by.Executor,
			OperationID:     by.OperationID,
			PaymentMethodID: &paid.PaymentMethodID,
			Payload: map[string]any{
				"payment_method_id": paid.PaymentMethodID,
				"replaced":          false,
			},
		}); err != nil {
			return err
		}
		if _, err := subscriptions.ReprojectEngine(ctx, d, sub, now, by); err != nil {
			return err
		}
	}
	return nil
}
