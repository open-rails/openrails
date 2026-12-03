package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
)

// TypeNMISchedulePause pauses or resumes an NMI schedule. NMI never stops a
// schedule on a decline: it charges the same card every cycle. A card the
// customer must replace is paused at NMI, so no charge is resubmitted on it,
// and resumed once a new card is on the schedule.
const TypeNMISchedulePause = "nmi_schedule_pause"

// NMISchedulePausePayload is the stored payload: the schedule, and whether
// it is to be paused (false: resumed).
type NMISchedulePausePayload struct {
	RailSubscriptionID string `json:"rail_subscription_id"`
	Paused             bool   `json:"paused"`
}

// NMISchedulePauseIdempotencyKey: one pause per failure, one resume per card.
func NMISchedulePauseIdempotencyKey(subscriptionID uuid.UUID, paused bool, anchor string) string {
	action := "resume"
	if paused {
		action = "pause"
	}
	return fmt.Sprintf("%s:%s:%s:%s", TypeNMISchedulePause, subscriptionID, action, anchor)
}

// NMISchedulePauseHandler sets a schedule's paused flag, read first:
//
//   - relevance: a pause applies while the subscription waits for a new card;
//     a resume while it rebills. Either is superseded once the other is wanted.
//   - execute: a schedule already as wanted, or one NMI no longer holds, needs
//     nothing; otherwise the absolute set is sent.
//   - an uncertain write is resolved by reading the flag, never resent blind.
type NMISchedulePauseHandler struct {
	DB       *db.DB
	Resolver railresolve.NMIClientResolver
	Clock    clockwork.Clock
	Policy   BackoffPolicy
}

func NewNMISchedulePauseHandler(d *db.DB, resolver railresolve.NMIClientResolver, clock clockwork.Clock) *NMISchedulePauseHandler {
	return &NMISchedulePauseHandler{DB: d, Resolver: resolver, Clock: clock, Policy: DefaultBackoff}
}

func (h *NMISchedulePauseHandler) Type() string { return TypeNMISchedulePause }

// PrunePolicy keeps a done pause's payload: whether it paused or resumed.
func (h *NMISchedulePauseHandler) PrunePolicy() (keepPayload, keepEvidence bool) { return true, false }

func (h *NMISchedulePauseHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func decodeNMISchedulePause(intent gen.BillingProviderIntent) (NMISchedulePausePayload, error) {
	var p NMISchedulePausePayload
	if intent.SubscriptionID == nil || intent.PspID == nil {
		return p, errors.New("nmi schedule pause names no subscription or PSP")
	}
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return p, fmt.Errorf("decode nmi schedule pause payload: %w", err)
	}
	if strings.TrimSpace(p.RailSubscriptionID) == "" {
		return p, errors.New("nmi schedule pause names no schedule")
	}
	return p, nil
}

func (h *NMISchedulePauseHandler) CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error) {
	p, err := decodeNMISchedulePause(intent)
	if err != nil {
		return StillRelevant(), nil // Execute reports it
	}
	sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, *intent.SubscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return SupersededBy("subscription row no longer exists"), nil
		}
		return Relevance{}, err
	}
	return pauseRelevance(intent, p, sub), nil
}

// pauseRelevance is whether the pause (or resume) p still applies to sub.
func pauseRelevance(intent gen.BillingProviderIntent, p NMISchedulePausePayload, sub *models.Subscription) Relevance {
	switch {
	case sub.RailSubscriptionID != p.RailSubscriptionID || sub.PspID != *intent.PspID:
		return SupersededBy("the subscription is on another schedule")
	case p.Paused && sub.Status != models.StatusAwaitingMethod:
		return SupersededBy(fmt.Sprintf("the subscription no longer waits for a card (status=%s)", sub.Status))
	case !p.Paused && sub.Status != models.StatusActive && sub.Status != models.StatusPastDue:
		return SupersededBy(fmt.Sprintf("the subscription does not rebill (status=%s)", sub.Status))
	}
	return StillRelevant()
}

// stillWanted re-reads, under the subscription lock a card change takes,
// whether the pause applies just before it is written: a change that
// committed first holds it. It answers why it no longer applies.
func (h *NMISchedulePauseHandler) stillWanted(ctx context.Context, intent gen.BillingProviderIntent, p NMISchedulePausePayload) (string, error) {
	reason := ""
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		sub, err := subscriptions.NewSubscriptionRepo(h.DB.NewWithPgxTx(tx)).GetByIDForUpdate(ctx, *intent.SubscriptionID)
		if err != nil {
			return err
		}
		if rel := pauseRelevance(intent, p, sub); !rel.Applicable {
			reason = rel.Reason
		}
		return nil
	})
	return reason, err
}

func (h *NMISchedulePauseHandler) Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	p, err := decodeNMISchedulePause(intent)
	if err != nil {
		return Terminal(err.Error())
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
	// An earlier pause or resume may still land: its flag is read after it.
	if earlier, err := h.DB.Gen(ctx).SubscriptionSchedulePauseUnderway(ctx, gen.SubscriptionSchedulePauseUnderwayParams{MerchantID: intent.MerchantID, SubscriptionID: *intent.SubscriptionID, BeforeID: intent.ID}); err != nil {
		return Retryable("read the schedule's earlier pauses: " + err.Error())
	} else if earlier {
		return Parked("an earlier pause or resume of the schedule is still running")
	}
	if outcome, settled, err := h.settled(ctx, client, p); err != nil {
		return Retryable("nmi read before the update failed: " + err.Error())
	} else if settled {
		return outcome
	}
	if reason, err := h.stillWanted(ctx, intent, p); err != nil {
		return Retryable("re-read the subscription before the update: " + err.Error())
	} else if reason != "" {
		return Parked(reason)
	}
	if err := client.SetRecurringSubscriptionPaused(ctx, p.RailSubscriptionID, p.Paused); err != nil {
		if errors.Is(err, nmi.ErrProviderReadOnly) {
			return parkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
		}
		return Ambiguous("update_subscription paused_subscription failed: " + err.Error())
	}
	return Succeeded(map[string]any{"rail_subscription_id": p.RailSubscriptionID, "paused": p.Paused})
}

// Verify reads the schedule's paused flag: as wanted is done, otherwise the
// update did not apply and may be sent again.
func (h *NMISchedulePauseHandler) Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	p, err := decodeNMISchedulePause(intent)
	if err != nil {
		return Terminal(err.Error())
	}
	client, ok, err := resolveIntentNMIClient(ctx, h.Resolver, intent)
	if err != nil || !ok || client == nil {
		return Ambiguous(fmt.Sprintf("nmi rail not armed for provider %q; cannot verify", intent.Rail))
	}
	outcome, settled, err := h.settled(ctx, client, p)
	if err != nil {
		return Ambiguous("nmi read failed: " + err.Error())
	}
	if settled {
		return outcome
	}
	return Retryable("the schedule's paused flag is not as wanted; the update verified not applied")
}

// settled is what a read alone answers: the flag already as wanted, or a
// schedule NMI no longer holds (nothing charges; nothing to resume).
func (h *NMISchedulePauseHandler) settled(ctx context.Context, client *nmi.NMIClient, p NMISchedulePausePayload) (Outcome, bool, error) {
	sub, found, err := client.GetSubscription(ctx, p.RailSubscriptionID)
	if err != nil {
		return Outcome{}, false, err
	}
	switch {
	case !found && p.Paused:
		return Succeeded(map[string]any{"rail_subscription_id": p.RailSubscriptionID, "verified_absent": true}), true, nil
	case !found:
		return TerminalWithEvidence("NMI no longer holds the schedule; nothing to resume", map[string]any{"rail_subscription_id": p.RailSubscriptionID, "found": false}), true, nil
	case sub.Paused() == p.Paused:
		return Succeeded(map[string]any{"rail_subscription_id": p.RailSubscriptionID, "paused": p.Paused, "verified": true}), true, nil
	}
	return Outcome{}, false, nil
}

// HoldNMISchedule queues, in the caller's transaction, the pause (or the
// resume) of sub's NMI schedule; a pending opposite is superseded. anchor
// names the failure or card that wants it.
func (s *ProviderCancelScheduler) HoldNMISchedule(ctx context.Context, sub *models.Subscription, paused bool, anchor string, now time.Time) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("intent ledger unavailable for an NMI schedule pause")
	}
	if sub == nil || sub.Rail != models.RailNMI || sub.CollectionPolicy != models.CollectionPolicyNMISchedule || strings.TrimSpace(sub.RailSubscriptionID) == "" {
		return nil
	}
	scope, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if _, err := s.store.SupersedeBySubject(ctx, TypeNMISchedulePause, sub.ID, "a later pause or resume of the schedule"); err != nil {
		return err
	}
	_, err = s.store.Enqueue(ctx, EnqueueParams{
		MerchantID:     scope.UUID(),
		Provider:       string(models.RailNMI),
		IntentType:     TypeNMISchedulePause,
		SubscriptionID: &sub.ID,
		PspID:          sub.PspID,
		Payload:        NMISchedulePausePayload{RailSubscriptionID: sub.RailSubscriptionID, Paused: paused},
		IdempotencyKey: NMISchedulePauseIdempotencyKey(sub.ID, paused, anchor),
		NextAttemptAt:  now.UTC(),
		Origin:         s.origin,
		OriginReason:   s.reason,
	})
	return err
}
