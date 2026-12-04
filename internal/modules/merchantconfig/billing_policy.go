package merchantconfig

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// Billing-policy shape. ONE validator serves both declaration paths, the
// merchant document and the configuration API, so a policy that boots cannot
// be a policy the API would have refused, and vice versa. It REJECTS rather
// than repairs, because a silently-dropped limit is a spend cap nobody chose.

// Policy is a merchant's billing policy, validated: its terms for every
// customer and its levels, in list order.
type Policy struct {
	Base   models.BillingPolicy
	Levels []PolicyLevel
}

// PolicyLevel is the terms of the customers in Tier, or holding
// Entitlement.
type PolicyLevel struct {
	Tier, Entitlement string
	Terms             models.BillingPolicy
}

// For is the billing policy of a customer in tier (in the request's
// currency) holding the entitlements holds reports (nil: none): the base
// terms, then each level it qualifies for in list order, a later one winning
// field by field.
func (p Policy) For(tier string, holds func(string) bool) models.BillingPolicy {
	out := p.Base
	for _, level := range p.Levels {
		if level.Tier != "" && level.Tier == tier || level.Entitlement != "" && holds != nil && holds(level.Entitlement) {
			out = out.Over(level.Terms)
		}
	}
	return out
}

// Entitlements are the entitlements the policy's levels match: what a
// resolver needs to know a customer holds. None needs no lookup.
func (p Policy) Entitlements() []string {
	var out []string
	for _, level := range p.Levels {
		if level.Entitlement != "" && !slices.Contains(out, level.Entitlement) {
			out = append(out, level.Entitlement)
		}
	}
	return out
}

// GraceDays are every delinquency grace the policy sets.
func (p Policy) GraceDays() []int {
	var out []int
	for _, terms := range append([]models.BillingPolicy{p.Base}, p.levelTerms()...) {
		if terms.DelinquencyGraceDays != nil {
			out = append(out, *terms.DelinquencyGraceDays)
		}
	}
	return out
}

func (p Policy) levelTerms() []models.BillingPolicy {
	out := make([]models.BillingPolicy, 0, len(p.Levels))
	for _, level := range p.Levels {
		out = append(out, level.Terms)
	}
	return out
}

// NormalizeBillingPolicy validates a merchant's billing policy. A level's tier
// is a declared trust tier or one staff assign.
func NormalizeBillingPolicy(in *billing.BillingPolicy) (Policy, error) {
	if in == nil {
		return Policy{}, nil
	}
	currency, err := normalizePolicyCurrency("billing_policy", "policy_currency", string(in.PolicyCurrency))
	if err != nil {
		return Policy{}, err
	}
	out := Policy{}
	if out.Base, err = normalizePolicyTerms("billing_policy", in.BillingPolicyTerms, currency); err != nil {
		return Policy{}, err
	}
	for i, level := range in.Levels {
		label := fmt.Sprintf("billing_policy.levels[%d]", i)
		tier, entitlement := strings.TrimSpace(level.Tier), strings.TrimSpace(level.Entitlement)
		switch {
		case (tier == "") == (entitlement == ""):
			return Policy{}, fmt.Errorf("%s names exactly one of tier and entitlement", label)
		case len(tier) > maxTrustTierBytes:
			return Policy{}, fmt.Errorf("%s.tier exceeds %d bytes", label, maxTrustTierBytes)
		case entitlement != "":
			keys, err := syntax.NormalizeProductEntitlements([]string{entitlement})
			if err != nil {
				return Policy{}, fmt.Errorf("%s: entitlement: %w", label, err)
			}
			entitlement = keys[0]
		}
		terms, err := normalizePolicyTerms(label, level.BillingPolicyTerms, currency)
		if err != nil {
			return Policy{}, err
		}
		out.Levels = append(out.Levels, PolicyLevel{Tier: tier, Entitlement: entitlement, Terms: terms})
	}
	if err := graceWindowLengths(append([]models.BillingPolicy{out.Base}, out.levelTerms()...)); err != nil {
		return Policy{}, err
	}
	return out, nil
}

// maxGraceSeconds is the longest a grace window runs: a pricing period's
// longest, so postings read its failures as long as a period's usage.
const maxGraceSeconds = int64(retention.MaxPricingPeriod / time.Second)

// graceWindowLengths refuses grace windows whose lengths do not nest across
// a policy's base and levels, or run longer than a pricing period: each
// window_seconds divides every longer one, and a key keeps one length. A
// customer holds one level at a time and moves between them, so its windows
// over time are all of these; nested, each failure past a shorter window's
// grace is charged once in the longer one that holds it, whenever the
// postings run.
func graceWindowLengths(terms []models.BillingPolicy) error {
	lengths := map[string]int64{}
	var all []int64
	for _, t := range terms {
		for _, w := range t.BadSpendWindows {
			if w.WindowSeconds > maxGraceSeconds {
				return fmt.Errorf("billing_policy: bad_spend_windows key %q has window_seconds %d: a grace window is at most %d, the longest a pricing period runs", w.Key, w.WindowSeconds, maxGraceSeconds)
			}
			if was, ok := lengths[w.Key]; ok && was != w.WindowSeconds {
				return fmt.Errorf("billing_policy: bad_spend_windows key %q has window_seconds %d and %d: a key keeps one length", w.Key, was, w.WindowSeconds)
			}
			lengths[w.Key] = w.WindowSeconds
			all = append(all, w.WindowSeconds)
		}
	}
	slices.Sort(all)
	all = slices.Compact(all)
	for i := 1; i < len(all); i++ {
		if all[i]%all[i-1] != 0 {
			return fmt.Errorf("billing_policy: bad_spend_windows lengths must nest: window_seconds %d does not divide %d", all[i-1], all[i])
		}
	}
	return nil
}

// normalizePolicyTerms validates one set of a policy's terms, in the
// policy's currency.
func normalizePolicyTerms(label string, in billing.BillingPolicyTerms, currency string) (models.BillingPolicy, error) {
	out := models.BillingPolicy{PolicyCurrency: currency}
	// An amount is in one currency: the policy's amounts name it.
	if currency == "" && (in.OutstandingCapAmount != nil || in.CollectionThresholdAmount != nil || in.DelinquencyAmountFloor != nil) {
		return out, fmt.Errorf("%s: its amounts are in billing_policy.policy_currency, which it names", label)
	}
	for _, amount := range []struct {
		name  string
		value *int64
	}{{"outstanding_cap_amount", in.OutstandingCapAmount}, {"collection_threshold_amount", in.CollectionThresholdAmount}, {"delinquency_amount_floor", in.DelinquencyAmountFloor}} {
		if amount.value != nil && *amount.value < 0 {
			return out, fmt.Errorf("%s: %s must be non-negative", label, amount.name)
		}
	}
	out.OutstandingCapAmount = in.OutstandingCapAmount
	out.CollectionThresholdAmount = in.CollectionThresholdAmount
	out.DelinquencyAmountFloor = in.DelinquencyAmountFloor
	if in.DelinquencyGraceDays != nil {
		if *in.DelinquencyGraceDays < 0 || *in.DelinquencyGraceDays > maxSettingDays {
			return out, fmt.Errorf("%s: delinquency_grace_days must be 0 to %d days", label, maxSettingDays)
		}
		out.DelinquencyGraceDays = in.DelinquencyGraceDays
	}
	// A nil list is null on the wire, and defers as it does.
	if in.BadSpendWindows != nil && *in.BadSpendWindows != nil {
		windows, err := NormalizeBudgetWindows(label, "bad_spend_windows", budgetWindows(*in.BadSpendWindows))
		if err != nil {
			return out, err
		}
		out.BadSpendWindows = append([]models.BudgetWindowPolicy{}, windows...)
	}
	return out, nil
}

// NormalizeBudgetWindows validates the shared merchant money-window shape.
func NormalizeBudgetWindows(label, field string, in []models.BudgetWindowPolicy) ([]models.BudgetWindowPolicy, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]models.BudgetWindowPolicy, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for i, w := range in {
		key := strings.TrimSpace(w.Key)
		if key == "" {
			return nil, fmt.Errorf("%s: %s[%d].key is required", label, field, i)
		}
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("%s: %s repeats key %q", label, field, key)
		}
		seen[key] = struct{}{}
		if w.WindowSeconds <= 0 || w.WindowSeconds > math.MaxInt64/int64(time.Second) {
			return nil, fmt.Errorf("%s: %s[%d].window_seconds must be positive and representable as a duration", label, field, i)
		}
		if w.Limit < 0 {
			return nil, fmt.Errorf("%s: %s[%d].limit must be non-negative", label, field, i)
		}
		currency, err := normalizePolicyCurrency(label, fmt.Sprintf("%s[%d].currency", field, i), w.Currency)
		if err != nil {
			return nil, err
		}
		if currency == "" {
			return nil, fmt.Errorf("%s: %s[%d].currency is required: a window's limit is in one currency", label, field, i)
		}
		out = append(out, models.BudgetWindowPolicy{Key: key, WindowSeconds: w.WindowSeconds, Limit: w.Limit, Currency: currency})
	}
	return out, nil
}

func normalizePolicyCurrency(label, field, value string) (string, error) {
	value = strings.ToUpper(strings.TrimSpace(value))
	if value == "" {
		return "", nil
	}
	if err := moneyutil.ValidateCurrency(value); err != nil {
		return "", fmt.Errorf("%s: %s invalid: %w", label, field, err)
	}
	return value, nil
}
