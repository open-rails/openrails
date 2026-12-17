package collection

import (
	"fmt"

	"github.com/open-rails/openrails/billing"
)

// PolicyOf converts and validates a declared dunning policy. Nil is the
// built-in automatic smart policy; retry tiers and transient backoff are
// always OpenRails's built-in smart schedule.
func PolicyOf(declared *billing.DunningPolicy) (Policy, error) {
	if declared == nil {
		return DefaultPolicy, nil
	}
	p := DefaultPolicy
	if declared.CustomerRetries != nil {
		p.CustomerRetries = *declared.CustomerRetries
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
