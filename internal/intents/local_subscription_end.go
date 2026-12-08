package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	// TypeSubscriptionEnd is a staged local action ending a subscription whose
	// dunning wait or policy expired (all 4 subscriptions.DueEnd kinds).
	TypeSubscriptionEnd = "subscription_end"
	// TypePeriodEndCancel is a staged local action finalizing an active
	// subscription with cancel_at_period_end=true once current_period_ends_at arrives.
	TypePeriodEndCancel = "period_end_cancel"
)

// SubscriptionEndPayload is the durable payload of a subscription_end action.
type SubscriptionEndPayload struct {
	SubscriptionID uuid.UUID            `json:"subscription_id"`
	CustomerID     uuid.UUID            `json:"customer_id"`
	PeriodEnd      *time.Time           `json:"period_end,omitempty"`
	EndKind        string               `json:"end_kind"`
	DueEnd         subscriptions.DueEnd `json:"due_end"`
}

// PeriodEndCancelPayload is the durable payload of a period_end_cancel action.
type PeriodEndCancelPayload struct {
	SubscriptionID uuid.UUID `json:"subscription_id"`
	CustomerID     uuid.UUID `json:"customer_id"`
	PeriodEnd      time.Time `json:"period_end"`
}

// DueEndMeta returns the stable end_kind token and human reason for e.
func DueEndMeta(e subscriptions.DueEnd) (kind, reason string) {
	switch e {
	case subscriptions.EndAwaitingMethod:
		return "awaiting_method_expired", "its wait for a new card outlived its dunning window"
	case subscriptions.EndAdviceDeferred:
		return "issuer_deferred", "the issuer deferred every retry past its next renewal"
	case subscriptions.EndPolicySpent:
		return "policy_spent", "the merchant's current dunning policy allows no more retries"
	default:
		return "held_outcome", "its held terminal outcome applies once destructive actions are armed"
	}
}

// SubscriptionEndKey returns the deterministic idempotency key for a staged
// subscription_end action: subscription_end:<sub_id>:<period_end>:<end_kind>.
func SubscriptionEndKey(subID uuid.UUID, periodEnd *time.Time, endKind string) string {
	period := "none"
	if periodEnd != nil && !periodEnd.IsZero() {
		period = periodEnd.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("%s:%s:%s:%s", TypeSubscriptionEnd, subID, period, endKind)
}

// PeriodEndCancelKey returns the deterministic idempotency key for a staged
// period_end_cancel action: period_end_cancel:<sub_id>:<period_end>.
func PeriodEndCancelKey(subID uuid.UUID, periodEnd time.Time) string {
	return fmt.Sprintf("%s:%s:%s", TypePeriodEndCancel, subID, periodEnd.UTC().Format(time.RFC3339Nano))
}

func decodeSubscriptionEndPayload(in gen.BillingAction) (SubscriptionEndPayload, error) {
	var p SubscriptionEndPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, fmt.Errorf("subscription_end payload decode: %w", err)
	}
	if p.SubscriptionID == uuid.Nil || p.DueEnd == 0 || p.EndKind == "" {
		return p, errors.New("subscription_end payload is incomplete")
	}
	return p, nil
}

func decodePeriodEndCancelPayload(in gen.BillingAction) (PeriodEndCancelPayload, error) {
	var p PeriodEndCancelPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, fmt.Errorf("period_end_cancel payload decode: %w", err)
	}
	if p.SubscriptionID == uuid.Nil || p.PeriodEnd.IsZero() {
		return p, errors.New("period_end_cancel payload is incomplete")
	}
	return p, nil
}

// SubscriptionEndHandler executes rail='local' subscription_end actions.
// Local subscription endings execute without waiting on writes=readonly or
// destructive_armed=false; any follow-up external provider cancel is enqueued
// separately in billing.actions and remains gated by writes and destructive
// arming. CheckRelevance re-verifies DueEnd.decision().Premise and
// checkRecordKnown under subscription lock right before execution.
type SubscriptionEndHandler struct {
	DB        *db.DB
	Lifecycle *subscriptions.SubscriptionLifecycleService
	Clock     clockwork.Clock
	Policy    BackoffPolicy
	Log       *slog.Logger
}

// NewSubscriptionEndHandler builds a local subscription_end handler.
func NewSubscriptionEndHandler(database *db.DB, lc *subscriptions.SubscriptionLifecycleService, clock clockwork.Clock) *SubscriptionEndHandler {
	return &SubscriptionEndHandler{
		DB:        database,
		Lifecycle: lc,
		Clock:     timeutil.FirstClock(clock),
		Policy:    DefaultBackoff,
		Log:       database.Log,
	}
}

func (*SubscriptionEndHandler) Type() string { return TypeSubscriptionEnd }

func (h *SubscriptionEndHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func (h *SubscriptionEndHandler) now() time.Time { return timeutil.FirstClock(h.Clock).Now() }

func (h *SubscriptionEndHandler) CheckRelevance(ctx context.Context, in gen.BillingAction) (Relevance, error) {
	if h.DB == nil || h.Lifecycle == nil {
		return Relevance{}, errors.New("subscription_end handler is not wired")
	}
	p, err := decodeSubscriptionEndPayload(in)
	if err != nil {
		return SupersededBy(err.Error()), nil
	}
	now := h.now()
	applicable, staleHold, err := h.Lifecycle.CheckDueEndRelevance(ctx, h.DB, p.SubscriptionID, p.DueEnd, now)
	if err != nil {
		return Relevance{}, err
	}
	if !applicable {
		return SupersededBy("subscription state moved; staged end no longer applies"), nil
	}
	if staleHold.Reason != "" {
		return WaitUntil("waiting for provider read: "+staleHold.Reason, now.Add(ParkRetryInterval)), nil
	}
	return StillRelevant(), nil
}

func (h *SubscriptionEndHandler) Execute(ctx context.Context, in gen.BillingAction) Outcome {
	if h.DB == nil || h.Lifecycle == nil {
		return Parked("subscription_end handler is not wired")
	}
	p, err := decodeSubscriptionEndPayload(in)
	if err != nil {
		return Terminal(err.Error())
	}
	if ctx, err = StartLocalCompletion(ctx, in); err != nil {
		return Parked("start destructive admission: " + err.Error())
	}
	applied, err := h.Lifecycle.ApplyDueEnd(ctx, h.DB, p.SubscriptionID, p.DueEnd)
	if err != nil {
		if errors.Is(err, subscriptions.ErrRecordStale) {
			return Parked(err.Error())
		}
		return Retryable("apply subscription end: " + err.Error())
	}
	return Succeeded(map[string]any{
		"subscription_id": p.SubscriptionID.String(),
		"end_kind":        p.EndKind,
		"applied":         applied,
	})
}

func (h *SubscriptionEndHandler) Verify(ctx context.Context, in gen.BillingAction) Outcome {
	p, err := decodeSubscriptionEndPayload(in)
	if err != nil {
		return Terminal(err.Error())
	}
	sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, p.SubscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return Succeeded(map[string]any{"subscription_id": p.SubscriptionID.String(), "not_found": true})
		}
		return Ambiguous("verify subscription_end: " + err.Error())
	}
	if sub.Status == models.StatusCanceled {
		return Succeeded(map[string]any{"subscription_id": p.SubscriptionID.String(), "end_kind": p.EndKind})
	}
	return Retryable("subscription not yet ended")
}

// PeriodEndCancelHandler executes rail='local' period_end_cancel actions.
// Finalizing an already-requested period-end cancel is purely local DB
// convergence and executes without waiting on writes=readonly or
// destructive_armed=false. CheckRelevance locks the subscription and verifies
// cancel_at_period_end=true, status='active', and current_period_ends_at <= now;
// self-cancels (superseded) if resumed, canceled, or renewed.
type PeriodEndCancelHandler struct {
	DB        *db.DB
	Lifecycle *subscriptions.SubscriptionLifecycleService
	Clock     clockwork.Clock
	Policy    BackoffPolicy
	Log       *slog.Logger
}

// NewPeriodEndCancelHandler builds a local period_end_cancel handler.
func NewPeriodEndCancelHandler(database *db.DB, lc *subscriptions.SubscriptionLifecycleService, clock clockwork.Clock) *PeriodEndCancelHandler {
	return &PeriodEndCancelHandler{
		DB:        database,
		Lifecycle: lc,
		Clock:     timeutil.FirstClock(clock),
		Policy:    DefaultBackoff,
		Log:       database.Log,
	}
}

func (*PeriodEndCancelHandler) Type() string { return TypePeriodEndCancel }

func (h *PeriodEndCancelHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func (h *PeriodEndCancelHandler) now() time.Time { return timeutil.FirstClock(h.Clock).Now() }

func (h *PeriodEndCancelHandler) CheckRelevance(ctx context.Context, in gen.BillingAction) (Relevance, error) {
	if h.DB == nil {
		return Relevance{}, errors.New("period_end_cancel handler is not wired")
	}
	p, err := decodePeriodEndCancelPayload(in)
	if err != nil {
		return SupersededBy(err.Error()), nil
	}
	now := h.now()
	var rel Relevance
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		sub, err := subscriptions.NewSubscriptionRepo(h.DB.NewWithPgxTx(tx)).GetByIDForUpdate(ctx, p.SubscriptionID)
		if err != nil {
			if db.IsNotFound(err) {
				rel = SupersededBy("subscription no longer exists")
				return nil
			}
			return err
		}
		if !sub.CancelAtPeriodEnd || sub.Status != models.StatusActive || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(p.PeriodEnd) {
			rel = SupersededBy("subscription resumed, canceled, or renewed before period-end cancel ran")
			return nil
		}
		if sub.CurrentPeriodEndsAt.After(now) {
			rel = WaitUntil("current period has not ended yet", *sub.CurrentPeriodEndsAt)
			return nil
		}
		rel = StillRelevant()
		return nil
	})
	return rel, err
}

func (h *PeriodEndCancelHandler) Execute(ctx context.Context, in gen.BillingAction) Outcome {
	if h.DB == nil || h.Lifecycle == nil {
		return Parked("period_end_cancel handler is not wired")
	}
	p, err := decodePeriodEndCancelPayload(in)
	if err != nil {
		return Terminal(err.Error())
	}
	if err := h.Lifecycle.FinalizePeriodEndCancel(ctx, p.SubscriptionID); err != nil {
		return Retryable("finalize period-end cancel: " + err.Error())
	}
	return Succeeded(map[string]any{
		"subscription_id": p.SubscriptionID.String(),
		"period_end":      p.PeriodEnd.UTC().Format(time.RFC3339),
	})
}

func (h *PeriodEndCancelHandler) Verify(ctx context.Context, in gen.BillingAction) Outcome {
	p, err := decodePeriodEndCancelPayload(in)
	if err != nil {
		return Terminal(err.Error())
	}
	sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, p.SubscriptionID)
	if err != nil {
		if db.IsNotFound(err) {
			return Succeeded(map[string]any{"subscription_id": p.SubscriptionID.String(), "not_found": true})
		}
		return Ambiguous("verify period_end_cancel: " + err.Error())
	}
	if sub.Status == models.StatusCanceled || !sub.CancelAtPeriodEnd {
		return Succeeded(map[string]any{"subscription_id": p.SubscriptionID.String()})
	}
	return Retryable("period-end cancel not yet finalized")
}

var (
	_ Handler = (*SubscriptionEndHandler)(nil)
	_ Handler = (*PeriodEndCancelHandler)(nil)
)
