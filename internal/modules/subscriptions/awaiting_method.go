package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// DueEnd is an end the due pass decides on a subscription whose wait is over.
type DueEnd int

const (
	// EndAwaitingMethod: the wait for a new card outlived its dunning window.
	EndAwaitingMethod DueEnd = iota + 1
	// EndAdviceDeferred: the network's advice deferred every retry past the
	// next renewal.
	EndAdviceDeferred
	// EndHeldOutcome: a terminal outcome waited for a control to lift.
	EndHeldOutcome
	// EndPolicySpent: a retry came due on a case whose charged declines
	// already spend the merchant's current, lowered policy; it ends then,
	// uncharged.
	EndPolicySpent
)

// waitEnded reports locked's case waiting for wait with its end come.
func waitEnded(ctx context.Context, d *db.DB, locked *models.Subscription, wait collection.Wait, now time.Time) (bool, error) {
	c, ok, err := LockCase(ctx, d, locked)
	return err == nil && ok && c.Wait == wait && c.EndsAt != nil && !c.EndsAt.After(now), err
}

// holds re-checks e's premise on the locked subscription row and returns the
// optional cancel attribution reason (e.g. CancelIssuerDeferred).
func (e DueEnd) holds(ctx context.Context, d *db.DB, locked *models.Subscription, now time.Time) (bool, string, error) {
	if locked.Status != models.StatusPastDue || locked.CancelAtPeriodEnd {
		return false, "", nil
	}
	switch e {
	case EndAwaitingMethod:
		ok, err := waitEnded(ctx, d, locked, collection.WaitPaymentMethod, now)
		return ok, "", err
	case EndAdviceDeferred:
		ok, err := waitEnded(ctx, d, locked, collection.WaitAdvice, now)
		if err != nil || !ok {
			return false, "", err
		}
		return true, CancelIssuerDeferred, nil
	case EndHeldOutcome:
		if locked.CollectionPolicy == models.CollectionPolicyNMISchedule {
			c, err := controls.Load(ctx, d.Gen(ctx), locked.MerchantID)
			if err != nil || !c.DestructiveArmed {
				return false, "", err
			}
		}
		ok, err := waitEnded(ctx, d, locked, collection.WaitHeld, now)
		return ok, "", err
	case EndPolicySpent:
		c, ok, err := LockCase(ctx, d, locked)
		if err != nil || !ok || c.NextAttemptAt == nil || c.NextAttemptAt.After(now) {
			return false, "", err
		}
		policy, err := DunningPolicy(ctx, d)
		if err != nil {
			return false, "", err
		}
		spent, err := c.Spent(policy)
		return spent, "", err
	}
	return false, "", nil
}

// ApplyDueEnd applies e to subID in one atomic transaction (subscription row
// lock, premise re-check, stale-record guard, lifecycle transition,
// product_access recomputation, and enqueuing any follow-up external
// provider_cancel in billing.actions). A held NMI terminal outcome is
// reprojected once its merchant arms destructive writes.
func (s *SubscriptionLifecycleService) ApplyDueEnd(ctx context.Context, d *db.DB, subID uuid.UUID, e DueEnd) (bool, error) {
	now := s.now()
	applied := false
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		repo := NewSubscriptionRepo(txdb, s.Clock())
		observed, err := repo.GetByID(ctx, subID)
		if err != nil {
			return fmt.Errorf("apply due end: load %s: %w", subID, err)
		}
		if observed.CustomerID != uuid.Nil {
			if _, err := txdb.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{
				MerchantID: observed.MerchantID,
				ID:         observed.CustomerID,
			}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("apply due end: lock customer %s: %w", observed.CustomerID, err)
			}
		}
		locked, err := repo.GetByIDForUpdate(ctx, subID)
		if err != nil {
			return fmt.Errorf("apply due end: lock %s: %w", subID, err)
		}
		ok, cancelReason, err := e.holds(ctx, txdb, locked, now)
		if err != nil || !ok {
			return err
		}
		if e == EndHeldOutcome && locked.CollectionPolicy == models.CollectionPolicyNMISchedule {
			out, err := s.ReprojectAndSync(ctx, txdb, locked.ID, now, ReprojectOptions{})
			applied = out.Changed
			return err
		}
		// An end its PSP's record does not reach waits, the row as it is,
		// until a read of the provider brings the record up to the decision.
		hold, err := StaleRecord(ctx, txdb.Gen(ctx), locked, now)
		if err != nil || hold.Reason != "" {
			return err
		}
		q := txdb.Gen(ctx)
		by := subscriptionlog.By(ctx, "dunning_exhausted")
		by.CancelReason = cancelReason
		factAt, err := monotonicFactTime(ctx, q, locked.MerchantID, locked.ID, now, subscriptionlog.FactCancelRequested)
		if err != nil {
			return fmt.Errorf("apply due end: order cancel fact %s: %w", locked.ID, err)
		}
		er := string(models.EndReasonDunningExhausted)
		imm := false
		payload := map[string]any{
			"reason":      er,
			"immediate":   imm,
			"canceled_at": now.UTC(),
			"ended_at":    now.UTC(),
		}
		if cancelReason != "" {
			payload["cancel_reason"] = cancelReason
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:     locked.MerchantID,
			SubscriptionID: locked.ID,
			FactType:       subscriptionlog.FactCancelRequested,
			EffectiveAt:    factAt,
			ObservedAt:     now.UTC(),
			DedupeKey:      "due_end:" + uuidutil.NewV7().String(),
			Source:         subscriptionlog.NormalizeFactSource(by.Origin, "system"),
			Actor:          by.Actor,
			Executor:       by.Executor,
			OperationID:    by.OperationID,
			EndReason:      &er,
			Immediate:      &imm,
			Reason:         cancelReason,
			Payload:        payload,
		}); err != nil {
			return fmt.Errorf("apply due end: append cancel fact %s: %w", locked.ID, err)
		}
		out, err := s.ReprojectAndSync(ctx, txdb, locked.ID, maxTime(now, factAt), ReprojectOptions{Attribution: &by})
		if err != nil {
			return fmt.Errorf("apply due end: reproject %s: %w", locked.ID, err)
		}
		applied = out.Changed
		return nil
	})
	if errors.Is(err, ErrSubscriptionMoved) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return applied, nil
}

// heldSubject is a held outcome's item on the hold of its control.
func heldSubject(id uuid.UUID) string { return "subscription:" + id.String() }

// heldByArming is the merchant's destructive arming when it is disarmed: the
// control a terminal outcome its gate refused waits on.
func heldByArming(ctx context.Context, d *db.DB, merchantID uuid.UUID) string {
	if c, err := controls.Load(ctx, d.Gen(ctx), merchantID); err == nil && !c.DestructiveArmed {
		return incidents.ControlDisarmed
	}
	return ""
}

// raiseTerminalHeld records a terminal outcome a hold refused as an item of
// the merchant's held endings, on d, the caller's transaction.
func (s *SubscriptionLifecycleService) raiseTerminalHeld(ctx context.Context, d *db.DB, sub *models.Subscription, held TerminalHold, action string, extra map[string]any, now time.Time) error {
	facts := map[string]any{"subscription_id": sub.ID, "collection_policy": sub.CollectionPolicy, "status": sub.Status, "refusal": held.Reason, "remedy": held.Remedy}
	maps.Copy(facts, extra)
	evidence, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, d.Gen(ctx), incidents.Incident{Merchant: sub.MerchantID, Type: incidents.RenewalStalled, Subject: TerminalHeld,
		Action: action, Evidence: evidence}, incidents.Item{Key: sub.ID.String(), Body: evidence})
	if err != nil {
		return fmt.Errorf("record held terminal outcome for %s: %w", sub.ID, err)
	}
	return nil
}
