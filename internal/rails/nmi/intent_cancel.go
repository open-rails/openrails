package nmi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// NMICancelAdapter implements verify-then-execute deletion of an NMI
// recurring subscription behind ProviderCancelHandler:
//
//   - relevance: applies only while the subscription is canceled with its
//     DeletionScheduledAt marker set; a resume or a finalized delete
//     supersedes the intent.
//   - execute: query NMI first; absent is success, present -> delete. Any
//     error after the delete was sent is ambiguous (the verifier re-reads).
//   - the kill switch and read-only clients park the intent, never fail it.
//   - success clears the DeletionScheduledAt marker (the cancellation becomes
//     final).
type NMICancelAdapter struct {
	DB *db.DB
	// Resolver arms the intent merchant's NMI client from the armed rail
	// state at drain time.
	Resolver NMIClientResolver
	Clock    clockwork.Clock
}

func NewNMICancelAdapter(d *db.DB, resolver NMIClientResolver, clock clockwork.Clock) *NMICancelAdapter {
	return &NMICancelAdapter{DB: d, Resolver: resolver, Clock: clock}
}

var _ intents.ProviderCancelAdapter = (*NMICancelAdapter)(nil)

func (*NMICancelAdapter) Rail() string { return string(models.RailNMI) }

func (h *NMICancelAdapter) now() time.Time { return timeutil.FirstClock(h.Clock).Now() }

// CheckRelevance: the deferred delete applies while the subscription is still
// canceled with a pending deferred delete. This execution-time re-check is the
// authoritative resume guard: a missed advisory supersede cannot cause an
// erroneous delete.
func (h *NMICancelAdapter) CheckRelevance(ctx context.Context, intent gen.BillingAction) (intents.Relevance, error) {
	if intent.SubscriptionID == nil {
		target, err := intents.AcceptedNMIDeleteTarget(intent)
		if err != nil {
			return intents.SupersededBy(err.Error()), nil
		}
		if h.DB != nil {
			sub, err := h.DB.Gen(ctx).GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{
				MerchantID: intent.MerchantID, PspID: *intent.PspID, Rail: string(models.RailNMI), RailSubscriptionID: target.RailSubscriptionID,
			})
			if err == nil && models.SubscriptionStatus(sub.Status).Live() {
				return intents.SupersededBy("unlinked schedule was adopted as a live local subscription"), nil
			}
			if err != nil && !db.IsNotFound(err) {
				return intents.Relevance{}, err
			}
		}
		return intents.StillRelevant(), nil
	}
	sub, err := h.loadSubscription(ctx, intent)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("subscription row no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	target, _ := intents.AcceptedNMIDeleteTarget(intent)
	if intent.Origin == string(intents.OriginSystem) && intent.DestructiveActionID == nil && target.DisputeID == "" && target.Chargeback == "" {
		bookOnly, err := subscriptionlog.BookOnlyNMIEnd(ctx, h.DB, sub, h.now())
		if err != nil {
			return intents.Relevance{}, err
		}
		if bookOnly {
			return intents.SupersededBy("the imported end does not authorize a provider stop"), nil
		}
	}
	if (sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd) || sub.DeletionScheduledAt == nil {
		active, reason, derr := intents.DisputeCancelActive(ctx, h.DB.Gen(ctx), intent.MerchantID, target.DisputeID)
		if derr != nil {
			return intents.Relevance{}, derr
		}
		if active {
			return intents.StillRelevant(), nil
		}
		if reason != "" {
			return intents.SupersededBy(reason), nil
		}
		return intents.SupersededBy(fmt.Sprintf("subscription no longer awaiting deferred delete (status=%s, cancel_at_period_end=%t, marker_set=%t) — resumed or already finalized", sub.Status, sub.CancelAtPeriodEnd, sub.DeletionScheduledAt != nil)), nil
	}
	return intents.StillRelevant(), nil
}

func (h *NMICancelAdapter) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	target, err := intents.AcceptedNMIDeleteTarget(intent)
	if err != nil {
		return intents.ParkedBeforeEffect(err.Error())
	}
	client, ok, err := resolveIntentClient(ctx, h.Resolver, intent)
	if err != nil {
		return intents.BeforeEffect(intents.ParkedOn("nmi rail not armable (fail closed): "+err.Error(), err))
	}
	if !ok || client == nil {
		return intents.ParkedBeforeEffect(fmt.Sprintf("nmi rail is not armed for provider %q", intent.Rail))
	}
	if client.ReadOnly {
		return intents.ParkedBeforeEffect("nmi client is read-only (readonly write posture)")
	}

	psid := strings.TrimSpace(target.RailSubscriptionID)
	if intent.SubscriptionID != nil {
		sub, err := h.loadSubscription(ctx, intent)
		if err != nil {
			if errors.Is(err, intents.ErrNMIDeleteTargetChanged) {
				return intents.ParkedBeforeEffect(err.Error())
			}
			// intents.Relevance passed moments ago; treat a read failure here as a clean
			// (no provider write attempted) retryable failure.
			return intents.Retryable("load subscription: " + err.Error())
		}
		if (sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd) || sub.DeletionScheduledAt == nil {
			active, _, derr := intents.DisputeCancelActive(ctx, h.DB.Gen(ctx), intent.MerchantID, target.DisputeID)
			if derr != nil {
				return intents.Retryable("check dispute cancel relevance: " + derr.Error())
			}
			if !active {
				return intents.ParkedBeforeEffect("subscription is no longer awaiting this deletion")
			}
		}
		psid = strings.TrimSpace(sub.RailSubscriptionID)
	}
	// Verify-then-execute: absent = success.
	present, err := h.subscriptionPresent(ctx, client, psid)
	if err != nil {
		if errors.Is(err, nmiint.ErrCredentialsRejected) {
			return nmiAuthDenialOutcome(intent, "provider read before delete", err)
		}
		if isPermanentNMIV5Refusal(err) {
			return intents.Terminal("provider read before delete refused permanently: " + err.Error())
		}
		return intents.Retryable("provider read before delete failed: " + err.Error())
	}
	if !present {
		if err := h.finalize(ctx, intent); err != nil {
			return intents.Ambiguous("verified absent at provider, but local finalize failed: " + err.Error())
		}
		return intents.Succeeded(map[string]any{"verified_absent": true, "rail_subscription_id": psid})
	}

	// Readback may have waited while the local binding or undo state changed.
	// Revalidate before the destructive request, still using the captured
	// target, under the subscription lock a resume takes: a resume committed
	// first parks this delete, and one after it sees the delete underway
	// (this claim) and refuses.
	if intent.SubscriptionID != nil {
		if err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			current, err := subscriptions.NewSubscriptionRepo(h.DB.NewWithPgxTx(tx)).GetByIDForUpdate(ctx, *intent.SubscriptionID)
			if err != nil {
				return err
			}
			if current.MerchantID != intent.MerchantID || current.PspID != *intent.PspID || current.RailSubscriptionID != psid {
				return intents.ErrNMIDeleteTargetChanged
			}
			if (current.Status != models.StatusEnded && !current.CancelAtPeriodEnd) || current.DeletionScheduledAt == nil {
				active, _, derr := intents.DisputeCancelActive(ctx, gen.New(tx), intent.MerchantID, target.DisputeID)
				if derr != nil {
					return derr
				}
				if !active {
					return errors.New("subscription is no longer awaiting this deletion")
				}
			}
			return nil
		}); err != nil {
			return intents.ParkedBeforeEffect(err.Error())
		}
	}
	ctx, err = intents.StartProtectedEffect(ctx, h.DB, intent, h.Clock)
	if err != nil {
		return intents.ParkedBeforeEffect(err.Error())
	}
	if err := client.DeleteRecurringSubscription(ctx, psid); err != nil {
		return h.deleteWriteOutcome(ctx, client, intent, psid, err)
	}

	if err := h.finalize(ctx, intent); err != nil {
		// The provider delete DID happen; route through the verifier so
		// finalize is retried (its read will see the subscription absent).
		return intents.Ambiguous("deleted at provider, but local finalize failed: " + err.Error())
	}
	return intents.Succeeded(map[string]any{"deleted": true, "rail_subscription_id": psid})
}

func (h *NMICancelAdapter) deleteWriteOutcome(ctx context.Context, client *nmiint.NMIClient, intent gen.BillingAction, psid string, err error) intents.Outcome {
	switch classifyNMIWriteError(err, nmiDestructiveWriteErrors|nmiWriteRefused) {
	case nmiWriteReadOnly:
		return intents.ParkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
	case nmiWriteDisarmed:
		return intents.UnprovenBeforeEffect(intent, "nmi delete held by posture gate: "+err.Error())
	case nmiWriteCredentialsRejected:
		return nmiAuthDenialOutcome(intent, "delete_subscription", err)
	case nmiWriteNotDispatched:
		return intents.Retryable("delete_subscription not dispatched: " + err.Error())
	case nmiWriteRefused:
		// Deterministic non-404 4xx refusal: re-read once to settle a race.
		// If the re-read itself fails, stay Ambiguous so the verifier
		// resolves it; only fail terminally once confirmed still present.
		present, perr := h.subscriptionPresent(ctx, client, psid)
		if perr != nil {
			return intents.Ambiguous("delete_subscription refused; status check failed: " + perr.Error())
		}
		if !present {
			if ferr := h.finalize(ctx, intent); ferr != nil {
				return intents.Ambiguous("verified absent at provider, but local finalize failed: " + ferr.Error())
			}
			return intents.Succeeded(map[string]any{"verified_absent": true, "rail_subscription_id": psid})
		}
		return intents.Terminal("delete_subscription refused permanently by NMI: " + err.Error())
	default:
		// The delete request may or may not have reached NMI — never assume;
		// the verifier resolves by reading.
		return intents.Ambiguous("delete_subscription failed: " + err.Error())
	}
}

// Verify resolves an ambiguous delete by reading the provider: absent means
// the delete (whenever it happened) is done; present means it definitely has
// not happened and the executor may retry.
func (h *NMICancelAdapter) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	target, err := intents.AcceptedNMIDeleteTarget(intent)
	if err != nil {
		return intents.Ambiguous("decode target: " + err.Error())
	}
	psid := strings.TrimSpace(target.RailSubscriptionID)
	if intent.SubscriptionID != nil {
		sub, err := h.loadSubscription(ctx, intent)
		if err != nil {
			return intents.Ambiguous("load subscription: " + err.Error())
		}
		psid = strings.TrimSpace(sub.RailSubscriptionID)
	}
	client, ok, err := resolveIntentClient(ctx, h.Resolver, intent)
	if err != nil || !ok || client == nil {
		return intents.Ambiguous(fmt.Sprintf("nmi rail not armed for provider %q; cannot verify", intent.Rail))
	}
	present, err := h.subscriptionPresent(ctx, client, psid)
	if err != nil {
		return intents.Ambiguous("provider read failed: " + err.Error())
	}
	if !present {
		if err := h.finalize(ctx, intent); err != nil {
			return intents.Ambiguous("verified absent at provider, but local finalize failed: " + err.Error())
		}
		return intents.Succeeded(map[string]any{"verified_absent": true, "rail_subscription_id": psid})
	}
	return intents.Retryable("subscription still present at provider; delete verified not executed")
}

func (h *NMICancelAdapter) loadSubscription(ctx context.Context, intent gen.BillingAction) (*models.Subscription, error) {
	target, err := intents.AcceptedNMIDeleteTarget(intent)
	if err != nil {
		return nil, err
	}
	if h.DB == nil {
		return nil, fmt.Errorf("subscription database unavailable")
	}
	sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, *intent.SubscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.MerchantID != intent.MerchantID || sub.PspID != *intent.PspID || sub.RailSubscriptionID != target.RailSubscriptionID {
		return nil, intents.ErrNMIDeleteTargetChanged
	}
	return sub, nil
}

// finalize clears the DeletionScheduledAt read model: the cancellation is now
// destructive (no longer resumable). Idempotent — a cleared marker is left
// alone.
func (h *NMICancelAdapter) finalize(ctx context.Context, intent gen.BillingAction) error {
	target, err := intents.AcceptedNMIDeleteTarget(intent)
	if err != nil {
		return err
	}
	// A historical completion owns only the marker for its frozen provider target.
	// It must not clear a replacement account/reference on the same local row or
	// replay billing fields read before a concurrent renewal/card/quote change.
	now := h.now()
	if err := reconcile.MarkProviderScheduleCanceled(ctx, h.DB.Gen(ctx), intent.MerchantID, *intent.PspID, models.RailNMI, target.RailSubscriptionID, "deleted", &now, nil, now, reconcile.ObservationSourceAction); err != nil {
		return err
	}
	if intent.SubscriptionID != nil {
		if err := intents.ReleaseProviderStop(ctx, h.DB, intent, target.RailSubscriptionID, now); err != nil {
			return err
		}
	}
	return nil
}

// subscriptionPresent reads GET /v5/subscriptions/{id}. NMI drops deleted/
// canceled subscriptions entirely (the v5 GET answers 404), so "not found"
// means deleted. When a batched recurring report already confirmed the schedule
// live, avoid a per-operation v5 call; absence still reads v5 because the XML
// report omits both deleted and paused schedules.
func (h *NMICancelAdapter) subscriptionPresent(ctx context.Context, client *nmiint.NMIClient, railSubscriptionID string) (bool, error) {
	owner, account := client.AccountIdentity()
	if batch := nmiint.OrderBatchFrom(ctx, owner, account); batch != nil {
		if batch.SchedulePresent(railSubscriptionID) {
			return true, nil
		}
		if err := batch.ScheduleErr(railSubscriptionID); err != nil {
			return false, err
		}
	}
	_, found, err := client.GetSubscription(ctx, railSubscriptionID)
	if err != nil {
		return false, err
	}
	return found, nil
}
