package intents

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// TypePriceMigrationRelease releases a Stripe subscription schedule planted
// by a price migration when that migration is canceled.
const TypePriceMigrationRelease = "price_migration_release"

// releaseScheduleKey stores the Stripe schedule id durably in result_evidence
// before the release POST is sent, so Verify can inspect that exact schedule.
const releaseScheduleKey = "schedule_id"

// pushInFlightWait is how long a release waits while its paired
// price_migration_push is still in flight.
const pushInFlightWait = 5 * time.Second

// PriceMigrationReleasePayload is the stored payload; the subscription is the
// intent's.
type PriceMigrationReleasePayload struct {
	PriceMigrationID uuid.UUID `json:"price_migration_id"`
}

func (PriceMigrationPushes) QueueRelease(ctx context.Context, d *db.DB, migration uuid.UUID, sub *models.Subscription, target uuid.UUID, at time.Time) error {
	_, err := NewStore(d).Enqueue(ctx, EnqueueParams{
		MerchantID: sub.MerchantID, Provider: string(sub.Rail), IntentType: TypePriceMigrationRelease,
		SubscriptionID: &sub.ID, PriceID: &target, PspID: sub.PspID,
		Payload:        PriceMigrationReleasePayload{PriceMigrationID: migration},
		IdempotencyKey: TypePriceMigrationRelease + ":" + migration.String() + ":" + sub.ID.String(),
		NextAttemptAt:  at, Origin: OriginAdmin, OriginReason: "price migration cancel",
	})
	return err
}

// PriceMigrationReleaseHandler releases a canceled price migration's planted
// Stripe subscription schedule and verifies uncertain outcomes via reads.
type PriceMigrationReleaseHandler struct {
	DB         *db.DB
	Migrations *subscriptions.PriceMigrationService
	Clock      clockwork.Clock
	Policy     BackoffPolicy
}

func NewPriceMigrationReleaseHandler(d *db.DB, migrations *subscriptions.PriceMigrationService, clock clockwork.Clock) *PriceMigrationReleaseHandler {
	return &PriceMigrationReleaseHandler{DB: d, Migrations: migrations, Clock: clock, Policy: DefaultBackoff}
}

func (h *PriceMigrationReleaseHandler) Type() string { return TypePriceMigrationRelease }
func (h *PriceMigrationReleaseHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func (h *PriceMigrationReleaseHandler) move(intent gen.BillingProviderIntent) (uuid.UUID, uuid.UUID, error) {
	var p PriceMigrationReleasePayload
	if err := json.Unmarshal(intent.Payload, &p); err != nil || p.PriceMigrationID == uuid.Nil || intent.SubscriptionID == nil {
		return uuid.Nil, uuid.Nil, errors.New("price migration release names no move")
	}
	return p.PriceMigrationID, *intent.SubscriptionID, nil
}

// CheckRelevance: a missing or uncanceled migration, or a subscription without
// a Stripe schedule, needs no release. If the paired price_migration_push is
// still in flight, the release waits so it never races ahead of it.
func (h *PriceMigrationReleaseHandler) CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error) {
	migration, subscription, err := h.move(intent)
	if err != nil {
		return SupersededBy(err.Error()), nil
	}
	if h.Migrations != nil {
		reason, err := h.Migrations.ReleaseSuperseded(ctx, migration, subscription)
		if err != nil {
			return Relevance{}, err
		}
		if reason != "" {
			return SupersededBy(reason), nil
		}
	}
	if h.DB != nil {
		pushKey := TypePriceMigrationPush + ":" + migration.String() + ":" + subscription.String()
		push, err := NewStore(h.DB).GetByIdempotencyKey(ctx, pushKey)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Relevance{}, err
		}
		if err == nil && push.Status == StatusInFlight {
			return WaitUntil("waiting for in-flight price migration push to finish", timeutil.FirstClock(h.Clock).Now().Add(pushInFlightWait)), nil
		}
	}
	return StillRelevant(), nil
}

func (h *PriceMigrationReleaseHandler) Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	if h.Migrations == nil {
		return Parked("price migrations are not wired")
	}
	migration, subscription, err := h.move(intent)
	if err != nil {
		return Terminal(err.Error())
	}
	var beforeRelease func(ctx context.Context, scheduleID string) error
	if h.DB != nil {
		beforeRelease = func(ctx context.Context, scheduleID string) error {
			_, err := NewStore(h.DB).RecordProgressIfAbsent(ctx, intent.ID, releaseScheduleKey, scheduleID)
			return err
		}
	}
	release, err := h.Migrations.ReleaseMove(ctx, migration, subscription, intent.IdempotencyKey, beforeRelease)
	switch {
	case err != nil:
		switch {
		case errors.Is(err, rails.ErrProviderReadOnly):
			return Parked("stripe provider writes blocked (readonly write posture)")
		case errors.Is(err, providerposture.ErrDisarmed):
			return UnprovenBeforeEffect(intent, "stripe schedule release held by sandbox posture gate: "+err.Error())
		case isPSPHeld(err):
			return ParkedOn("stripe schedule release held by PSP credentials: "+err.Error(), err)
		case release.Sent:
			evidence := map[string]any{}
			if release.ScheduleID != "" {
				evidence[releaseScheduleKey] = release.ScheduleID
			}
			return AmbiguousWithEvidence("stripe schedule release outcome unknown: "+err.Error(), evidence)
		default:
			return Retryable(err.Error())
		}
	case release.Superseded != "":
		return Terminal(release.Superseded)
	case release.Parked != "":
		return Parked(release.Parked)
	}
	return Succeeded(releaseEvidence(release))
}

// Verify resolves an ambiguous release using provider reads only: released,
// canceled, completed, or detached from the subscription counts as succeeded;
// still active and attached means the release did not apply and may be retried.
func (h *PriceMigrationReleaseHandler) Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	if h.Migrations == nil {
		return Ambiguous("price migrations are not wired; cannot verify")
	}
	migration, subscription, err := h.move(intent)
	if err != nil {
		return Terminal(err.Error())
	}
	knownScheduleID := EvidenceString(intent, releaseScheduleKey)
	res, err := h.Migrations.VerifyReleaseMove(ctx, migration, subscription, knownScheduleID)
	switch {
	case err != nil:
		return Ambiguous("stripe schedule release verify failed: " + err.Error())
	case res.Parked != "":
		return Ambiguous(res.Parked)
	case res.StillActive:
		return Retryable("stripe subscription schedule still active; release verified not applied")
	}
	return Succeeded(releaseEvidence(res))
}

func isPSPHeld(err error) bool {
	_, ok := psphold.As(err)
	return ok
}

func releaseEvidence(r subscriptions.MoveRelease) map[string]any {
	out := map[string]any{"resolution": r.Resolution}
	if r.ScheduleID != "" {
		out[releaseScheduleKey] = r.ScheduleID
	}
	if r.Status != "" {
		out["status"] = r.Status
	}
	return out
}
