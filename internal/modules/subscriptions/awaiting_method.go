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
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/modules/collection"
)

// DueEnd is an end the due pass decides on a subscription whose wait is over.
type DueEnd int

const (
	// EndAwaitingMethod: the wait for a new card outlived its dunning window.
	EndAwaitingMethod DueEnd = iota + 1
	// EndAdviceDeferred: the network's advice deferred every retry past the
	// next renewal.
	EndAdviceDeferred
	// EndHeldOutcome: an engine case's terminal outcome waited for the
	// merchant's destructive arming.
	EndHeldOutcome
	// EndPolicySpent: a retry came due on a case whose charged declines
	// already spend the merchant's current, lowered policy; it ends then,
	// uncharged.
	EndPolicySpent
	// EndPeriodElapsed: a dunned engine renewal's retry came due after its
	// period can no longer be collected; the case ends then, uncharged.
	EndPeriodElapsed
)

// waitEnded reports locked's case waiting for wait with its end come.
func waitEnded(ctx context.Context, d *db.DB, locked *models.Subscription, wait collection.Wait, now time.Time) (bool, error) {
	c, ok, err := LockCase(ctx, d, locked)
	return err == nil && ok && c.Wait == wait && c.EndsAt != nil && !c.EndsAt.After(now), err
}

// decision is the end's lifecycle event at now, its effects' options and the
// premise it re-checks on the locked row.
func (e DueEnd) decision(now time.Time) (lifecycle.Event, EffectOptions, Premise) {
	ev, opts := lifecycle.DunningExhausted{At: now}, EffectOptions{EndedReason: SubscriptionEndReasonExpired}
	switch e {
	case EndAwaitingMethod:
		return ev, opts, func(ctx context.Context, d *db.DB, locked *models.Subscription) (bool, error) {
			if locked.Status != models.StatusAwaitingMethod {
				return false, nil
			}
			return waitEnded(ctx, d, locked, collection.WaitPaymentMethod, now)
		}
	case EndAdviceDeferred:
		return ev, opts, func(ctx context.Context, d *db.DB, locked *models.Subscription) (bool, error) {
			if ended, err := waitEnded(ctx, d, locked, collection.WaitAdvice, now); err != nil || !ended || locked.Status != models.StatusPastDue {
				return false, err
			}
			locked.SetCancelReason(CancelIssuerDeferred)
			return true, nil
		}
	case EndHeldOutcome:
		return ev, opts, func(ctx context.Context, d *db.DB, locked *models.Subscription) (bool, error) {
			if locked.CollectionPolicy != models.CollectionPolicyEngine || locked.Status != models.StatusPastDue {
				return false, nil
			}
			return waitEnded(ctx, d, locked, collection.WaitHeld, now)
		}
	case EndPolicySpent:
		return ev, opts, func(ctx context.Context, d *db.DB, locked *models.Subscription) (bool, error) {
			c, ok, err := LockCase(ctx, d, locked)
			if err != nil || !ok || locked.Status != models.StatusPastDue || c.NextAttemptAt == nil || c.NextAttemptAt.After(now) {
				return false, err
			}
			policy, err := DunningPolicy(ctx, d)
			if err != nil {
				return false, err
			}
			return c.Spent(policy)
		}
	case EndPeriodElapsed:
		return ev, opts, func(ctx context.Context, d *db.DB, locked *models.Subscription) (bool, error) {
			if locked.CollectionPolicy != models.CollectionPolicyEngine || locked.Status != models.StatusPastDue {
				return false, nil
			}
			c, ok, err := LockCase(ctx, d, locked)
			if err != nil || !ok || c.NextAttemptAt == nil || c.NextAttemptAt.After(now) {
				return false, err
			}
			return EngineRenewalElapsed(locked.Status, c, now)
		}
	}
	return ev, opts, func(context.Context, *db.DB, *models.Subscription) (bool, error) { return false, nil }
}

// heldAction is the finding's recommended action when blocked refuses the end.
func (e DueEnd) heldAction(sub *models.Subscription, blocked string) string {
	switch e {
	case EndAwaitingMethod:
		return fmt.Sprintf("subscription %s waited for a new payment method past its dunning window but ending it was refused (%s); it keeps access. %s", sub.ID, blocked, SwitchRemedy)
	case EndAdviceDeferred:
		return fmt.Sprintf("the issuer deferred every retry of subscription %s past its next renewal, but ending it there was refused (%s); it keeps access. %s", sub.ID, blocked, SwitchRemedy)
	case EndPeriodElapsed:
		return fmt.Sprintf("the retry of subscription %s came due after its period could be collected, but ending it was refused (%s); it keeps access. %s", sub.ID, blocked, SwitchRemedy)
	}
	return fmt.Sprintf("subscription %s reached a held terminal outcome but ending it was refused (%s); it keeps access. %s", sub.ID, blocked, SwitchRemedy)
}

// EndDue applies the end e to sub. One blocked keeps waiting, access intact:
// as an item of the hold of its control (heldBy, the merchant's writes or
// destructive arming, incidents.Control*), whose lifting runs the due pass
// again, else under a standing incident of its own.
func (s *SubscriptionLifecycleService) EndDue(ctx context.Context, d *db.DB, sub *models.Subscription, e DueEnd, heldBy, blocked string) (bool, error) {
	now := s.now()
	if heldBy != "" {
		return false, holds.RaiseItem(ctx, d.Gen(ctx), holds.Control(sub.MerchantID, heldBy, blocked), heldSubject(sub.ID),
			map[string]any{"subscription_id": sub.ID, "status": sub.Status, "refusal": blocked})
	}
	if blocked != "" {
		held := TerminalHold{Reason: blocked, Remedy: SwitchRemedy}
		return false, s.raiseTerminalHeld(ctx, d, sub, held, e.heldAction(sub, blocked), nil, now)
	}
	ev, opts, premise := e.decision(now)
	return s.Decide(ctx, d, sub.ID, ev, opts, premise)
}

// CheckDueEndRelevance re-checks e's premise and stale-record guard on the
// locked subscription row at now without mutating it.
func (s *SubscriptionLifecycleService) CheckDueEndRelevance(ctx context.Context, d *db.DB, subID uuid.UUID, e DueEnd, now time.Time) (applicable bool, staleHold TerminalHold, err error) {
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		sub, err := NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, subID)
		if err != nil {
			if db.IsNotFound(err) {
				applicable = false
				return nil
			}
			return err
		}
		ev, _, premise := e.decision(now)
		dec, err := decide(ctx, txdb, sub, ev, premise, now)
		if err != nil {
			return err
		}
		if dec.Held.Reason != "" {
			applicable = true
			staleHold = dec.Held
			return nil
		}
		if !dec.Applies {
			applicable = false
			return nil
		}
		if err := checkRecordKnown(ctx, txdb, sub, now); err != nil {
			if errors.Is(err, ErrRecordStale) {
				hold, herr := StaleRecord(ctx, txdb.Gen(ctx), sub, now)
				if herr != nil {
					return herr
				}
				applicable = true
				staleHold = hold
				if staleHold.Reason == "" {
					staleHold.Reason = err.Error()
				}
				return nil
			}
			return err
		}
		applicable = true
		return nil
	})
	return applicable, staleHold, err
}

// ApplyDueEnd applies e to subID unconditionally (control gates are enforced by
// the action runner before calling this).
func (s *SubscriptionLifecycleService) ApplyDueEnd(ctx context.Context, d *db.DB, subID uuid.UUID, e DueEnd) (bool, error) {
	now := s.now()
	ev, opts, premise := e.decision(now)
	return s.Decide(ctx, d, subID, ev, opts, premise)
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
