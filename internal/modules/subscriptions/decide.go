package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
)

// Premise is what a caller decided on, re-checked on the locked row.
type Premise func(ctx context.Context, d *db.DB, sub *models.Subscription) (bool, error)

// Decision is what Decide does with a row: the effects it carries out, or
// the stale-record hold that leaves it as it is.
type Decision struct {
	// Applies: the row changes or effects run.
	Applies bool
	Effects []lifecycle.Effect
	// Held is why an end waits for a read of its provider.
	Held TerminalHold
}

// decide applies ev to sub (locked, or a copy a preview reads) while premise
// holds, and says what Decide carries out.
func decide(ctx context.Context, d *db.DB, sub *models.Subscription, ev lifecycle.Event, premise Premise, now time.Time) (Decision, error) {
	was := *sub
	if ok, err := premise(ctx, d, sub); err != nil || !ok {
		return Decision{}, err
	}
	effects, err := Transition(sub, ev, now)
	if err != nil {
		return Decision{}, fmt.Errorf("decide %s on %s: %w", lifecycle.Name(ev), sub.ID, err)
	}
	// An end its PSP's record does not reach waits, the row as it is,
	// until a read of the provider (the catch-up) brings the record up to
	// the decision; the next pass decides on it.
	if sub.Status == models.StatusCanceled && was.Status != models.StatusCanceled && inferredEnd(sub) {
		hold, err := StaleRecord(ctx, d.Gen(ctx), &was, now)
		if err != nil || hold.Reason != "" {
			return Decision{Held: hold}, err
		}
	}
	if !sub.LifecycleChanged() && len(effects) == 0 {
		return Decision{}, nil
	}
	return Decision{Applies: true, Effects: effects}, nil
}

// Decide applies one lifecycle event to a subscription under its row lock,
// only while premise holds on the locked row, and carries out the effects in
// the same transaction under opts. A row whose premise no longer holds, or
// that moved, is left alone and reports false: the next pass decides again.
func (s *SubscriptionLifecycleService) Decide(ctx context.Context, d *db.DB, id uuid.UUID, ev lifecycle.Event, opts EffectOptions, premise Premise) (bool, error) {
	now := s.now()
	applied := false
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		repo := NewSubscriptionRepo(txdb)
		sub, err := repo.GetByIDForUpdate(ctx, id)
		if err != nil {
			return fmt.Errorf("decide %s: lock %s: %w", lifecycle.Name(ev), id, err)
		}
		decision, err := decide(ctx, txdb, sub, ev, premise, now)
		if err != nil || !decision.Applies {
			return err
		}
		if _, err = s.ApplyEffects(ctx, txdb, sub, decision.Effects, now, opts); err != nil {
			return err
		}
		if err := repo.UpdateAt(ctx, sub, now); err != nil {
			return err
		}
		applied = true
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

// Preview is what Decide would do with a subscription at now, read without
// its lock and written nowhere: the decision, the row it would leave and the
// notices it would queue. An end the record holds, at the decision or at its
// effects, is Held.
type Preview struct {
	Decision
	After   models.Subscription
	Notices []*models.NotificationEvent
}

// PreviewDecide is Decide's decision on sub at now under opts, carried no
// further than the effects it would run. Writes are assumed to be on.
func (s *SubscriptionLifecycleService) PreviewDecide(ctx context.Context, d *db.DB, sub *models.Subscription, ev lifecycle.Event, opts EffectOptions, premise Premise, now time.Time) (Preview, error) {
	after := *sub
	decision, err := decide(ctx, d, &after, ev, premise, now)
	out := Preview{Decision: decision, After: after}
	if err != nil || !decision.Applies {
		return out, err
	}
	var granted *lifecycle.GrantPeriod
	for _, effect := range decision.Effects {
		switch e := effect.(type) {
		case lifecycle.EndAccess, lifecycle.QueueProviderCancel:
			if inferredEnd(&after) && out.Held.Reason == "" {
				hold, err := StaleRecord(ctx, d.Gen(ctx), &after, now)
				if err != nil {
					return out, err
				}
				out.Held = hold
			}
		case lifecycle.GrantPeriod:
			granted = &e
		case lifecycle.Notify:
			out.Notices = append(out.Notices, NoticeOf(&after, e.Kind, granted, opts, now))
		}
	}
	if out.Held.Reason != "" {
		out.Applies, out.Effects, out.Notices = false, nil, nil
	}
	return out, nil
}
