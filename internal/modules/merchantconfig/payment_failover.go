package merchantconfig

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/psphealth"
)

const (
	// DefaultFailoverMaxHops is the default backup PSP hop count when MaxHops is omitted.
	DefaultFailoverMaxHops = 1
	// MaxFailoverHops caps cascading hops to at most 2 backup PSPs (3 total attempts).
	MaxFailoverHops = 2
	// MaxFailoverRules bounds the number of payment_failover.rules entries.
	MaxFailoverRules = 32
	// MaxFailoverPSPKeys bounds the number of PSP keys per failover list.
	MaxFailoverPSPKeys = 8

	minBreakerWindowSeconds   = 10
	maxBreakerWindowSeconds   = 3600
	minBreakerSamples         = 1
	maxBreakerSamples         = 1000
	minBreakerErrorRatePct    = 1
	maxBreakerErrorRatePct    = 100
	minBreakerCooldownSeconds = 1
	maxBreakerCooldownSeconds = 3600
)

// NormalizePaymentFailover validates payment_failover settings and returns the
// canonical configuration with defaults applied.
func NormalizePaymentFailover(in *billing.PaymentFailoverSettings) (*models.PaymentFailoverConfiguration, error) {
	if in == nil {
		return nil, nil
	}
	maxHops := DefaultFailoverMaxHops
	if in.MaxHops != nil {
		if *in.MaxHops < 0 || *in.MaxHops > MaxFailoverHops {
			return nil, fmt.Errorf("payment_failover.max_hops must be between 0 and %d", MaxFailoverHops)
		}
		maxHops = *in.MaxHops
	}

	keys, err := normalizeFailoverPSPKeys("payment_failover.failover_psp_keys", in.FailoverPSPKeys, false)
	if err != nil {
		return nil, err
	}

	if len(in.Rules) > MaxFailoverRules {
		return nil, fmt.Errorf("payment_failover.rules: at most %d rules", MaxFailoverRules)
	}
	var rules []billing.PaymentFailoverRule
	if len(in.Rules) > 0 {
		rules = make([]billing.PaymentFailoverRule, 0, len(in.Rules))
		catchAll := -1
		for i, rule := range in.Rules {
			if catchAll >= 0 {
				return nil, fmt.Errorf("payment_failover.rules[%d] is unreachable: rule %d matches everything", i, catchAll)
			}
			match, err := normalizeRoutingMatch(i, rule.Match)
			if err != nil {
				return nil, fmt.Errorf("payment_failover.rules: %w", err)
			}
			ruleKeys, err := normalizeFailoverPSPKeys(fmt.Sprintf("payment_failover.rules[%d].failover_psp_keys", i), rule.FailoverPSPKeys, true)
			if err != nil {
				return nil, err
			}
			if match.IsCatchAll() {
				catchAll = i
			}
			rules = append(rules, billing.PaymentFailoverRule{
				Match:           match,
				FailoverPSPKeys: ruleKeys,
			})
		}
	}

	var reasons []billing.DeclineReason
	if len(in.CascadeReasons) > 0 {
		seen := make(map[billing.DeclineReason]struct{}, len(in.CascadeReasons))
		reasons = make([]billing.DeclineReason, 0, len(in.CascadeReasons))
		for _, r := range in.CascadeReasons {
			norm := billing.DeclineReason(strings.ToLower(strings.TrimSpace(string(r))))
			if _, dup := seen[norm]; dup {
				return nil, fmt.Errorf("payment_failover.cascade_reasons repeats %q", norm)
			}
			seen[norm] = struct{}{}
			reasons = append(reasons, norm)
		}
		if err := decline.ValidateFailoverReasons(reasons); err != nil {
			return nil, fmt.Errorf("payment_failover.cascade_reasons: %w", err)
		}
	}

	breaker, err := normalizeCircuitBreaker(in.CircuitBreaker)
	if err != nil {
		return nil, err
	}

	return &models.PaymentFailoverConfiguration{
		Enabled:                  in.Enabled,
		MaxHops:                  maxHops,
		FailoverPSPKeys:          keys,
		Rules:                    rules,
		CascadeReasons:           reasons,
		CascadeInsufficientFunds: in.CascadeInsufficientFunds,
		AllowMIT:                 in.AllowMIT,
		CircuitBreaker:           breaker,
	}, nil
}

func normalizeFailoverPSPKeys(path string, raw []string, requireNonEmpty bool) ([]string, error) {
	if len(raw) == 0 {
		if requireNonEmpty {
			return nil, fmt.Errorf("%s must name at least one PSP key", path)
		}
		return nil, nil
	}
	if len(raw) > MaxFailoverPSPKeys {
		return nil, fmt.Errorf("%s: at most %d PSP keys", path, MaxFailoverPSPKeys)
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		key := strings.ToLower(strings.TrimSpace(item))
		if !checkoutFallbackPSPKey.MatchString(key) {
			return nil, fmt.Errorf("%s: invalid PSP key %q", path, item)
		}
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("%s repeats %q", path, key)
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out, nil
}

func normalizeCircuitBreaker(in *billing.PSPCircuitBreakerSettings) (models.PSPCircuitBreakerConfiguration, error) {
	out := models.PSPCircuitBreakerConfiguration{
		WindowSeconds:    int(psphealth.DefaultWindow / time.Second),
		MinSamples:       psphealth.DefaultMinSamples,
		ErrorRatePercent: psphealth.DefaultErrorRatePercent,
		CooldownSeconds:  int(psphealth.DefaultCooldown / time.Second),
	}
	if in == nil {
		return out, nil
	}
	out.Enabled = in.Enabled
	if in.WindowSeconds != 0 {
		if in.WindowSeconds < minBreakerWindowSeconds || in.WindowSeconds > maxBreakerWindowSeconds {
			return out, fmt.Errorf("payment_failover.circuit_breaker.window_seconds must be between %d and %d", minBreakerWindowSeconds, maxBreakerWindowSeconds)
		}
		out.WindowSeconds = in.WindowSeconds
	}
	if in.MinSamples != 0 {
		if in.MinSamples < minBreakerSamples || in.MinSamples > maxBreakerSamples {
			return out, fmt.Errorf("payment_failover.circuit_breaker.min_samples must be between %d and %d", minBreakerSamples, maxBreakerSamples)
		}
		out.MinSamples = in.MinSamples
	}
	if in.ErrorRatePercent != 0 {
		if in.ErrorRatePercent < minBreakerErrorRatePct || in.ErrorRatePercent > maxBreakerErrorRatePct {
			return out, fmt.Errorf("payment_failover.circuit_breaker.error_rate_percent must be between %d and %d", minBreakerErrorRatePct, maxBreakerErrorRatePct)
		}
		out.ErrorRatePercent = in.ErrorRatePercent
	}
	if in.CooldownSeconds != 0 {
		if in.CooldownSeconds < minBreakerCooldownSeconds || in.CooldownSeconds > maxBreakerCooldownSeconds {
			return out, fmt.Errorf("payment_failover.circuit_breaker.cooldown_seconds must be between %d and %d", minBreakerCooldownSeconds, maxBreakerCooldownSeconds)
		}
		out.CooldownSeconds = in.CooldownSeconds
	}
	return out, nil
}

// CheckPaymentFailoverPSPs refuses any failover PSP key that does not match a
// declared PSP of the merchant.
func CheckPaymentFailoverPSPs(cfg *models.PaymentFailoverConfiguration, declared []string) error {
	if cfg == nil {
		return nil
	}
	keys := make(map[string]bool, len(declared))
	for _, key := range declared {
		keys[strings.ToLower(strings.TrimSpace(key))] = true
	}
	refuse := func(path, name string) error {
		known := "none"
		if len(keys) > 0 {
			known = strings.Join(slices.Sorted(maps.Keys(keys)), ", ")
		}
		return fmt.Errorf("%s: %q is not a PSP key of the merchant (declared: %s)", path, name, known)
	}
	for _, key := range cfg.FailoverPSPKeys {
		if !keys[key] {
			return refuse("payment_failover.failover_psp_keys", key)
		}
	}
	for i, rule := range cfg.Rules {
		path := fmt.Sprintf("payment_failover.rules[%d].failover_psp_keys", i)
		for _, key := range rule.FailoverPSPKeys {
			if !keys[key] {
				return refuse(path, key)
			}
		}
	}
	return nil
}

// FailoverPolicyOf converts validated failover configuration into the decline
// classifier's FailoverPolicy.
func FailoverPolicyOf(cfg *models.PaymentFailoverConfiguration) decline.FailoverPolicy {
	if cfg == nil {
		return decline.FailoverPolicy{}
	}
	return decline.FailoverPolicy{
		CascadeReasons:           cfg.CascadeReasons,
		CascadeInsufficientFunds: cfg.CascadeInsufficientFunds,
	}
}

// BreakerConfigOf converts validated failover configuration into a
// psphealth.BreakerConfig.
func BreakerConfigOf(cfg *models.PaymentFailoverConfiguration) psphealth.BreakerConfig {
	if cfg == nil || !cfg.CircuitBreaker.Enabled {
		return psphealth.BreakerConfig{}
	}
	return psphealth.BreakerConfig{
		Enabled:          true,
		Window:           time.Duration(cfg.CircuitBreaker.WindowSeconds) * time.Second,
		MinSamples:       cfg.CircuitBreaker.MinSamples,
		ErrorRatePercent: cfg.CircuitBreaker.ErrorRatePercent,
		Cooldown:         time.Duration(cfg.CircuitBreaker.CooldownSeconds) * time.Second,
		MaxCooldown:      psphealth.DefaultMaxCooldown,
	}.Normalized()
}
