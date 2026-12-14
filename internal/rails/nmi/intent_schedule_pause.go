package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// nmiDenialMaxAttempts bounds retries of explicit NMI auth refusals before an
// intent fails terminally instead of retrying unboundedly.
const nmiDenialMaxAttempts = 3

func nmiAuthDenialOutcome(attempts int32, action string, err error) intents.Outcome {
	if attempts >= nmiDenialMaxAttempts {
		return intents.Terminal(fmt.Sprintf("%s refused credentials after bounded retries: %v", action, err))
	}
	return intents.Retryable(fmt.Sprintf("%s refused credentials: %v", action, err))
}

func isPermanentNMIV5Refusal(err error) bool {
	var v5Err *nmiint.V5Error
	if !errors.As(err, &v5Err) {
		return false
	}
	if v5Err.Status < 400 || v5Err.Status >= 500 {
		return false
	}
	switch v5Err.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return !errors.Is(err, nmiint.ErrCredentialsRejected)
}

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
	Resolver NMIClientResolver
	Clock    clockwork.Clock
	Policy   intents.BackoffPolicy
}

func NewNMISchedulePauseHandler(d *db.DB, resolver NMIClientResolver, clock clockwork.Clock) *NMISchedulePauseHandler {
	return &NMISchedulePauseHandler{DB: d, Resolver: resolver, Clock: clock, Policy: intents.DefaultBackoff}
}

func (h *NMISchedulePauseHandler) Type() string { return intents.TypeNMISchedulePause }

// PrunePolicy keeps a done pause's payload: whether it paused or resumed.
func (h *NMISchedulePauseHandler) PrunePolicy() (keepPayload, keepEvidence bool) { return true, false }

func (h *NMISchedulePauseHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func decodeNMISchedulePause(intent gen.BillingAction) (intents.NMISchedulePausePayload, error) {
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

func (h *NMISchedulePauseHandler) CheckRelevance(ctx context.Context, intent gen.BillingAction) (intents.Relevance, error) {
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
	if rel := pauseRelevance(intent, p, sub, sub.IsAwaitingMethod()); !rel.Applicable {
		return rel, nil
	}
	if h.DB != nil && intent.PspID != nil {
		q := h.DB.Gen(ctx)
		ps, psErr := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
			MerchantID:         intent.MerchantID,
			PspID:              *intent.PspID,
			Rail:               string(models.RailNMI),
			RailSubscriptionID: p.RailSubscriptionID,
		})
		if psErr != nil && !db.IsNotFound(psErr) {
			return intents.Relevance{}, psErr
		}
		if psErr == nil {
			switch ps.Status {
			case "canceled", "absent":
				return intents.SupersededBy("provider schedule is already " + ps.Status), nil
			case "paused":
				if p.Paused {
					earlier, eErr := q.SubscriptionSchedulePauseUnderway(ctx, gen.SubscriptionSchedulePauseUnderwayParams{
						MerchantID:     intent.MerchantID,
						SubscriptionID: *intent.SubscriptionID,
						BeforeID:       intent.ID,
					})
					if eErr != nil {
						return intents.Relevance{}, eErr
					}
					if !earlier {
						return intents.SupersededBy("provider schedule is already " + ps.Status), nil
					}
				}
			}
		}
	}
	return intents.StillRelevant(), nil
}

// pauseRelevance is whether the pause (or resume) p still applies to sub.
func pauseRelevance(intent gen.BillingAction, p intents.NMISchedulePausePayload, sub *models.Subscription, awaiting bool) intents.Relevance {
	switch {
	case sub.RailSubscriptionID != p.RailSubscriptionID || sub.PspID != *intent.PspID:
		return intents.SupersededBy("the subscription is on another schedule")
	case p.Paused && !awaiting:
		return intents.SupersededBy(fmt.Sprintf("the subscription no longer waits for a card (status=%s)", sub.Status))
	case !p.Paused && (sub.CancelAtPeriodEnd || (sub.Status != models.StatusActive && sub.Status != models.StatusPastDue)):
		return intents.SupersededBy(fmt.Sprintf("the subscription does not rebill (status=%s, cancel_at_period_end=%t)", sub.Status, sub.CancelAtPeriodEnd))
	}
	return intents.StillRelevant()
}

// stillWanted re-reads, under the subscription lock a card change takes,
// whether the pause applies just before it is written: a change that
// committed first holds it. It answers why it no longer applies.
func (h *NMISchedulePauseHandler) stillWanted(ctx context.Context, intent gen.BillingAction, p intents.NMISchedulePausePayload) (string, error) {
	reason := ""
	err := h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := h.DB.NewWithPgxTx(tx)
		sub, err := subscriptions.NewSubscriptionRepo(txdb).GetByIDForUpdate(ctx, *intent.SubscriptionID)
		if err != nil {
			return err
		}
		awaiting := false
		if p.Paused && sub.Status == models.StatusPastDue {
			c, hasCase, err := subscriptions.LockCase(ctx, txdb, sub)
			if err != nil {
				return err
			}
			awaiting = collection.DeriveDunningState(sub.Status, sub.CollectionPolicy, c, hasCase) == models.DunningStateAwaitingMethod
		}
		if rel := pauseRelevance(intent, p, sub, awaiting); !rel.Applicable {
			reason = rel.Reason
		}
		return nil
	})
	return reason, err
}

func (h *NMISchedulePauseHandler) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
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
	if outcome, settled, err := h.settled(ctx, client, intent, p); err != nil {
		if errors.Is(err, nmiint.ErrCredentialsRejected) {
			return nmiAuthDenialOutcome(intent.Attempts, "nmi read before the update", err)
		}
		if isPermanentNMIV5Refusal(err) {
			return intents.Terminal("nmi read before the update refused permanently: " + err.Error())
		}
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
		return h.classifyPauseWriteError(ctx, client, intent, p, err)
	}
	h.mirrorPauseState(ctx, intent, p.RailSubscriptionID, p.Paused, false)
	return intents.Succeeded(map[string]any{"rail_subscription_id": p.RailSubscriptionID, "paused": p.Paused})
}

func (h *NMISchedulePauseHandler) classifyPauseWriteError(ctx context.Context, client *nmiint.NMIClient, intent gen.BillingAction, p intents.NMISchedulePausePayload, err error) intents.Outcome {
	switch {
	case errors.Is(err, nmiint.ErrProviderReadOnly):
		return intents.ParkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
	case errors.Is(err, providerposture.ErrDisarmed):
		return intents.UnprovenBeforeEffect(intent, "nmi schedule pause held by posture gate: "+err.Error())
	case errors.Is(err, nmiint.ErrCredentialsRejected):
		return nmiAuthDenialOutcome(intent.Attempts, "update_subscription paused_subscription", err)
	case errors.Is(err, nmiint.ErrNotDispatched):
		return intents.Retryable("update_subscription paused_subscription not dispatched: " + err.Error())
	case errors.Is(err, nmiint.ErrDirectPostRefused):
		// Deterministic permanent Direct Post refusal: re-read once to settle a
		// race. If the re-read itself fails, stay Ambiguous so the verifier
		// resolves it; only fail terminally once confirmed unsettled.
		outcome, settled, serr := h.settled(ctx, client, intent, p)
		if serr != nil {
			return intents.Ambiguous("update_subscription paused_subscription refused; status check failed: " + serr.Error())
		}
		if settled {
			return outcome
		}
		return intents.Terminal("update_subscription paused_subscription refused permanently: " + err.Error())
	default:
		// Transient processor errors (400/410/440), uncertain response codes,
		// transport failures, and unclassified Direct Post errors stay
		// Ambiguous so the verifier resolves them via readback.
		return intents.Ambiguous("update_subscription paused_subscription failed: " + err.Error())
	}
}

// Verify reads the schedule's paused flag: as wanted is done, otherwise the
// update did not apply and may be sent again.
func (h *NMISchedulePauseHandler) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	p, err := decodeNMISchedulePause(intent)
	if err != nil {
		return intents.Terminal(err.Error())
	}
	client, ok, err := resolveIntentClient(ctx, h.Resolver, intent)
	if err != nil || !ok || client == nil {
		return intents.Ambiguous(fmt.Sprintf("nmi rail not armed for provider %q; cannot verify", intent.Rail))
	}
	outcome, settled, err := h.settled(ctx, client, intent, p)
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
func (h *NMISchedulePauseHandler) settled(ctx context.Context, client *nmiint.NMIClient, intent gen.BillingAction, p intents.NMISchedulePausePayload) (intents.Outcome, bool, error) {
	sub, found, err := client.GetSubscription(ctx, p.RailSubscriptionID)
	if err != nil {
		return intents.Outcome{}, false, err
	}
	switch {
	case !found && p.Paused:
		h.mirrorPauseState(ctx, intent, p.RailSubscriptionID, true, true)
		return intents.Succeeded(map[string]any{"rail_subscription_id": p.RailSubscriptionID, "verified_absent": true}), true, nil
	case !found:
		h.mirrorPauseState(ctx, intent, p.RailSubscriptionID, false, true)
		return intents.TerminalWithEvidence("NMI no longer holds the schedule; nothing to resume", map[string]any{"rail_subscription_id": p.RailSubscriptionID, "found": false}), true, nil
	case sub.Paused() == p.Paused:
		h.mirrorPauseState(ctx, intent, p.RailSubscriptionID, p.Paused, false)
		return intents.Succeeded(map[string]any{"rail_subscription_id": p.RailSubscriptionID, "paused": p.Paused, "verified": true}), true, nil
	}
	return intents.Outcome{}, false, nil
}

// mirrorPauseState keeps billing.provider_schedules aligned with confirmed NMI
// pause/resume/absent outcomes so subsequent staging and relevance checks see
// current schedule status without waiting for the next roster pull.
func (h *NMISchedulePauseHandler) mirrorPauseState(ctx context.Context, intent gen.BillingAction, railSubscriptionID string, paused, absent bool) {
	if h.DB == nil || intent.PspID == nil {
		return
	}
	now := timeutil.FirstClock(h.Clock).Now().UTC()
	if absent {
		_ = reconcile.MarkProviderScheduleAbsent(ctx, h.DB.Gen(ctx), intent.MerchantID, *intent.PspID, models.RailNMI, railSubscriptionID, now, reconcile.ObservationSourceAction)
		return
	}
	status := "active"
	if paused {
		status = "paused"
	}
	q := h.DB.Gen(ctx)
	_ = q.UpsertProviderSchedule(ctx, gen.UpsertProviderScheduleParams{
		MerchantID:         intent.MerchantID,
		PspID:              *intent.PspID,
		Rail:               string(models.RailNMI),
		RailSubscriptionID: railSubscriptionID,
		Status:             status,
		ObservedAt:         now,
		ObservationSource:  string(reconcile.ObservationSourceAction),
	})
	_ = subscriptionlog.RecordScheduleObservation(ctx, q, subscriptionlog.ScheduleObservationParams{
		MerchantID:         intent.MerchantID,
		PspID:              *intent.PspID,
		Rail:               string(models.RailNMI),
		RailSubscriptionID: railSubscriptionID,
		Status:             status,
		ObservedAt:         now,
		ObservationSource:  string(reconcile.ObservationSourceAction),
		ExhaustiveRoster:   false,
	})
}
