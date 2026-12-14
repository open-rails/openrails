package handlers

import (
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/causalgraph"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

// ExplainSubscription derives a subscription's state read-only from its primary
// facts and returns its causal proof tree alongside parity and invariant checks.
func ExplainSubscription(r *httprequest.Request) {
	mid, ok := readScope(r)
	if !ok {
		return
	}
	id, err := billing.ParseSubscriptionID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.ErrorCode(billing.CodeInvalidParam, "invalid subscription ID")
		return
	}
	ctx := r.Request.Context()
	q := r.State.DB.Gen(ctx)
	sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid, ID: id.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "subscription not found").WithParam("subscription"))
		return
	}
	if err != nil {
		r.InternalError("subscription could not be read", err)
		return
	}
	now := timeutil.FirstClock(r.State.Clock, r.Clock).Now().UTC()
	derived, exp, err := subscriptionderive.ExplainSubscription(ctx, r.State.DB, mid, id.UUID(), now)
	if errors.Is(err, pgx.ErrNoRows) {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "subscription not found").WithParam("subscription"))
		return
	}
	if err != nil {
		r.InternalError("subscription explanation could not be computed", err)
		return
	}
	r.SuccessJSON(buildSubscriptionExplanation(id, now, sub, derived, exp))
}

func buildSubscriptionExplanation(
	id billing.SubscriptionID,
	now time.Time,
	stored gen.BillingSubscription,
	derived subscriptionderive.DerivedSubscription,
	exp causalgraph.Explanation,
) billing.SubscriptionExplanation {
	invErr := subscriptionderive.ValidateDerivedInvariants(derived)
	invariantError := ""
	if invErr != nil {
		invariantError = invErr.Error()
	}

	var dunningState *billing.DunningState
	if derived.DunningState != nil {
		ds := billing.DunningState(*derived.DunningState)
		dunningState = &ds
	}

	intents := make([]billing.SubscriptionExplanationDesiredIntent, 0, len(derived.DesiredIntents))
	for _, intent := range derived.DesiredIntents {
		intents = append(intents, billing.SubscriptionExplanationDesiredIntent{
			Kind:           string(intent.Kind),
			IdempotencyKey: intent.IdempotencyKey,
			DueAt:          intent.DueAt,
			Reason:         intent.Reason,
		})
	}

	return billing.SubscriptionExplanation{
		SubscriptionID: id,
		EvaluatedAt:    now.UTC(),
		StoredStatus:   billing.SubscriptionStatus(stored.Status),
		DerivedStatus:  billing.SubscriptionStatus(derived.Status),
		DunningState:   dunningState,
		UnverifiedRisk: derived.UnverifiedRisk,
		InSync:         subscriptionExplanationInSync(stored, derived, invErr),
		InvariantError: invariantError,
		DesiredIntents: intents,
		Explanation:    causalExplanationNodeFromGraph(exp),
		FormattedTree:  exp.Format(),
	}
}

func subscriptionExplanationInSync(
	stored gen.BillingSubscription,
	derived subscriptionderive.DerivedSubscription,
	invErr error,
) bool {
	if invErr != nil {
		return false
	}
	if stored.Status != string(derived.Status) {
		return false
	}
	if stored.CancelAtPeriodEnd != derived.CancelAtPeriodEnd {
		return false
	}
	return explainEndReasonsEqual(stored.EndReason, derived.EndReason)
}

func explainEndReasonsEqual(stored *string, derived *models.EndReason) bool {
	storedVal := ""
	if stored != nil {
		storedVal = *stored
	}
	derivedVal := ""
	if derived != nil {
		derivedVal = string(*derived)
	}
	return storedVal == derivedVal
}

func causalExplanationNodeFromGraph(exp causalgraph.Explanation) billing.CausalExplanationNode {
	node := billing.CausalExplanationNode{
		Node:      exp.Node,
		Kind:      exp.Kind,
		Summary:   exp.Summary,
		EvalCount: exp.EvalCount,
	}
	if len(exp.Parents) > 0 {
		node.Parents = make([]billing.CausalExplanationNode, len(exp.Parents))
		for i, parent := range exp.Parents {
			node.Parents[i] = causalExplanationNodeFromGraph(parent)
		}
	}
	return node
}
