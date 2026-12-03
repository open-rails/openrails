package intents

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
)

// TypeNMIDeleteSubscription is the deferred NMI delete_subscription intent.
const TypeNMIDeleteSubscription = "nmi_delete_subscription"

var errNMIDeleteTargetChanged = errors.New("NMI delete target binding changed; historical target requires explicit resolution")

// NMIDeletePayload is the stored payload for TypeNMIDeleteSubscription. The
// captured provider subscription reference is authoritative. The live binding
// must still match before any new provider request; there is no current-row fallback.
type NMIDeletePayload struct {
	UserID             string `json:"user_id"`
	RailSubscriptionID string `json:"rail_subscription_id"`
	// Chargeback names the dispute (dsp_…) a provider's notice charged back
	// the schedule's charge in: its stop runs whatever the merchant's arming.
	Chargeback string `json:"chargeback,omitempty"`
}

// NMIDeleteIdempotencyKey names one exact provider target. Re-canceling that
// target reuses its operation; a replacement binding gets a different command.
func NMIDeleteIdempotencyKey(subscriptionID, pspID uuid.UUID, reference string) string {
	digest := sha256.Sum256([]byte(reference))
	return fmt.Sprintf("%s:%s:%s:%x", TypeNMIDeleteSubscription, subscriptionID, pspID, digest)
}

func acceptedNMIDeleteTarget(in gen.BillingProviderIntent) (NMIDeletePayload, error) {
	var target NMIDeletePayload
	if in.SubscriptionID == nil || in.PspID == nil || *in.PspID == uuid.Nil {
		return target, fmt.Errorf("NMI delete has no accepted subscription/provider address")
	}
	if err := json.Unmarshal(in.Payload, &target); err != nil {
		return target, fmt.Errorf("decode accepted NMI delete target: %w", err)
	}
	if strings.TrimSpace(target.RailSubscriptionID) == "" {
		return target, fmt.Errorf("NMI delete has no accepted remote subscription target")
	}
	return target, nil
}

// NMIDeleteHandler implements verify-then-execute deletion of an NMI
// recurring subscription:
//
//   - relevance: applies only while the subscription is canceled with its
//     DeletionScheduledAt marker set; a resume or a finalized delete
//     supersedes the intent.
//   - execute: query NMI first; absent is success, present -> delete. Any
//     error after the delete was sent is ambiguous (the verifier re-reads).
//   - the kill switch and read-only clients park the intent, never fail it.
//   - success clears the DeletionScheduledAt marker (the cancellation becomes
//     final).
type NMIDeleteHandler struct {
	DB     *db.DB
	Config *billing.Config
	// Resolver arms the intent merchant's NMI client from the armed rail
	// state at drain time.
	Resolver railresolve.NMIClientResolver
	Clock    clockwork.Clock
	Policy   BackoffPolicy
}

func NewNMIDeleteHandler(d *db.DB, cfg *billing.Config, resolver railresolve.NMIClientResolver, clock clockwork.Clock) *NMIDeleteHandler {
	return &NMIDeleteHandler{DB: d, Config: cfg, Resolver: resolver, Clock: clock, Policy: DefaultBackoff}
}

func (h *NMIDeleteHandler) Type() string { return TypeNMIDeleteSubscription }

func (h *NMIDeleteHandler) Backoff(attempts int32) time.Duration { return h.Policy.Delay(attempts) }

func (h *NMIDeleteHandler) now() time.Time {
	if h.Clock != nil {
		return h.Clock.Now().UTC()
	}
	return time.Now().UTC() //openrails:clock default when no clock is supplied
}

// CheckRelevance: the deferred delete applies while the subscription is still
// canceled with a pending deferred delete. This execution-time re-check is the
// authoritative resume guard: a missed advisory supersede cannot cause an
// erroneous delete.
func (h *NMIDeleteHandler) CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error) {
	sub, err := h.loadSubscription(ctx, intent)
	if err != nil {
		if db.IsNotFound(err) {
			return SupersededBy("subscription row no longer exists"), nil
		}
		return Relevance{}, err
	}
	if sub.Status != models.StatusCanceled || sub.DeletionScheduledAt == nil {
		return SupersededBy(fmt.Sprintf("subscription no longer awaiting deferred delete (status=%s, marker_set=%t) — resumed or already finalized", sub.Status, sub.DeletionScheduledAt != nil)), nil
	}
	return StillRelevant(), nil
}

func (h *NMIDeleteHandler) Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	if _, err := acceptedNMIDeleteTarget(intent); err != nil {
		return parkedBeforeEffect(err.Error())
	}
	client, ok, err := resolveIntentNMIClient(ctx, h.Resolver, intent)
	if err != nil {
		return beforeEffect(ParkedOn("nmi rail not armable (fail closed): "+err.Error(), err))
	}
	if !ok || client == nil {
		return parkedBeforeEffect(fmt.Sprintf("nmi rail is not armed for provider %q", intent.Rail))
	}
	if client.ReadOnly {
		return parkedBeforeEffect("nmi client is read-only (readonly write posture)")
	}

	sub, err := h.loadSubscription(ctx, intent)
	if err != nil {
		if errors.Is(err, errNMIDeleteTargetChanged) {
			return parkedBeforeEffect(err.Error())
		}
		// Relevance passed moments ago; treat a read failure here as a clean
		// (no provider write attempted) retryable failure.
		return Retryable("load subscription: " + err.Error())
	}
	if sub.Status != models.StatusCanceled || sub.DeletionScheduledAt == nil {
		return parkedBeforeEffect("subscription is no longer awaiting this deletion")
	}
	psid := strings.TrimSpace(sub.RailSubscriptionID)
	// Verify-then-execute: absent = success.
	present, err := h.subscriptionPresent(ctx, client, psid)
	if err != nil {
		return Retryable("provider read before delete failed: " + err.Error())
	}
	if !present {
		if err := h.finalize(ctx, intent); err != nil {
			return Ambiguous("verified absent at provider, but local finalize failed: " + err.Error())
		}
		return Succeeded(map[string]any{"verified_absent": true, "rail_subscription_id": psid})
	}

	// Readback may have waited while the local binding or undo state changed.
	// Revalidate before the destructive request, still using the captured
	// target, under the subscription lock a resume takes: a resume committed
	// first parks this delete, and one after it sees the delete underway
	// (this claim) and refuses.
	if err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		current, err := subscriptions.NewSubscriptionRepo(h.DB.NewWithPgxTx(tx)).GetByIDForUpdate(ctx, *intent.SubscriptionID)
		if err != nil {
			return err
		}
		if current.MerchantID != intent.MerchantID || current.PspID != *intent.PspID || current.RailSubscriptionID != psid {
			return errNMIDeleteTargetChanged
		}
		if current.Status != models.StatusCanceled || current.DeletionScheduledAt == nil {
			return errors.New("subscription is no longer awaiting this deletion")
		}
		return nil
	}); err != nil {
		return parkedBeforeEffect(err.Error())
	}
	ctx, err = startProtectedEffect(ctx, h.DB, intent, h.Clock)
	if err != nil {
		return parkedBeforeEffect(err.Error())
	}
	if err := client.DeleteRecurringSubscription(ctx, psid); err != nil {
		if errors.Is(err, nmi.ErrProviderReadOnly) {
			return parkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
		}
		// The delete request may or may not have reached NMI — never assume;
		// the verifier resolves by reading.
		return Ambiguous("delete_subscription failed: " + err.Error())
	}

	if err := h.finalize(ctx, intent); err != nil {
		// The provider delete DID happen; route through the verifier so
		// finalize is retried (its read will see the subscription absent).
		return Ambiguous("deleted at provider, but local finalize failed: " + err.Error())
	}
	return Succeeded(map[string]any{"deleted": true, "rail_subscription_id": psid})
}

// Verify resolves an ambiguous delete by reading the provider: absent means
// the delete (whenever it happened) is done; present means it definitely has
// not happened and the executor may retry.
func (h *NMIDeleteHandler) Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	sub, err := h.loadSubscription(ctx, intent)
	if err != nil {
		return Ambiguous("load subscription: " + err.Error())
	}
	client, ok, err := resolveIntentNMIClient(ctx, h.Resolver, intent)
	if err != nil || !ok || client == nil {
		return Ambiguous(fmt.Sprintf("nmi rail not armed for provider %q; cannot verify", intent.Rail))
	}
	psid := strings.TrimSpace(sub.RailSubscriptionID)
	present, err := h.subscriptionPresent(ctx, client, psid)
	if err != nil {
		return Ambiguous("provider read failed: " + err.Error())
	}
	if !present {
		if err := h.finalize(ctx, intent); err != nil {
			return Ambiguous("verified absent at provider, but local finalize failed: " + err.Error())
		}
		return Succeeded(map[string]any{"verified_absent": true, "rail_subscription_id": psid})
	}
	return Retryable("subscription still present at provider; delete verified not executed")
}

func (h *NMIDeleteHandler) loadSubscription(ctx context.Context, intent gen.BillingProviderIntent) (*models.Subscription, error) {
	target, err := acceptedNMIDeleteTarget(intent)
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
		return nil, errNMIDeleteTargetChanged
	}
	return sub, nil
}

// finalize clears the DeletionScheduledAt read model: the cancellation is now
// destructive (no longer resumable). Idempotent — a cleared marker is left
// alone.
func (h *NMIDeleteHandler) finalize(ctx context.Context, intent gen.BillingProviderIntent) error {
	target, err := acceptedNMIDeleteTarget(intent)
	if err != nil {
		return err
	}
	// A historical completion owns only the marker for its frozen provider target.
	// It must not clear a replacement account/reference on the same local row or
	// replay billing fields read before a concurrent renewal/card/quote change.
	return clearDeletionMarker(ctx, h.DB.Gen(ctx), gen.ClearSubscriptionDeletionMarkerParams{MerchantID: intent.MerchantID, ID: *intent.SubscriptionID, PspID: *intent.PspID, RailSubscriptionID: target.RailSubscriptionID, Now: h.now()})
}

// subscriptionPresent reads GET /v5/subscriptions/{id}. NMI drops deleted/
// canceled subscriptions entirely (the v5 GET answers 404), so "not found"
// means deleted.
func (h *NMIDeleteHandler) subscriptionPresent(ctx context.Context, client *nmi.NMIClient, railSubscriptionID string) (bool, error) {
	_, found, err := client.GetSubscription(ctx, railSubscriptionID)
	if err != nil {
		return false, err
	}
	return found, nil
}
