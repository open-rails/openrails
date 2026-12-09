package reconcile

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// Verified local endings do not wait on writes=readonly or
// destructive_armed=false; external provider stops are enqueued separately in
// billing.actions and gated there. A cancel whose PSP record does not yet
// reach the subscription is held by StaleRecord and parks a live row
// `unverified`, access kept, until a fresh provider read catches up.

// cancelHeld is ApplyDecision's brake on one cancel.
func cancelHeld(ctx context.Context, database *db.DB, sub *models.Subscription, d Decision, now time.Time) (bool, error) {
	// A cancel its PSP's record does not reach is read first.
	hold, err := subscriptions.StaleRecord(ctx, database.Gen(ctx), sub, now)
	if err != nil {
		return false, err
	}
	if hold.Reason != "" {
		database.Log.Log(ctx, heldLevel(sub.MerchantID, "convergence", hold.Reason), "convergence cancel held; the subscription keeps its access", "subscription_id", sub.ID, "rail", sub.Rail, "reason", d.Reason, "held_by", hold.Reason)
		return true, nil
	}
	heldNoted.Clear(heldNote{sub.MerchantID, "convergence"})
	return false, nil
}

// heldNoted is the hold each merchant's cancels last warned of: cancels held
// alike warn once, then are debug until one is not held.
var heldNoted logx.States

type heldNote struct {
	merchant uuid.UUID
	gate     string
}

func heldLevel(merchant uuid.UUID, gate, by string) slog.Level {
	if heldNoted.Changed(heldNote{merchant, gate}, by) {
		return slog.LevelWarn
	}
	return slog.LevelDebug
}
