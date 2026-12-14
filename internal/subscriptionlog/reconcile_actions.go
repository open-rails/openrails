package subscriptionlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

const (
	actionListPageSize = 500
	supersededReason   = "reprojection: action no longer desired by causal state"
)

// ActionReconciliationPlan is the pure diff between existing billing.actions
// rows and derived level-triggered outbound intents for one subscription.
type ActionReconciliationPlan struct {
	ToEnqueue   []subscriptionderive.DesiredIntent
	ToSupersede []subscriptionderive.ActionFact
}

// ReconcileActionsResult summarizes actions enqueued and superseded during
// level-triggered action reconciliation for one subscription.
type ReconcileActionsResult struct {
	Enqueued   int
	Superseded int
	Plan       ActionReconciliationPlan
}

// isManagedIntentKind reports whether kind is reconciled by ReconcileActions.
func isManagedIntentKind(kind subscriptionderive.DesiredIntentKind) bool {
	switch kind {
	case subscriptionderive.IntentProviderCancel,
		subscriptionderive.IntentNMISchedulePause,
		subscriptionderive.IntentManualRebill:
		return true
	default:
		return false
	}
}

func isLiveActionStatus(status string) bool {
	switch status {
	case "pending", "in_flight", "unknown_needs_verify", "failed_retryable":
		return true
	default:
		return false
	}
}

// PlanActionReconciliation computes the minimal level-triggered reconciliation
// plan between existing subscription actions and derived desired intents.
//
// Invariants enforced:
//   - Terminal fence: never touch or duplicate any intent whose IdempotencyKey
//     already exists, nor enqueue provider_cancel when any succeeded
//     provider_cancel already exists for the same (subscription, railSubID).
//   - In-flight fence: never supersede or modify actions in in_flight or
//     unknown_needs_verify.
//   - Origin & submission fence: only supersede system-originated, unsubmitted
//     (SentAttempt == nil && !Submitted) managed actions in pending or
//     failed_retryable whose IdempotencyKey is no longer desired; never
//     auto-supersede user or admin actions.
func PlanActionReconciliation(existing []subscriptionderive.ActionFact, desired []subscriptionderive.DesiredIntent) ActionReconciliationPlan {
	var plan ActionReconciliationPlan

	desiredByKey := make(map[string]subscriptionderive.DesiredIntent, len(desired))
	for _, d := range desired {
		if !isManagedIntentKind(d.Kind) || d.IdempotencyKey == "" {
			continue
		}
		if _, seen := desiredByKey[d.IdempotencyKey]; !seen {
			desiredByKey[d.IdempotencyKey] = d
		}
	}

	existingByKey := make(map[string]subscriptionderive.ActionFact, len(existing))
	succeededCancelAny := false
	succeededCancelByRailSub := make(map[string]bool)
	for _, a := range existing {
		if a.IdempotencyKey != "" {
			existingByKey[a.IdempotencyKey] = a
		}
		if a.Kind == subscriptionderive.IntentProviderCancel && a.Status == "succeeded" {
			if a.RailSubscriptionID == "" {
				succeededCancelAny = true
			} else {
				succeededCancelByRailSub[a.RailSubscriptionID] = true
			}
		}
	}

	// Step 1: identify stale unsubmitted system actions eligible for supersession.
	supersededIDs := make(map[uuid.UUID]bool)
	supersededKeys := make(map[string]bool)
	for _, a := range existing {
		if !isManagedIntentKind(a.Kind) {
			continue
		}
		if a.Origin != "system" {
			continue
		}
		if a.Status != "pending" && a.Status != "failed_retryable" {
			continue
		}
		if a.SentAttempt != nil || a.Submitted {
			continue
		}
		if _, stillDesired := desiredByKey[a.IdempotencyKey]; stillDesired {
			continue
		}
		plan.ToSupersede = append(plan.ToSupersede, a)
		if a.ID != uuid.Nil {
			supersededIDs[a.ID] = true
		}
		if a.IdempotencyKey != "" {
			supersededKeys[a.IdempotencyKey] = true
		}
	}

	// Track whether any non-superseded live manual_rebill remains open on this
	// subscription (billing.actions enforces at most one open manual_rebill per
	// subscription via actions_subscription_id_open_manual_rebill_key).
	hasLiveManualRebill := false
	for _, a := range existing {
		if a.Kind != subscriptionderive.IntentManualRebill || !isLiveActionStatus(a.Status) {
			continue
		}
		if (a.ID != uuid.Nil && supersededIDs[a.ID]) || (a.IdempotencyKey != "" && supersededKeys[a.IdempotencyKey]) {
			continue
		}
		hasLiveManualRebill = true
		break
	}

	// Step 2: plan insertions for unsatisfied managed desired intents.
	plannedKeys := make(map[string]bool, len(desired))
	for _, d := range desired {
		if !isManagedIntentKind(d.Kind) || d.IdempotencyKey == "" {
			continue
		}
		if plannedKeys[d.IdempotencyKey] {
			continue
		}
		if _, exists := existingByKey[d.IdempotencyKey]; exists {
			continue
		}
		if d.Kind == subscriptionderive.IntentProviderCancel {
			if succeededCancelAny ||
				(d.RailSubscriptionID == "" && len(succeededCancelByRailSub) > 0) ||
				(d.RailSubscriptionID != "" && succeededCancelByRailSub[d.RailSubscriptionID]) {
				continue
			}
		}
		if d.Kind == subscriptionderive.IntentManualRebill && hasLiveManualRebill {
			continue
		}
		plan.ToEnqueue = append(plan.ToEnqueue, d)
		plannedKeys[d.IdempotencyKey] = true
		if d.Kind == subscriptionderive.IntentManualRebill {
			hasLiveManualRebill = true
		}
	}

	return plan
}

// ReconcileActions executes level-triggered action reconciliation for sub
// against billing.actions inside q's transaction.
func ReconcileActions(
	ctx context.Context,
	q *gen.Queries,
	sub gen.BillingSubscription,
	derived subscriptionderive.DerivedSubscription,
	now time.Time,
) (ReconcileActionsResult, error) {
	return reconcileActions(ctx, q, sub, derived, now, false)
}

func reconcileActions(
	ctx context.Context,
	q *gen.Queries,
	sub gen.BillingSubscription,
	derived subscriptionderive.DerivedSubscription,
	now time.Time,
	dryRun bool,
) (ReconcileActionsResult, error) {
	if q == nil {
		return ReconcileActionsResult{}, errors.New("reconcile actions: queries handle is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	existingRows, err := listSubscriptionActions(ctx, q, sub.MerchantID, sub.ID)
	if err != nil {
		return ReconcileActionsResult{}, err
	}
	existingFacts := make([]subscriptionderive.ActionFact, 0, len(existingRows))
	for i := range existingRows {
		existingFacts = append(existingFacts, actionFactFromRow(existingRows[i]))
	}

	plan := PlanActionReconciliation(existingFacts, derived.DesiredIntents)
	res := ReconcileActionsResult{Plan: plan}
	if dryRun {
		res.Superseded = len(plan.ToSupersede)
		res.Enqueued = len(plan.ToEnqueue)
		return res, nil
	}

	// Execute supersessions before insertions so stale open system actions
	// release partial unique indexes before replacement intents are inserted.
	for _, act := range plan.ToSupersede {
		n, err := q.MarkActionSuperseded(ctx, gen.MarkActionSupersededParams{
			MerchantID: sub.MerchantID,
			ID:         act.ID,
			ClaimToken: act.ClaimToken,
			Reason:     text(supersededReason),
		})
		if err != nil {
			return res, fmt.Errorf("reconcile actions: supersede %s (%s): %w", act.Kind, act.ID, err)
		}
		if n > 0 {
			res.Superseded++
		}
	}

	if sub.Rail == "" || sub.Rail == "local" || sub.PspID == uuid.Nil {
		return res, nil
	}

	for _, intent := range plan.ToEnqueue {
		params, err := buildReconcileEnqueueParams(sub, derived, intent, now)
		if err != nil {
			return res, fmt.Errorf("reconcile actions: build %s params: %w", intent.Kind, err)
		}
		if _, err := q.EnqueueAction(ctx, params); err != nil {
			return res, fmt.Errorf("reconcile actions: enqueue %s (%s): %w", intent.Kind, intent.IdempotencyKey, err)
		}
		res.Enqueued++
	}
	return res, nil
}

func listSubscriptionActions(ctx context.Context, q *gen.Queries, merchantID, subID uuid.UUID) ([]gen.BillingAction, error) {
	var out []gen.BillingAction
	var offset int64
	for {
		page, err := q.ListActions(ctx, gen.ListActionsParams{
			MerchantID:     merchantID,
			SubscriptionID: &subID,
			PageLimit:      actionListPageSize,
			PageOffset:     offset,
		})
		if err != nil {
			return nil, fmt.Errorf("reconcile actions: list actions for %s: %w", subID, err)
		}
		out = append(out, page...)
		if len(page) < actionListPageSize {
			break
		}
		offset += int64(len(page))
	}
	return out, nil
}

func actionFactFromRow(r gen.BillingAction) subscriptionderive.ActionFact {
	var sentAttempt *int32
	if r.SentAttempt != nil {
		v := *r.SentAttempt
		sentAttempt = &v
	}
	var completedAt *time.Time
	if r.ExecutedAt != nil {
		t := r.ExecutedAt.UTC()
		completedAt = &t
	}
	railSubID, paused := decodeActionPayloadMeta(r.Payload)
	submitted := r.CollectionBoundAt != nil || hasSubmittedEvidence(r.ResultEvidence)

	return subscriptionderive.ActionFact{
		ID:                 r.ID,
		Kind:               subscriptionderive.DesiredIntentKind(r.IntentType),
		IdempotencyKey:     r.IdempotencyKey,
		Status:             r.Status,
		Origin:             r.Origin,
		SentAttempt:        sentAttempt,
		ClaimToken:         r.ClaimToken,
		RailSubscriptionID: railSubID,
		Submitted:          submitted,
		CreatedAt:          r.CreatedAt.UTC(),
		CompletedAt:        completedAt,
		Pause:              paused,
	}
}

func decodeActionPayloadMeta(raw []byte) (railSubID string, paused bool) {
	if len(raw) == 0 {
		return "", false
	}
	var p struct {
		RailSubscriptionID string `json:"rail_subscription_id"`
		Paused             bool   `json:"paused"`
	}
	if json.Unmarshal(raw, &p) == nil {
		return strings.TrimSpace(p.RailSubscriptionID), p.Paused
	}
	return "", false
}

func hasSubmittedEvidence(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	for _, k := range []string{"submitted_at", "transaction_id", "initial_submitted", "sale_submitted"} {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

func buildReconcileEnqueueParams(
	sub gen.BillingSubscription,
	derived subscriptionderive.DerivedSubscription,
	intent subscriptionderive.DesiredIntent,
	now time.Time,
) (gen.EnqueueActionParams, error) {
	railSubID := strings.TrimSpace(intent.RailSubscriptionID)
	if railSubID == "" && sub.RailSubscriptionID != nil {
		railSubID = strings.TrimSpace(*sub.RailSubscriptionID)
	}

	var payloadObj any
	switch intent.Kind {
	case subscriptionderive.IntentProviderCancel:
		switch models.Rail(sub.Rail) {
		case models.RailStripe:
			payloadObj = map[string]any{
				"rail_subscription_id": railSubID,
				"reversible":           derived.CancelAtPeriodEnd && derived.Status == models.StatusActive,
			}
		default:
			payloadObj = map[string]any{
				"user_id":              sub.CustomerID.String(),
				"rail_subscription_id": railSubID,
			}
		}
	case subscriptionderive.IntentNMISchedulePause:
		payloadObj = map[string]any{
			"rail_subscription_id": railSubID,
			"paused":               intent.Pause,
		}
	case subscriptionderive.IntentManualRebill:
		due := now.UTC()
		if derived.Dunning != nil && !derived.Dunning.Due.IsZero() {
			due = derived.Dunning.Due.UTC()
		} else if intent.DueAt != nil && !intent.DueAt.IsZero() {
			due = intent.DueAt.UTC()
		}
		orderRef := uuid.NewSHA1(uuid.NameSpaceOID, []byte("obligation:"+sub.ID.String()+":"+due.Format(time.RFC3339Nano))).String()
		payloadObj = map[string]any{
			"rail":                 sub.Rail,
			"rail_subscription_id": railSubID,
			"order_reference":      orderRef,
			"reason":               intent.Reason,
			"due_at":               due,
		}
	default:
		return gen.EnqueueActionParams{}, fmt.Errorf("unsupported managed intent kind %q", intent.Kind)
	}

	payloadBytes, err := json.Marshal(payloadObj)
	if err != nil {
		return gen.EnqueueActionParams{}, fmt.Errorf("marshal payload: %w", err)
	}

	nextAttemptAt := now.UTC()
	if intent.DueAt != nil && !intent.DueAt.IsZero() {
		nextAttemptAt = intent.DueAt.UTC()
	}

	originReason := strings.TrimSpace(intent.Reason)
	if originReason == "" {
		originReason = string(intent.Kind)
	}

	subID := sub.ID
	custID := sub.CustomerID
	pspID := sub.PspID
	var custPtr *uuid.UUID
	if custID != uuid.Nil {
		custPtr = &custID
	}

	return gen.EnqueueActionParams{
		MerchantID:      sub.MerchantID,
		Rail:            sub.Rail,
		IntentType:      string(intent.Kind),
		SubscriptionID:  &subID,
		PriceID:         sub.PriceID,
		PaymentMethodID: sub.PaymentMethodID,
		CustomerID:      custPtr,
		Payload:         payloadBytes,
		IdempotencyKey:  intent.IdempotencyKey,
		NextAttemptAt:   nextAttemptAt,
		Origin:          "system",
		OriginReason:    text(originReason),
		PspID:           &pspID,
	}, nil
}
