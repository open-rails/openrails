package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// TypeNMIScheduleTakeover deletes an active NMI recurring schedule at the
// provider and, once verified absent, transitions the local subscription to
// collection_policy = 'engine' with rail_subscription_id = NULL.
// Strictly operator-triggered: never scheduled automatically by background workers.
const TypeNMIScheduleTakeover = "nmi_schedule_takeover"

// NMIScheduleTakeoverPayload binds the exact NMI recurring schedule targeted
// for deletion and local engine takeover.
type NMIScheduleTakeoverPayload struct {
	SubscriptionID     uuid.UUID `json:"subscription_id"`
	PSPID              uuid.UUID `json:"psp_id"`
	RailSubscriptionID string    `json:"rail_subscription_id"`
	Reason             string    `json:"reason,omitempty"`
}

// DecodeNMIScheduleTakeoverPayload decodes and validates an nmi_schedule_takeover payload.
func DecodeNMIScheduleTakeoverPayload(in gen.BillingAction) (NMIScheduleTakeoverPayload, error) {
	var p NMIScheduleTakeoverPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, fmt.Errorf("decode nmi_schedule_takeover payload: %w", err)
	}
	if in.IntentType != TypeNMIScheduleTakeover || in.Rail != string(models.RailNMI) {
		return p, errors.New("action is not an NMI schedule takeover")
	}
	if in.SubscriptionID == nil || *in.SubscriptionID == uuid.Nil || p.SubscriptionID != *in.SubscriptionID {
		return p, errors.New("nmi_schedule_takeover subscription scope mismatch")
	}
	if in.PspID == nil || *in.PspID == uuid.Nil || p.PSPID != *in.PspID {
		return p, errors.New("nmi_schedule_takeover PSP scope mismatch")
	}
	p.RailSubscriptionID = strings.TrimSpace(p.RailSubscriptionID)
	if p.RailSubscriptionID == "" {
		return p, errors.New("nmi_schedule_takeover requires rail_subscription_id")
	}
	return p, nil
}

// NMIScheduleTakeoverParams stages an operator-triggered NMI schedule takeover.
type NMIScheduleTakeoverParams struct {
	MerchantID         uuid.UUID
	SubscriptionID     uuid.UUID
	CustomerID         uuid.UUID
	PSPID              uuid.UUID
	RailSubscriptionID string
	Actor              string
	Reason             string
	DestructiveID      *uuid.UUID
	NextAttemptAt      time.Time
	Inline             bool
}

// ScheduleNMIScheduleTakeover enqueues an operator-triggered nmi_schedule_takeover
// action. Refuses system origin or empty actor so background workers can never
// trigger schedule takeover automatically.
func ScheduleNMIScheduleTakeover(ctx context.Context, d *db.DB, p NMIScheduleTakeoverParams) (gen.BillingAction, error) {
	actor := strings.TrimSpace(p.Actor)
	if actor == "" {
		return gen.BillingAction{}, errors.New("nmi_schedule_takeover must be operator-triggered with an actor")
	}
	psid := strings.TrimSpace(p.RailSubscriptionID)
	if p.MerchantID == uuid.Nil || p.SubscriptionID == uuid.Nil || p.PSPID == uuid.Nil || psid == "" {
		return gen.BillingAction{}, errors.New("nmi_schedule_takeover requires merchant, subscription, PSP, and rail_subscription_id")
	}
	reason := strings.TrimSpace(p.Reason)
	if reason == "" {
		reason = "operator NMI schedule takeover to engine"
	}
	payload := NMIScheduleTakeoverPayload{
		SubscriptionID:     p.SubscriptionID,
		PSPID:              p.PSPID,
		RailSubscriptionID: psid,
		Reason:             reason,
	}
	key := fmt.Sprintf("%s:%s:%s", TypeNMIScheduleTakeover, p.SubscriptionID, psid)
	var custPtr *uuid.UUID
	if p.CustomerID != uuid.Nil {
		c := p.CustomerID
		custPtr = &c
	}
	return NewStore(d).Enqueue(ctx, EnqueueParams{
		MerchantID:          p.MerchantID,
		Provider:            string(models.RailNMI),
		PspID:               p.PSPID,
		IntentType:          TypeNMIScheduleTakeover,
		SubscriptionID:      &p.SubscriptionID,
		CustomerID:          custPtr,
		Payload:             payload,
		IdempotencyKey:      key,
		NextAttemptAt:       p.NextAttemptAt,
		Origin:              OriginAdmin,
		Actor:               actor,
		OriginReason:        reason,
		DestructiveActionID: p.DestructiveID,
		Inline:              p.Inline,
	})
}
