package merchantconfig

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
)

const (
	// MaxCheckoutFallbacks bounds both the number of fallback rules and the
	// number of primary PSP keys each rule may name.
	MaxCheckoutFallbacks = 8
	// MaxCheckoutFallbackFailures bounds checkout.fallbacks.<key>.after_failures.
	MaxCheckoutFallbackFailures = 100
)

var checkoutFallbackPSPKey = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// NormalizeCheckoutFallbacks validates checkout.fallbacks and returns it in
// canonical lowercased form.
func NormalizeCheckoutFallbacks(in map[string]billing.CheckoutFallback) (map[string]billing.CheckoutFallback, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > MaxCheckoutFallbacks {
		return nil, fmt.Errorf("checkout.fallbacks: at most %d entries", MaxCheckoutFallbacks)
	}
	out := make(map[string]billing.CheckoutFallback, len(in))
	for _, rawKey := range slices.Sorted(maps.Keys(in)) {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		if !checkoutFallbackPSPKey.MatchString(key) {
			return nil, fmt.Errorf("checkout.fallbacks: invalid PSP key %q", rawKey)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("checkout.fallbacks: %q is listed twice", key)
		}
		rule := in[rawKey]
		if rule.AfterFailures < 1 || rule.AfterFailures > MaxCheckoutFallbackFailures {
			return nil, fmt.Errorf("checkout.fallbacks.%s.after_failures must be between 1 and %d", key, MaxCheckoutFallbackFailures)
		}
		if len(rule.For) == 0 || len(rule.For) > MaxCheckoutFallbacks {
			return nil, fmt.Errorf("checkout.fallbacks.%s.for must name 1 to %d PSPs", key, MaxCheckoutFallbacks)
		}
		primaries := make([]string, 0, len(rule.For))
		seen := make(map[string]struct{}, len(rule.For))
		for _, rawPrimary := range rule.For {
			primary := strings.ToLower(strings.TrimSpace(rawPrimary))
			if !checkoutFallbackPSPKey.MatchString(primary) {
				return nil, fmt.Errorf("checkout.fallbacks.%s.for: invalid PSP key %q", key, rawPrimary)
			}
			if primary == key {
				return nil, fmt.Errorf("checkout.fallbacks.%s.for cannot name itself", key)
			}
			if _, dup := seen[primary]; dup {
				return nil, fmt.Errorf("checkout.fallbacks.%s.for repeats %q", key, primary)
			}
			seen[primary] = struct{}{}
			primaries = append(primaries, primary)
		}
		out[key] = billing.CheckoutFallback{
			For:           primaries,
			AfterFailures: rule.AfterFailures,
		}
	}
	if err := checkCheckoutFallbackCycles(out); err != nil {
		return nil, err
	}
	return out, nil
}

// CheckCheckoutFallbackPSPs refuses a checkout.fallbacks rule or primary that
// names none of declared, the merchant's PSP keys: a rule matches PSP keys,
// so a typo or a rail's name would silently never apply.
func CheckCheckoutFallbackPSPs(rules map[string]billing.CheckoutFallback, declared []string) error {
	if len(rules) == 0 {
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
		return fmt.Errorf("%s: %q is not a PSP key of the merchant (declared: %s); fallbacks name PSP keys, not rails", path, name, known)
	}
	for _, rawKey := range slices.Sorted(maps.Keys(rules)) {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		if !keys[key] {
			return refuse("checkout.fallbacks", key)
		}
		for _, primary := range rules[rawKey].For {
			if primary = strings.ToLower(strings.TrimSpace(primary)); !keys[primary] {
				return refuse("checkout.fallbacks."+key+".for", primary)
			}
		}
	}
	return nil
}

// checkCheckoutFallbackCycles rejects any directed cycle across fallback rules
// (e.g. a -> b -> a or a -> b -> c -> a), which would otherwise mutually hide
// every option in the cycle at 0 failures.
func checkCheckoutFallbackCycles(rules map[string]billing.CheckoutFallback) error {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	state := make(map[string]int, len(rules))
	var visit func(node string) error
	visit = func(node string) error {
		state[node] = visiting
		for _, primary := range rules[node].For {
			if _, hasRule := rules[primary]; !hasRule {
				continue
			}
			switch state[primary] {
			case visiting:
				return fmt.Errorf("checkout.fallbacks: cycle involving %q and %q", node, primary)
			case unvisited:
				if err := visit(primary); err != nil {
					return err
				}
			}
		}
		state[node] = visited
		return nil
	}
	for _, key := range slices.Sorted(maps.Keys(rules)) {
		if state[key] == unvisited {
			if err := visit(key); err != nil {
				return err
			}
		}
	}
	return nil
}

// CheckoutFallbacks returns the merchant's validated checkout fallback rules;
// nil when none are configured or no configuration is bound.
func (s *Store) CheckoutFallbacks(ctx context.Context) (map[string]billing.CheckoutFallback, error) {
	settings, err := s.Settings(ctx)
	if errors.Is(err, ErrNoSettings) {
		return nil, nil
	}
	return settings.Config.CheckoutFallbacks, err
}
