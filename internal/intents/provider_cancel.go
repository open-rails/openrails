package intents

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// DisputeCancelActive reports whether rawDisputeID still names an active
// non-won chargeback or actionable fraud warning requiring a dispute-staged
// provider_cancel to remain relevant before local subscription cancellation.
func DisputeCancelActive(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, rawDisputeID string) (bool, string, error) {
	rawDisputeID = strings.TrimSpace(rawDisputeID)
	if rawDisputeID == "" || q == nil {
		return false, "", nil
	}
	var disputeID uuid.UUID
	if parsed, err := billing.ParseDisputeID(rawDisputeID); err == nil && !parsed.IsZero() {
		disputeID = parsed.UUID()
	} else if parsedUUID, err := uuid.Parse(rawDisputeID); err == nil && parsedUUID != uuid.Nil {
		disputeID = parsedUUID
	} else {
		return false, "invalid dispute reference on provider cancel", nil
	}
	row, err := q.GetDispute(ctx, gen.GetDisputeParams{MerchantID: merchantID, ID: disputeID})
	if err != nil {
		if db.IsNotFound(err) {
			return false, "triggering dispute no longer exists", nil
		}
		return false, "", err
	}
	switch row.Kind {
	case string(billing.DisputeChargeback):
		if row.Status == string(billing.DisputeWon) {
			return false, "triggering chargeback dispute was won", nil
		}
		return true, "", nil
	case string(billing.DisputeFraudWarning):
		if row.Actionable == nil || !*row.Actionable {
			return false, "triggering fraud warning is no longer actionable", nil
		}
		return true, "", nil
	default:
		return false, "triggering dispute kind does not require cancellation", nil
	}
}

// TypeProviderCancel is the rail-agnostic subscription stop operation;
// intent.Rail selects the rail adapter (nmi, stripe, ccbill).
const TypeProviderCancel = "provider_cancel"

// ProviderCancelAdapter implements one rail's subscription cancellation
// behavior behind ProviderCancelHandler.
type ProviderCancelAdapter interface {
	Rail() string
	CheckRelevance(ctx context.Context, intent gen.BillingAction) (Relevance, error)
	Execute(ctx context.Context, intent gen.BillingAction) Outcome
	Verify(ctx context.Context, intent gen.BillingAction) Outcome
}

// ProviderCancelHandler dispatches provider subscription cancellations by rail.
type ProviderCancelHandler struct {
	Policy   BackoffPolicy
	adapters map[string]ProviderCancelAdapter
}

func NewProviderCancelHandler(adapters ...ProviderCancelAdapter) *ProviderCancelHandler {
	byRail := make(map[string]ProviderCancelAdapter, len(adapters))
	for _, a := range adapters {
		if a == nil {
			panic("intents: NewProviderCancelHandler(nil adapter)")
		}
		rail := strings.ToLower(strings.TrimSpace(a.Rail()))
		if rail == "" {
			panic("intents: NewProviderCancelHandler(empty rail)")
		}
		if _, dup := byRail[rail]; dup {
			panic("intents: duplicate provider cancel adapter for rail " + rail)
		}
		byRail[rail] = a
	}
	return &ProviderCancelHandler{Policy: DefaultBackoff, adapters: byRail}
}

var _ Handler = (*ProviderCancelHandler)(nil)

func (h *ProviderCancelHandler) adapter(rail string) (ProviderCancelAdapter, bool) {
	a, ok := h.adapters[strings.ToLower(strings.TrimSpace(rail))]
	return a, ok
}

func (*ProviderCancelHandler) Type() string { return TypeProviderCancel }

func (h *ProviderCancelHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func (h *ProviderCancelHandler) CheckRelevance(ctx context.Context, intent gen.BillingAction) (Relevance, error) {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return StillRelevant(), nil
	}
	return adapter.CheckRelevance(ctx, intent)
}

func (h *ProviderCancelHandler) Execute(ctx context.Context, intent gen.BillingAction) Outcome {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return parkedBeforeEffect(fmt.Sprintf("unsupported provider cancel rail %q", intent.Rail))
	}
	return adapter.Execute(ctx, intent)
}

func (h *ProviderCancelHandler) Verify(ctx context.Context, intent gen.BillingAction) Outcome {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Ambiguous(fmt.Sprintf("unsupported provider cancel rail %q", intent.Rail))
	}
	return adapter.Verify(ctx, intent)
}
