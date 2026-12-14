package subscriptionderive

import (
	"fmt"

	"github.com/open-rails/openrails/internal/db/models"
)

// ValidateDerivedInvariants verifies every lifecycle CHECK constraint enforced
// on billing.subscriptions so no derived projection can violate database
// invariants.
func ValidateDerivedInvariants(d DerivedSubscription) error {
	// subscriptions_status_check
	switch d.Status {
	case models.StatusActive, models.StatusPastDue, models.StatusEnded:
	default:
		return fmt.Errorf("subscriptions_status_check: invalid status %q", d.Status)
	}

	// subscriptions_cancel_at_period_end_check
	if d.CancelAtPeriodEnd {
		if d.Status != models.StatusActive ||
			d.CanceledAt == nil ||
			d.EndReason == nil ||
			d.EndedAt != nil ||
			d.CurrentPeriodEndsAt == nil {
			return fmt.Errorf("subscriptions_cancel_at_period_end_check: cancel_at_period_end requires status=active, canceled_at!=nil, end_reason!=nil, ended_at==nil, current_period_ends_at!=nil")
		}
	}

	// subscriptions_end_reason_check
	if d.Status == models.StatusEnded || d.CancelAtPeriodEnd {
		if d.EndReason == nil || !validEndReason(*d.EndReason) {
			return fmt.Errorf("subscriptions_end_reason_check: ended or canceling subscription requires valid end_reason, got %v", d.EndReason)
		}
	} else if d.EndReason != nil {
		return fmt.Errorf("subscriptions_end_reason_check: live non-canceling subscription must have nil end_reason, got %q", *d.EndReason)
	}

	// subscriptions_canceled_ended_check
	if d.Status == models.StatusEnded && d.EndedAt == nil && d.ProviderReadAt != nil {
		return fmt.Errorf("subscriptions_canceled_ended_check: ended subscription with provider_read_at requires ended_at")
	}

	// subscriptions_ended_requires_ended_at_check
	if d.Status == models.StatusEnded && d.EndedAt == nil && (d.ProviderReadAt != nil || d.CollectionPolicy == models.CollectionPolicyEngine) {
		return fmt.Errorf("subscriptions_ended_requires_ended_at_check: ended subscription requires ended_at unless unread non-engine")
	}

	// subscriptions_ended_not_before_canceled_check
	if d.EndedAt != nil && d.CanceledAt != nil && d.EndedAt.Before(*d.CanceledAt) {
		return fmt.Errorf("subscriptions_ended_not_before_canceled_check: ended_at (%s) before canceled_at (%s)", d.EndedAt.UTC(), d.CanceledAt.UTC())
	}

	// subscriptions_past_due_has_period_end_check
	if d.Status == models.StatusPastDue && d.CurrentPeriodEndsAt == nil {
		return fmt.Errorf("subscriptions_past_due_has_period_end_check: past_due subscription requires current_period_ends_at")
	}

	// subscriptions_valid_period_check
	if d.CurrentPeriodStartsAt != nil && d.CurrentPeriodEndsAt != nil && !d.CurrentPeriodStartsAt.Before(*d.CurrentPeriodEndsAt) {
		return fmt.Errorf("subscriptions_valid_period_check: current_period_starts_at (%s) must be before current_period_ends_at (%s)", d.CurrentPeriodStartsAt.UTC(), d.CurrentPeriodEndsAt.UTC())
	}

	// subscriptions_started_check
	if d.StartedAt == nil && d.ProviderReadAt != nil {
		return fmt.Errorf("subscriptions_started_check: provider_read_at set requires started_at")
	}

	// subscriptions_stop_pending_canceled_check
	if d.DeletionScheduledAt != nil && d.Status != models.StatusEnded && !d.CancelAtPeriodEnd {
		return fmt.Errorf("subscriptions_stop_pending_canceled_check: deletion_scheduled_at requires status=ended or cancel_at_period_end")
	}

	// dunning_state consistency
	if d.Status != models.StatusPastDue {
		if d.DunningState != nil {
			return fmt.Errorf("dunning_state must be nil when status=%q, got %q", d.Status, *d.DunningState)
		}
	} else if d.DunningState != nil {
		switch *d.DunningState {
		case models.DunningStateRetrying,
			models.DunningStateAwaitingMethod,
			models.DunningStateResumedBacklog,
			models.DunningStateIssuerDeferred:
		default:
			return fmt.Errorf("invalid dunning_state %q", *d.DunningState)
		}
	}

	// subscriptions_engine_binding_check
	if d.CollectionPolicy == models.CollectionPolicyEngine {
		switch d.Rail {
		case models.RailNMI, models.RailStripe:
			if d.RailSubscriptionID != "" {
				return fmt.Errorf("subscriptions_engine_binding_check: engine %s subscription must have empty rail_subscription_id, got %q", d.Rail, d.RailSubscriptionID)
			}
		case models.RailSolana:
		default:
			if d.Rail != "" {
				return fmt.Errorf("subscriptions_engine_binding_check: unsupported engine rail %q", d.Rail)
			}
		}
	}

	// subscriptions_calendar_anchor_check
	if d.CalendarAnchorAt != nil && d.CollectionPolicy != models.CollectionPolicyEngine {
		return fmt.Errorf("subscriptions_calendar_anchor_check: calendar_anchor_at only allowed on engine collection_policy")
	}

	// subscriptions_provider_access_choice_check
	if d.ProviderAccessDefaultSnapshot && d.AccessDurationHoursSnapshot != nil {
		return fmt.Errorf("subscriptions_provider_access_choice_check: provider_access_default_snapshot requires nil access_duration_hours_snapshot")
	}

	return nil
}

func validEndReason(r models.EndReason) bool {
	switch r {
	case models.EndReasonUser,
		models.EndReasonMerchant,
		models.EndReasonDunningExhausted,
		models.EndReasonUnpaidCutoff,
		models.EndReasonProviderEnded,
		models.EndReasonChargeback,
		models.EndReasonRefund,
		models.EndReasonUpgrade,
		models.EndReasonAbandoned,
		models.EndReasonUnknown:
		return true
	default:
		return false
	}
}
