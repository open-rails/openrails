package nmi

import (
	"context"
	"encoding/json"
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
	"github.com/open-rails/openrails/internal/railresolve"
)

// intents.TypeNMISchedulePause pauses or resumes an NMI schedule. NMI never stops a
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
	Policy   intents.BackoffPolicy
}

func NewNMISchedulePauseHandler(d *db.DB, resolver railresolve.NMIClientResolver, clock clockwork.Clock) *NMISchedulePauseHandler {
	return &NMISchedulePauseHandler{DB: d, Resolver: resolver, Clock: clock, Policy: intents.DefaultBackoff}
}

func (h *NMISchedulePauseHandler) Type() string { return intents.TypeNMISchedulePause }

// PrunePolicy keeps a done pause's payload: whether it paused or resumed.
func (h *NMISchedulePauseHandler) PrunePolicy() (keepPayload, keepEvidence bool) { return true, false }

func (h *NMISchedulePauseHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func decodeNMISchedulePause(intent gen.BillingProviderIntent) (intents.NMISchedulePausePayload, error) {
	var p intents.NMISchedulePausePayload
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

func (h *NMISchedulePauseHandler) CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (intents.Relevance, error) {
	p, err := decodeNMISchedulePause(intent)
	if err != nil {
		return intents.StillRelevant(), nil // Execute reports it
	}
	sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, *intent.SubscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("subscription row no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	return pauseRelevance(intent, p, sub), nil
}

// pauseRelevance is whether the pause (or resume) p still applies to sub.
func pauseRelevance(intent gen.BillingProviderIntent, p intents.NMISchedulePausePayload, sub *models.Subscription) intents.Relevance {
	switch {
	case sub.RailSubscriptionID != p.RailSubscriptionID || sub.PspID != *intent.PspID:
		return intents.SupersededBy("the subscription is on another schedule")
	case p.Paused && sub.Status != models.StatusAwaitingMethod:
		return intents.SupersededBy(fmt.Sprintf("the subscription no longer waits for a card (status=%s)", sub.Status))
	case !p.Paused && sub.Status != models.StatusActive && sub.Status != models.StatusPastDue:
		return intents.SupersededBy(fmt.Sprintf("the subscription does not rebill (status=%s)", sub.Status))
	}
	return intents.StillRelevant()
}

// stillWanted re-reads, under the subscription lock a card change takes,
// whether the pause applies just before it is written: a change that
// committed first holds it. It answers why it no longer applies.
func (h *NMISchedulePauseHandler) stillWanted(ctx context.Context, intent gen.BillingProviderIntent, p intents.NMISchedulePausePayload) (string, error) {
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

func (h *NMISchedulePauseHandler) Execute(ctx context.Context, intent gen.BillingProviderIntent) intents.Outcome {
	p, err := decodeNMISchedulePause(intent)
	if err != nil {
		return intents.Terminal(err.Error())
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
	// An earlier pause or resume may still land: its flag is read after it.
	if earlier, err := h.DB.Gen(ctx).SubscriptionSchedulePauseUnderway(ctx, gen.SubscriptionSchedulePauseUnderwayParams{MerchantID: intent.MerchantID, SubscriptionID: *intent.SubscriptionID, BeforeID: intent.ID}); err != nil {
		return intents.Retryable("read the schedule's earlier pauses: " + err.Error())
	} else if earlier {
		return intents.Parked("an earlier pause or resume of the schedule is still running")
	}
	if outcome, settled, err := h.settled(ctx, client, p); err != nil {
		return intents.Retryable("nmi read before the update failed: " + err.Error())
	} else if settled {
		return outcome
	}
	if reason, err := h.stillWanted(ctx, intent, p); err != nil {
		return intents.Retryable("re-read the subscription before the update: " + err.Error())
	} else if reason != "" {
		return intents.Parked(reason)
	}
	if err := client.SetRecurringSubscriptionPaused(ctx, p.RailSubscriptionID, p.Paused); err != nil {
		if errors.Is(err, nmiint.ErrProviderReadOnly) {
			return intents.ParkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
		}
		return intents.Ambiguous("update_subscription paused_subscription failed: " + err.Error())
	}
	return intents.Succeeded(map[string]any{"rail_subscription_id": p.RailSubscriptionID, "paused": p.Paused})
}

// Verify reads the schedule's paused flag: as wanted is done, otherwise the
// update did not apply and may be sent again.
func (h *NMISchedulePauseHandler) Verify(ctx context.Context, intent gen.BillingProviderIntent) intents.Outcome {
	p, err := decodeNMISchedulePause(intent)
	if err != nil {
		return intents.Terminal(err.Error())
	}
	client, ok, err := resolveIntentClient(ctx, h.Resolver, intent)
	if err != nil || !ok || client == nil {
		return intents.Ambiguous(fmt.Sprintf("nmi rail not armed for provider %q; cannot verify", intent.Rail))
	}
	outcome, settled, err := h.settled(ctx, client, p)
	if err != nil {
		return intents.Ambiguous("nmi read failed: " + err.Error())
	}
	if settled {
		return outcome
	}
	return intents.Retryable("the schedule's paused flag is not as wanted; the update verified not applied")
}

// settled is what a read alone answers: the flag already as wanted, or a
// schedule NMI no longer holds (nothing charges; nothing to resume).
func (h *NMISchedulePauseHandler) settled(ctx context.Context, client *nmiint.NMIClient, p intents.NMISchedulePausePayload) (intents.Outcome, bool, error) {
	sub, found, err := client.GetSubscription(ctx, p.RailSubscriptionID)
	if err != nil {
		return intents.Outcome{}, false, err
	}
	switch {
	case !found && p.Paused:
		return intents.Succeeded(map[string]any{"rail_subscription_id": p.RailSubscriptionID, "verified_absent": true}), true, nil
	case !found:
		return intents.TerminalWithEvidence("NMI no longer holds the schedule; nothing to resume", map[string]any{"rail_subscription_id": p.RailSubscriptionID, "found": false}), true, nil
	case sub.Paused() == p.Paused:
		return intents.Succeeded(map[string]any{"rail_subscription_id": p.RailSubscriptionID, "paused": p.Paused, "verified": true}), true, nil
	}
	return intents.Outcome{}, false, nil
}
