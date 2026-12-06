package reconcile

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// Every convergence cancel ends access, so every one passes this brake inside
// ApplyDecision, whatever the rail or caller. A pull-plane pass (the
// Verifier's) decides its rows first and declares its planned cancels
// once: the destructive switch and enforce arming, then the cancel budget
// against the PSP's live book, all or nothing; a cancel it did not plan (a
// re-decision after a concurrent write) is held. Any other caller is a pass of
// one, held by the destructive switch; one cancel is always within budget. The
// switch is read again for every cancel, so turning it off stops a running
// pass. A held cancel parks
// a live row `unverified`, access kept, for the next read once the gate
// allows it.

type cancelPassKey struct{}

type cancelPass struct {
	held   bool
	reason string
}

// GateCancelPass evaluates one pull-plane pass's planned cancels for a PSP and
// returns the context its decisions apply under: within the pass's budget and
// the merchant's hour (AdmitCancels). An overrun raises the cancellation-cap
// finding. ctx must be merchant-scoped.
func GateCancelPass(ctx context.Context, database *db.DB, mid billing.MerchantID, provider Provider, pspID uuid.UUID, planned int) context.Context {
	pass := cancelPass{held: true, reason: "the pass planned no cancellation"}
	if planned > 0 {
		pass = evaluateCancelPass(ctx, database, mid, provider, pspID, planned)
	}
	return context.WithValue(ctx, cancelPassKey{}, pass)
}

// CancelsHeld reports whether the pass bound to ctx holds its cancels.
func CancelsHeld(ctx context.Context) bool {
	pass, ok := ctx.Value(cancelPassKey{}).(cancelPass)
	return ok && pass.held
}

func evaluateCancelPass(ctx context.Context, database *db.DB, mid billing.MerchantID, provider Provider, pspID uuid.UUID, planned int) cancelPass {
	if v := destructive.New(database).Check(ctx, mid.UUID()); !v.Allowed || !v.EnforceArmed {
		return cancelPass{held: true, reason: v.Reason}
	}
	q := database.Gen(ctx)
	live, err := q.CountLiveLinkedSubscriptionsForPSP(ctx, gen.CountLiveLinkedSubscriptionsForPSPParams{MerchantID: mid.UUID(), PspID: pspID})
	if err != nil {
		return cancelPass{held: true, reason: "the live book could not be counted: " + err.Error()}
	}
	if exceeded, reason := (CancelBudget{}).Exceeded(planned, int(live)); exceeded {
		recordGuardFinding(ctx, database.Log, q, mid, provider, "cancellation_cap", reason)
		return cancelPass{held: true, reason: reason}
	}
	admitted, reason, err := AdmitCancels(ctx, database, mid.UUID(), planned)
	if err != nil {
		return cancelPass{held: true, reason: "the merchant's cancellation hour could not be counted: " + err.Error()}
	}
	if !admitted {
		recordGuardFinding(ctx, database.Log, q, mid, provider, "cancellation_cap", reason)
		return cancelPass{held: true, reason: reason}
	}
	return cancelPass{}
}

// cancelHeld is ApplyDecision's brake on one cancel.
func cancelHeld(ctx context.Context, database *db.DB, sub *models.Subscription, d Decision, now time.Time) (bool, error) {
	if isStagedApplyBypass(ctx) {
		// Staged reconcile_apply already passed the action runner's controls
		// gate (ReadOnly/Limited/DestructiveArmed or per-action confirmation);
		// still enforce StaleRecord.
		hold, err := subscriptions.StaleRecord(ctx, database.Gen(ctx), sub, now)
		if err != nil {
			return false, err
		}
		return hold.Reason != "", nil
	}
	pass, _ := ctx.Value(cancelPassKey{}).(cancelPass)
	if !pass.held {
		if v := destructive.New(database).Check(ctx, sub.MerchantID); !v.Allowed {
			pass = cancelPass{held: true, reason: v.Reason}
		}
	}
	if !pass.held {
		// A cancel its PSP's record does not reach is read first.
		hold, err := subscriptions.StaleRecord(ctx, database.Gen(ctx), sub, now)
		if err != nil {
			return false, err
		}
		if hold.Reason != "" {
			pass = cancelPass{held: true, reason: hold.Reason}
		}
	}
	if pass.held {
		database.Log.Log(ctx, heldLevel(sub.MerchantID, "convergence", pass.reason), "convergence cancel held; the subscription keeps its access", "subscription_id", sub.ID, "rail", sub.Rail, "reason", d.Reason, "held_by", pass.reason)
	} else {
		heldNoted.Clear(heldNote{sub.MerchantID, "convergence"})
	}
	return pass.held, nil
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
