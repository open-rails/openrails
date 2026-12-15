package intents

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// TypePriceMigrationPush carries one subscriber's price migration move to
// its provider: a Stripe subscription schedule, or an NMI schedule's amount.
const TypePriceMigrationPush = "price_migration_push"

// pushSentKey marks a push that may have reached its provider: NMI may bill
// the new amount though the subscription was not moved yet.
const pushSentKey = "push_sent_at"

// scheduleTaggedKey marks a Stripe push whose schedule carries its move's
// key: a cancel releases only such a schedule and lists any other.
const scheduleTaggedKey = "schedule_tagged"

// PriceMigrationPushPayload is the stored payload; the subscription is the
// intent's.
type PriceMigrationPushPayload struct {
	PriceMigrationID uuid.UUID `json:"price_migration_id"`
}

// PriceMigrationPushes records a move's push in the caller's transaction
// (subscriptions.MigrationPushes), once per migration and subscriber.
type PriceMigrationPushes struct{}

func (PriceMigrationPushes) QueuePush(ctx context.Context, d *db.DB, migration uuid.UUID, sub *models.Subscription, target uuid.UUID, at time.Time) error {
	_, err := NewStore(d).Enqueue(ctx, EnqueueParams{
		MerchantID: sub.MerchantID, Provider: string(sub.Rail), IntentType: TypePriceMigrationPush,
		SubscriptionID: &sub.ID, PriceID: &target, PspID: sub.PspID,
		Payload:        PriceMigrationPushPayload{PriceMigrationID: migration},
		IdempotencyKey: TypePriceMigrationPush + ":" + migration.String() + ":" + sub.ID.String(),
		NextAttemptAt:  at, Origin: OriginAdmin, OriginReason: "price migration",
	})
	return err
}

// PriceMigrationPushHandler runs a move's push until it lands. A push is
// idempotent at the provider, so a failed one is retried on the backoff; one
// the provider cannot take blocks the move.
type PriceMigrationPushHandler struct {
	DB         *db.DB
	Migrations *subscriptions.PriceMigrationService
	Policy     BackoffPolicy
}

func NewPriceMigrationPushHandler(d *db.DB, migrations *subscriptions.PriceMigrationService) *PriceMigrationPushHandler {
	return &PriceMigrationPushHandler{DB: d, Migrations: migrations, Policy: DefaultBackoff}
}

func (h *PriceMigrationPushHandler) Type() string { return TypePriceMigrationPush }
func (h *PriceMigrationPushHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

// PrunePolicy keeps a succeeded push's evidence: a cancel reads its
// schedule_tagged.
func (h *PriceMigrationPushHandler) PrunePolicy() (bool, bool) { return false, true }

func (h *PriceMigrationPushHandler) move(intent gen.BillingAction) (uuid.UUID, uuid.UUID, error) {
	var p PriceMigrationPushPayload
	if err := json.Unmarshal(intent.Payload, &p); err != nil || p.PriceMigrationID == uuid.Nil || intent.SubscriptionID == nil {
		return uuid.Nil, uuid.Nil, errors.New("price migration push names no move")
	}
	return p.PriceMigrationID, *intent.SubscriptionID, nil
}

// CheckRelevance: a canceled migration, or a subscriber gone from its
// prices, needs no push.
func (h *PriceMigrationPushHandler) CheckRelevance(ctx context.Context, intent gen.BillingAction) (Relevance, error) {
	migration, subscription, err := h.move(intent)
	if err != nil {
		return SupersededBy(err.Error()), nil
	}
	if h.Migrations == nil {
		return StillRelevant(), nil
	}
	reason, err := h.Migrations.PushSuperseded(ctx, migration, subscription)
	if err != nil {
		return Relevance{}, err
	}
	if reason != "" {
		return SupersededBy(reason), nil
	}
	return StillRelevant(), nil
}

func (h *PriceMigrationPushHandler) Execute(ctx context.Context, intent gen.BillingAction) Outcome {
	if h.Migrations == nil {
		return Parked("price migrations are not wired")
	}
	migration, subscription, err := h.move(intent)
	if err != nil {
		return Terminal(err.Error())
	}
	if intent.Rail == string(models.RailNMI) {
		owner, err := h.scheduleOwner(ctx, intent.ID, subscription)
		if err != nil {
			return Retryable("check the schedule's other writers: " + err.Error())
		}
		if owner != "" {
			return Parked("the NMI schedule waits for " + owner)
		}
	}
	tags := intent.Rail == string(models.RailStripe)
	push, err := h.Migrations.PushMove(ctx, migration, subscription, func(ctx context.Context, d *db.DB, at time.Time) error {
		store := NewStore(d)
		if _, err := store.RecordProgressIfAbsent(ctx, intent.ID, pushSentKey, at.UTC().Format(time.RFC3339Nano)); err != nil || !tags {
			return err
		}
		_, err := store.RecordProgressIfAbsent(ctx, intent.ID, scheduleTaggedKey, true)
		return err
	})
	switch {
	case err != nil:
		return Retryable(err.Error())
	case push.Superseded != "":
		// Lost the race with CheckRelevance: nothing was sent.
		return Terminal(push.Superseded)
	case push.AwaitingNotice:
		return Parked("the move is waiting for its customer notice")
	case !push.Until.IsZero():
		return Deferred("the move is pushed in the subscription's last period before it", push.Until)
	case push.Blocked != "":
		return Terminal(push.Blocked)
	}
	evidence := map[string]any{"resolution": push.Resolution}
	if tags {
		evidence[scheduleTaggedKey] = true
	}
	return Succeeded(evidence)
}

// scheduleOwner is what else writes the subscription's NMI schedule now: a
// live tier change, an accepted renewal or an earlier push, which run first. It
// is read under the subscription lock their admissions take; while push is
// claimed they refuse (SubscriptionSchedulePushInFlight), so none interleave.
func (h *PriceMigrationPushHandler) scheduleOwner(ctx context.Context, push, subscription uuid.UUID) (string, error) {
	owner := ""
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, subscription)
		if err != nil {
			return err
		}
		if _, err := d.Gen(ctx).GetLiveTierChangeAction(ctx, gen.GetLiveTierChangeActionParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID}); err == nil {
			owner = "its tier change"
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if pushing, err := d.Gen(ctx).SubscriptionSchedulePushInFlight(ctx, gen.SubscriptionSchedulePushInFlightParams{MerchantID: sub.MerchantID, SubscriptionID: sub.ID, BeforeID: push}); err != nil {
			return err
		} else if pushing {
			owner = "an earlier price migration push"
			return nil
		}
		if err := subscriptions.RefuseOwnedRebillTerms(ctx, d, sub); errors.Is(err, subscriptions.ErrRebillTermsCommitted) {
			owner = "its accepted renewal"
		} else if err != nil {
			return err
		}
		return nil
	})
	return owner, err
}

// Verify: Execute never answers ambiguous; a push is retried.
func (h *PriceMigrationPushHandler) Verify(context.Context, gen.BillingAction) Outcome {
	return Retryable("a price migration push is retried, never verified")
}
