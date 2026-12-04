package intents

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// TypeTierChange is the rail-agnostic subscription tier change operation;
// intent.Rail selects the rail adapter (nmi, stripe, solana).
const TypeTierChange = subscriptions.TypeTierChange

// TierChangeAdapter implements one rail's subscription tier change behind
// TierChangeHandler. Adapters that support operator resolution may also
// implement OperatorResolver and/or UnsentResolver.
type TierChangeAdapter interface {
	Rail() string
	CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error)
	Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome
	Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome
	Backoff(attempts int32) time.Duration
	CommitsTerminalOutcome() bool
	PrunePolicy() (keepPayload, keepEvidence bool)
}

// TierChangeHandler dispatches subscription tier changes by rail.
type TierChangeHandler struct {
	Policy   BackoffPolicy
	adapters map[string]TierChangeAdapter
}

func NewTierChangeHandler(adapters ...TierChangeAdapter) *TierChangeHandler {
	byRail := make(map[string]TierChangeAdapter, len(adapters))
	for _, a := range adapters {
		if a == nil {
			panic("intents: NewTierChangeHandler(nil adapter)")
		}
		rail := strings.ToLower(strings.TrimSpace(a.Rail()))
		if rail == "" {
			panic("intents: NewTierChangeHandler(empty rail)")
		}
		if _, dup := byRail[rail]; dup {
			panic("intents: duplicate tier change adapter for rail " + rail)
		}
		byRail[rail] = a
	}
	return &TierChangeHandler{Policy: DefaultBackoff, adapters: byRail}
}

var (
	_ Handler                 = (*TierChangeHandler)(nil)
	_ OperatorResolver        = (*TierChangeHandler)(nil)
	_ UnsentResolver          = (*TierChangeHandler)(nil)
	_ resolveSupport          = (*TierChangeHandler)(nil)
	_ unsentResolveSupport    = (*TierChangeHandler)(nil)
	_ intentPrunePolicy       = (*TierChangeHandler)(nil)
	_ intentTerminalCommitter = (*TierChangeHandler)(nil)
	_ intentBackoff           = (*TierChangeHandler)(nil)
)

func (h *TierChangeHandler) adapter(rail string) (TierChangeAdapter, bool) {
	a, ok := h.adapters[strings.ToLower(strings.TrimSpace(rail))]
	return a, ok
}

func (*TierChangeHandler) Type() string { return TypeTierChange }

func (h *TierChangeHandler) PrunePolicyFor(in gen.BillingProviderIntent) (keepPayload, keepEvidence bool) {
	if adapter, ok := h.adapter(in.Rail); ok {
		return adapter.PrunePolicy()
	}
	return false, false
}

func (h *TierChangeHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func (h *TierChangeHandler) BackoffFor(in gen.BillingProviderIntent) time.Duration {
	if adapter, ok := h.adapter(in.Rail); ok {
		return adapter.Backoff(in.Attempts)
	}
	return h.Policy.Delay(in.Attempts)
}

func (h *TierChangeHandler) CommitsTerminalOutcomeFor(in gen.BillingProviderIntent) bool {
	if adapter, ok := h.adapter(in.Rail); ok {
		return adapter.CommitsTerminalOutcome()
	}
	return false
}

func (h *TierChangeHandler) CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error) {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return StillRelevant(), nil
	}
	return adapter.CheckRelevance(ctx, intent)
}

func (h *TierChangeHandler) Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Parked(fmt.Sprintf("unsupported tier change rail %q", intent.Rail))
	}
	return adapter.Execute(ctx, intent)
}

func (h *TierChangeHandler) Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Ambiguous(fmt.Sprintf("unsupported tier change rail %q", intent.Rail))
	}
	return adapter.Verify(ctx, intent)
}

func (h *TierChangeHandler) SupportsResolve(in gen.BillingProviderIntent) bool {
	adapter, ok := h.adapter(in.Rail)
	if !ok {
		return false
	}
	_, ok = adapter.(OperatorResolver)
	return ok
}

func (h *TierChangeHandler) Resolve(ctx context.Context, intent gen.BillingProviderIntent, resolution Resolution) (Outcome, error) {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Outcome{}, fmt.Errorf("%w: %s", ErrResolutionUnsupported, intent.IntentType)
	}
	resolver, ok := adapter.(OperatorResolver)
	if !ok {
		return Outcome{}, fmt.Errorf("%w: %s", ErrResolutionUnsupported, intent.IntentType)
	}
	return resolver.Resolve(ctx, intent, resolution)
}

func (h *TierChangeHandler) SupportsUnsentResolve(in gen.BillingProviderIntent) bool {
	adapter, ok := h.adapter(in.Rail)
	if !ok {
		return false
	}
	_, ok = adapter.(UnsentResolver)
	return ok
}

func (h *TierChangeHandler) ResolveUnsent(ctx context.Context, intent gen.BillingProviderIntent, resolution Resolution) (Outcome, error) {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Outcome{}, fmt.Errorf("%w (status=%s)", ErrResolutionNotUnknown, intent.Status)
	}
	resolver, ok := adapter.(UnsentResolver)
	if !ok {
		return Outcome{}, fmt.Errorf("%w (status=%s)", ErrResolutionNotUnknown, intent.Status)
	}
	return resolver.ResolveUnsent(ctx, intent, resolution)
}
