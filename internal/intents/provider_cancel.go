package intents

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/db/gen"
)

// TypeProviderCancel is the rail-agnostic subscription stop operation;
// intent.Rail selects the rail adapter (nmi, stripe, ccbill).
const TypeProviderCancel = "provider_cancel"

// ProviderCancelAdapter implements one rail's subscription cancellation
// behavior behind ProviderCancelHandler.
type ProviderCancelAdapter interface {
	Rail() string
	CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error)
	Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome
	Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome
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

func (h *ProviderCancelHandler) CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error) {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return StillRelevant(), nil
	}
	return adapter.CheckRelevance(ctx, intent)
}

func (h *ProviderCancelHandler) Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return parkedBeforeEffect(fmt.Sprintf("unsupported provider cancel rail %q", intent.Rail))
	}
	return adapter.Execute(ctx, intent)
}

func (h *ProviderCancelHandler) Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Ambiguous(fmt.Sprintf("unsupported provider cancel rail %q", intent.Rail))
	}
	return adapter.Verify(ctx, intent)
}
