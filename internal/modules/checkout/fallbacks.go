package checkout

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// FilterFallbackOptions applies the merchant's checkout.fallbacks rules to
// options. A fallback PSP is omitted while at least one primary PSP in its
// `for` list is offered and their combined failed attempts are below
// `after_failures`. A primary is offered when it is in options and shown, a
// browser can pay through it (merchants.Service.BrowserPSPs). Any fallback
// option that remains is marked Fallback. keyOf maps each option's PSPID to
// its canonical PSP key.
func FilterFallbackOptions(
	fallbacks map[string]billing.CheckoutFallback,
	options []billing.PaymentOption,
	keyOf map[uuid.UUID]string,
	shown map[billing.PSPID]bool,
) []billing.PaymentOption {
	if len(fallbacks) == 0 || len(options) == 0 {
		return options
	}
	named := make(map[string]billing.CheckoutFallback, len(fallbacks))
	for key, rule := range fallbacks {
		named[strings.ToLower(strings.TrimSpace(key))] = rule
	}
	out := make([]billing.PaymentOption, 0, len(options))
	for _, option := range options {
		key := strings.ToLower(strings.TrimSpace(keyOf[option.PSPID.UUID()]))
		rule, isFallback := named[key]
		if !isFallback {
			out = append(out, option)
			continue
		}
		primaries := make(map[string]struct{}, len(rule.For))
		for _, primary := range rule.For {
			primaries[strings.ToLower(strings.TrimSpace(primary))] = struct{}{}
		}
		offered := 0
		failed := 0
		for _, other := range options {
			otherKey := strings.ToLower(strings.TrimSpace(keyOf[other.PSPID.UUID()]))
			if _, ok := primaries[otherKey]; ok && shown[other.PSPID] {
				offered++
				failed += other.FailedAttempts
			}
		}
		if offered > 0 && failed < rule.AfterFailures {
			continue
		}
		option.Fallback = true
		out = append(out, option)
	}
	return out
}

// CheckoutFallbacks returns the merchant's configured checkout PSP fallback
// rules, or nil when none are configured or no configuration store is bound.
func (s *Collector) CheckoutFallbacks(ctx context.Context) (map[string]billing.CheckoutFallback, error) {
	if s == nil || s.deps == nil || s.deps.db == nil {
		return nil, nil
	}
	rules, err := merchantconfig.NewStore(s.deps.db).CheckoutFallbacks(ctx)
	if errors.Is(err, merchantconfig.ErrNoSettings) {
		return nil, nil
	}
	return rules, err
}
