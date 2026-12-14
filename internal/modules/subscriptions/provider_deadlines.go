package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// A provider-billed subscription whose deadline passed with no word from its
// provider is asked by id: it moves to unverified, keeping access. A clock
// reading is never evidence, so neither ends or charges anything.

// AskProviderPastGrace moves a provider-billed past_due row whose grace ended
// at or before now with no retry scheduled. Reports whether it moved.
func (s *SubscriptionLifecycleService) AskProviderPastGrace(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (bool, error) {
	period := sub.CurrentPeriodEndsAt
	applied := false
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		repo := NewSubscriptionRepo(txdb, s.Clock())
		observed, err := repo.GetByID(ctx, sub.ID)
		if err != nil {
			return fmt.Errorf("ask provider past grace: load %s: %w", sub.ID, err)
		}
		if observed.CustomerID != uuid.Nil {
			if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
				MerchantID: observed.MerchantID,
				ID:         observed.CustomerID,
			}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("ask provider past grace: lock customer %s: %w", observed.CustomerID, err)
			}
		}
		locked, err := repo.GetByIDForUpdate(ctx, sub.ID)
		if err != nil {
			return fmt.Errorf("ask provider past grace: lock %s: %w", sub.ID, err)
		}
		if locked.Status != models.StatusPastDue || locked.CancelAtPeriodEnd || locked.CollectionPolicy == models.CollectionPolicyEngine || !samePeriodEnd(period, locked.CurrentPeriodEndsAt) {
			return nil
		}
		if locked.CollectionPolicy == models.CollectionPolicyNMISchedule {
			c, hasCase, err := LockCase(ctx, txdb, locked)
			if err != nil {
				return err
			}
			if collection.DeriveDunningState(locked.Status, locked.CollectionPolicy, c, hasCase) == models.DunningStateAwaitingMethod {
				return nil
			}
			if !hasCase || c.Wait != collection.WaitProvider || c.EndsAt == nil || c.EndsAt.After(now) {
				return nil
			}
			if due := locked.LoadedPeriodEnd(); !due.IsZero() {
				if err := txdb.Gen(ctx).CloseSubscriptionCase(ctx, gen.CloseSubscriptionCaseParams{
					MerchantID:     locked.MerchantID,
					SubscriptionID: locked.ID,
					DueAt:          due,
					Now:            now,
				}); err != nil {
					return fmt.Errorf("ask provider past grace: close dunning case %s: %w", locked.ID, err)
				}
			}
			if _, err := subscriptionlog.QueueVerification(ctx, txdb.Gen(ctx), locked.MerchantID, locked.ID, locked.PspID, now); err != nil {
				return fmt.Errorf("ask provider past grace: queue verification %s: %w", locked.ID, err)
			}
			applied = true
			return nil
		}

		// Provider-run row whose provider grace passed unread: reproject into
		// active + unverified (keeping access and open failure notices) and
		// ensure verification is queued.
		by := subscriptionlog.By(ctx, "dunning_stale")
		out, err := s.ReprojectAndSync(ctx, txdb, locked.ID, now, ReprojectOptions{Attribution: &by})
		if err != nil {
			return fmt.Errorf("ask provider past grace: reproject %s: %w", locked.ID, err)
		}
		target := locked
		if out.After != nil {
			target = out.After
		}
		if !out.Derived.UnverifiedRisk {
			if _, err := subscriptionlog.QueueVerification(ctx, txdb.Gen(ctx), target.MerchantID, target.ID, target.PspID, now); err != nil {
				return fmt.Errorf("ask provider past grace: queue verification %s: %w", target.ID, err)
			}
		}
		applied = true
		return nil
	})
	if errors.Is(err, ErrSubscriptionMoved) {
		return false, nil
	}
	return applied, err
}

// AskProviderOverdueRenewal moves an active provider-billed row still on the
// period that ended at periodEnd: only a renewal advances it, and a payment
// recorded since is none. Reports whether it moved.
func (s *SubscriptionLifecycleService) AskProviderOverdueRenewal(ctx context.Context, d *db.DB, id uuid.UUID, periodEnd time.Time) (bool, error) {
	now := s.now()
	applied := false
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		repo := NewSubscriptionRepo(txdb, s.Clock())
		observed, err := repo.GetByID(ctx, id)
		if err != nil {
			return fmt.Errorf("ask provider overdue renewal: load %s: %w", id, err)
		}
		if observed.CustomerID != uuid.Nil {
			if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
				MerchantID: observed.MerchantID,
				ID:         observed.CustomerID,
			}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("ask provider overdue renewal: lock customer %s: %w", observed.CustomerID, err)
			}
		}
		locked, err := repo.GetByIDForUpdate(ctx, id)
		if err != nil {
			return fmt.Errorf("ask provider overdue renewal: lock %s: %w", id, err)
		}
		if locked.Status != models.StatusActive || locked.CancelAtPeriodEnd || locked.CollectionPolicy == models.CollectionPolicyEngine || !samePeriodEnd(&periodEnd, locked.CurrentPeriodEndsAt) {
			return nil
		}
		by := subscriptionlog.By(ctx, "renewal_overdue")
		out, err := s.ReprojectAndSync(ctx, txdb, locked.ID, now, ReprojectOptions{Attribution: &by})
		if err != nil {
			return fmt.Errorf("ask provider overdue renewal: reproject %s: %w", locked.ID, err)
		}
		target := locked
		if out.After != nil {
			target = out.After
		}
		if target.Status == models.StatusActive && !target.CancelAtPeriodEnd && samePeriodEnd(&periodEnd, target.CurrentPeriodEndsAt) {
			if _, err := subscriptionlog.QueueVerification(ctx, txdb.Gen(ctx), target.MerchantID, target.ID, target.PspID, now); err != nil {
				return fmt.Errorf("ask provider overdue renewal: queue verification %s: %w", target.ID, err)
			}
			applied = true
		} else if out.Changed {
			applied = true
		}
		return nil
	})
	if errors.Is(err, ErrSubscriptionMoved) {
		return false, nil
	}
	return applied, err
}
