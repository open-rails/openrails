package collection

import (
	"fmt"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
)

// PolicyOf converts and validates a declared dunning policy. Nil is the
// built-in policy; a policy keeps the built-in tiers, transient ladder and
// customer retries it does not declare. An empty ladder is none.
func PolicyOf(declared *billing.DunningPolicy) (Policy, error) {
	if declared == nil {
		return DefaultPolicy, nil
	}
	p := Policy{CustomerRetries: DefaultCustomerRetries}
	switch declared.RetryStrategy {
	case "", billing.DunningRetryStrategyFixed:
	case billing.DunningRetryStrategySmart:
		p.Strategy = billing.DunningRetryStrategySmart
	default:
		return Policy{}, fmt.Errorf("dunning_policy: retry_strategy must be %q or %q", billing.DunningRetryStrategyFixed, billing.DunningRetryStrategySmart)
	}
	if declared.CustomerRetries != nil {
		p.CustomerRetries = *declared.CustomerRetries
	}
	for _, t := range declared.Tiers {
		if t.MaxCycleHours < 0 || t.MaxCycleHours > syntax.MaxDurationHours {
			return Policy{}, fmt.Errorf("dunning_policy: max_cycle_hours must be between 0 and %d", syntax.MaxDurationHours)
		}
		tier := Tier{MaxCycle: time.Duration(t.MaxCycleHours) * time.Hour}
		for _, h := range t.RetryAfterHours {
			if h <= 0 || h > syntax.MaxDurationHours {
				return Policy{}, fmt.Errorf("dunning_policy: retry_after_hours must be between 1 and %d", syntax.MaxDurationHours)
			}
			tier.Offsets = append(tier.Offsets, time.Duration(h)*time.Hour)
		}
		p.Tiers = append(p.Tiers, tier)
	}
	if len(declared.Tiers) == 0 {
		p.Tiers = DefaultPolicy.Tiers
	}
	if declared.TransientRetryMinutes == nil {
		if p.IsSmart() {
			p.Transient = SmartTransientLadder
		} else {
			p.Transient = TransientLadder
		}
	} else {
		for _, m := range *declared.TransientRetryMinutes {
			if m < 1 || m > 720 {
				return Policy{}, fmt.Errorf("dunning_policy: transient retries run between 1 minute and 12 hours after the attempt")
			}
			p.Transient = append(p.Transient, time.Duration(m)*time.Minute)
		}
	}
	switch declared.AccessDuringDunning {
	case "", billing.DunningAccessKeep:
	case billing.DunningAccessSuspend:
		p.SuspendAccess = true
	default:
		return Policy{}, fmt.Errorf("dunning_policy: access_during_dunning must be %q or %q", billing.DunningAccessKeep, billing.DunningAccessSuspend)
	}
	switch declared.AccessWhileRenewalHeld {
	case "", billing.DunningAccessKeep:
	case billing.DunningAccessSuspend:
		p.SuspendWhenHeld = true
	default:
		return Policy{}, fmt.Errorf("dunning_policy: access_while_renewal_held must be %q or %q", billing.DunningAccessKeep, billing.DunningAccessSuspend)
	}
	if err := p.Validate(); err != nil {
		return Policy{}, fmt.Errorf("dunning_policy: %w", err)
	}
	return p, nil
}
