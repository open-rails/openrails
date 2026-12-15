package nmi

import (
	"context"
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
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// NMIScheduleTakeoverHandler executes operator-triggered deletion of an active
// NMI recurring schedule followed by atomic local takeover to engine billing
// (collection_policy = 'engine', rail_subscription_id = NULL).
//
// Delete-before-flip guarantee: the local subscription is NEVER switched to
// engine until NMI confirms the recurring schedule is absent, ensuring zero
// window where both NMI and OpenRails engine can bill the subscription.
type NMIScheduleTakeoverHandler struct {
	DB       *db.DB
	Resolver NMIClientResolver
	Clock    clockwork.Clock
}

func NewNMIScheduleTakeoverHandler(d *db.DB, resolver NMIClientResolver, clock clockwork.Clock) *NMIScheduleTakeoverHandler {
	return &NMIScheduleTakeoverHandler{DB: d, Resolver: resolver, Clock: clock}
}

var _ intents.Handler = (*NMIScheduleTakeoverHandler)(nil)

func (*NMIScheduleTakeoverHandler) Type() string { return intents.TypeNMIScheduleTakeover }

func (*NMIScheduleTakeoverHandler) Backoff(attempt int32) time.Duration {
	return intents.DefaultBackoff.Delay(attempt)
}

func (h *NMIScheduleTakeoverHandler) now() time.Time { return timeutil.FirstClock(h.Clock).Now() }

func (h *NMIScheduleTakeoverHandler) CheckRelevance(ctx context.Context, intent gen.BillingAction) (intents.Relevance, error) {
	target, err := intents.DecodeNMIScheduleTakeoverPayload(intent)
	if err != nil {
		return intents.SupersededBy(err.Error()), nil
	}
	sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, target.SubscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("subscription no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	if sub.CollectionPolicy == models.CollectionPolicyEngine && strings.TrimSpace(sub.RailSubscriptionID) == "" {
		return intents.SupersededBy("subscription already taken over to engine"), nil
	}
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || sub.Rail != models.RailNMI || sub.CollectionPolicy != models.CollectionPolicyNMISchedule {
		return intents.SupersededBy(fmt.Sprintf("subscription is no longer an active nmi_schedule (status=%s, policy=%s, cancel_at_period_end=%t)", sub.Status, sub.CollectionPolicy, sub.CancelAtPeriodEnd)), nil
	}
	if sub.PspID != target.PSPID || strings.TrimSpace(sub.RailSubscriptionID) != target.RailSubscriptionID {
		return intents.SupersededBy("subscription provider binding changed before takeover"), nil
	}
	return intents.StillRelevant(), nil
}

func (h *NMIScheduleTakeoverHandler) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	target, err := intents.DecodeNMIScheduleTakeoverPayload(intent)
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
	if err := h.checkTakeoverPreconditions(ctx, intent, target); err != nil {
		return intents.ParkedBeforeEffect(err.Error())
	}
	// Verify-then-execute: if the schedule is already absent at NMI, flip locally.
	present, err := h.subscriptionPresent(ctx, client, target.RailSubscriptionID)
	if err != nil {
		if errors.Is(err, nmiint.ErrCredentialsRejected) {
			return nmiAuthDenialOutcome(intent.Attempts, "provider read before takeover delete", err)
		}
		if isPermanentNMIV5Refusal(err) {
			return intents.Terminal("provider read before takeover delete refused permanently: " + err.Error())
		}
		return intents.Retryable("provider read before takeover delete failed: " + err.Error())
	}
	if !present {
		if err := h.finalizeTakeover(ctx, intent, target); err != nil {
			return intents.Ambiguous("verified absent at provider, but local takeover failed: " + err.Error())
		}
		return intents.Succeeded(map[string]any{"verified_absent": true, "rail_subscription_id": target.RailSubscriptionID, "taken_over": true})
	}

	ctx, err = intents.StartProtectedEffect(ctx, h.DB, intent, h.Clock)
	if err != nil {
		return intents.ParkedBeforeEffect(err.Error())
	}
	if err := client.DeleteRecurringSubscription(ctx, target.RailSubscriptionID); err != nil {
		return h.deleteWriteOutcome(ctx, client, intent, target, err)
	}

	// Delete-before-flip: verify schedule absence at NMI before switching local
	// collection_policy to engine.
	stillPresent, err := h.subscriptionPresent(ctx, client, target.RailSubscriptionID)
	if err != nil {
		return intents.Ambiguous("deleted at provider, but post-delete verification read failed: " + err.Error())
	}
	if stillPresent {
		return intents.Ambiguous("NMI recurring schedule still reported present immediately after delete; verifying before flipping to engine")
	}
	if err := h.finalizeTakeover(ctx, intent, target); err != nil {
		return intents.Ambiguous("verified deleted at provider, but local takeover failed: " + err.Error())
	}
	return intents.Succeeded(map[string]any{"deleted": true, "verified_absent": true, "rail_subscription_id": target.RailSubscriptionID, "taken_over": true})
}

func (h *NMIScheduleTakeoverHandler) deleteWriteOutcome(ctx context.Context, client *nmiint.NMIClient, intent gen.BillingAction, target intents.NMIScheduleTakeoverPayload, err error) intents.Outcome {
	switch classifyNMIWriteError(err, nmiDestructiveWriteErrors|nmiWriteRefused) {
	case nmiWriteReadOnly:
		return intents.ParkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
	case nmiWriteDisarmed:
		return intents.UnprovenBeforeEffect(intent, "nmi takeover delete held by posture gate: "+err.Error())
	case nmiWriteCredentialsRejected:
		return nmiAuthDenialOutcome(intent.Attempts, "takeover delete_subscription", err)
	case nmiWriteNotDispatched:
		return intents.Retryable("takeover delete_subscription not dispatched: " + err.Error())
	case nmiWriteRefused:
		stillPresent, perr := h.subscriptionPresent(ctx, client, target.RailSubscriptionID)
		if perr != nil {
			return intents.Ambiguous("takeover delete_subscription refused; status check failed: " + perr.Error())
		}
		if !stillPresent {
			if ferr := h.finalizeTakeover(ctx, intent, target); ferr != nil {
				return intents.Ambiguous("verified absent at provider, but local takeover failed: " + ferr.Error())
			}
			return intents.Succeeded(map[string]any{"verified_absent": true, "rail_subscription_id": target.RailSubscriptionID, "taken_over": true})
		}
		return intents.Terminal("takeover delete_subscription refused permanently by NMI: " + err.Error())
	default:
		return intents.Ambiguous("takeover delete_subscription failed: " + err.Error())
	}
}

func (h *NMIScheduleTakeoverHandler) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	target, err := intents.DecodeNMIScheduleTakeoverPayload(intent)
	if err != nil {
		return intents.Ambiguous("decode target: " + err.Error())
	}
	client, ok, err := resolveIntentClient(ctx, h.Resolver, intent)
	if err != nil || !ok || client == nil {
		return intents.Ambiguous(fmt.Sprintf("nmi rail not armed for provider %q; cannot verify takeover", intent.Rail))
	}
	present, err := h.subscriptionPresent(ctx, client, target.RailSubscriptionID)
	if err != nil {
		return intents.Ambiguous("provider read failed during takeover verify: " + err.Error())
	}
	if !present {
		if err := h.finalizeTakeover(ctx, intent, target); err != nil {
			return intents.Ambiguous("verified absent at provider, but local takeover failed: " + err.Error())
		}
		return intents.Succeeded(map[string]any{"verified_absent": true, "rail_subscription_id": target.RailSubscriptionID, "taken_over": true})
	}
	return intents.Retryable("subscription still present at provider; takeover delete verified not executed")
}

func (h *NMIScheduleTakeoverHandler) checkTakeoverPreconditions(ctx context.Context, intent gen.BillingAction, target intents.NMIScheduleTakeoverPayload) error {
	return h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, target.SubscriptionID)
		if err != nil {
			return err
		}
		if sub.MerchantID != intent.MerchantID || sub.PspID != target.PSPID || strings.TrimSpace(sub.RailSubscriptionID) != target.RailSubscriptionID {
			return errors.New("subscription provider binding changed before takeover")
		}
		if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || sub.Rail != models.RailNMI || sub.CollectionPolicy != models.CollectionPolicyNMISchedule {
			return errors.New("subscription is no longer an active nmi_schedule eligible for takeover")
		}
		hasOpen, err := q.HasOpenNMIScheduleRenewalInvoice(ctx, gen.HasOpenNMIScheduleRenewalInvoiceParams{
			MerchantID:     intent.MerchantID,
			SubscriptionID: sub.ID,
		})
		if err != nil {
			return err
		}
		if hasOpen {
			return errors.New("subscription has an open nmi_schedule renewal invoice; settle or resolve it before takeover")
		}
		return nil
	})
}

func (h *NMIScheduleTakeoverHandler) finalizeTakeover(ctx context.Context, intent gen.BillingAction, target intents.NMIScheduleTakeoverPayload) error {
	now := h.now().UTC()
	return h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, target.SubscriptionID)
		if err != nil {
			return err
		}
		if sub.CollectionPolicy == models.CollectionPolicyEngine && strings.TrimSpace(sub.RailSubscriptionID) == "" {
			return nil
		}
		if sub.MerchantID != intent.MerchantID || sub.PspID != target.PSPID || strings.TrimSpace(sub.RailSubscriptionID) != target.RailSubscriptionID {
			return errors.New("subscription provider binding changed during takeover")
		}
		if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || sub.Rail != models.RailNMI || sub.CollectionPolicy != models.CollectionPolicyNMISchedule {
			return errors.New("subscription could not be transitioned to engine collection policy")
		}
		if err := reconcile.MarkProviderScheduleCanceled(ctx, q, intent.MerchantID, target.PSPID, models.RailNMI, target.RailSubscriptionID, "deleted", &now, nil, now, reconcile.ObservationSourceAction); err != nil {
			return err
		}
		by := subscriptionlog.Attribution{
			Origin:   "admin",
			Actor:    models.DerefStr(intent.Actor),
			Decision: "nmi_schedule_takeover",
		}
		if err := subscriptionlog.AppendFact(ctx, q, subscriptionlog.FactParams{
			MerchantID:      intent.MerchantID,
			SubscriptionID:  sub.ID,
			FactType:        subscriptionlog.FactTakeoverCompleted,
			EffectiveAt:     now,
			ObservedAt:      now,
			DedupeKey:       "takeover:" + intent.ID.String(),
			Source:          "action",
			Actor:           by.Actor,
			ActionID:        &intent.ID,
			PaymentMethodID: sub.PaymentMethodID,
			Payload: map[string]any{
				"old_rail_subscription_id": target.RailSubscriptionID,
				"new_collection_policy":    string(models.CollectionPolicyEngine),
				"payment_method_id":        sub.PaymentMethodID,
				"open":                     false,
			},
		}); err != nil {
			return err
		}
		results, err := subscriptionlog.ReprojectInTx(ctx, d, intent.MerchantID, []uuid.UUID{sub.ID}, now, subscriptionlog.WithSkipActions(), subscriptionlog.WithAttribution(by))
		if err != nil {
			return err
		}
		if len(results) != 1 || results[0].Row.CollectionPolicy != string(models.CollectionPolicyEngine) || results[0].Row.RailSubscriptionID != nil {
			return errors.New("subscription could not be transitioned to engine collection policy")
		}
		return nil
	})
}

func (h *NMIScheduleTakeoverHandler) subscriptionPresent(ctx context.Context, client *nmiint.NMIClient, railSubID string) (bool, error) {
	_, found, err := client.GetSubscription(ctx, railSubID)
	if err != nil {
		return false, err
	}
	return found, nil
}
