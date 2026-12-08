package messages

import (
	"fmt"
	"maps"
	"slices"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// Check validates a merchant's messages document: default_locale is a valid
// BCP-47 tag when set, each event type it names is one a message can be about,
// and lead_days is bounded and set only on supported reminder types.
func Check(s billing.MessageSettings) error {
	if _, err := parseLocale(s.DefaultLocale); err != nil {
		return fmt.Errorf("default_locale: %w", err)
	}
	for _, kind := range slices.Sorted(maps.Keys(s.Events)) {
		if !Known(kind) {
			return fmt.Errorf("events.%s: not an event type a message can be about", kind)
		}
		ev := s.Events[kind]
		if ev.LeadDays != nil {
			if kind != string(models.NotificationSubscriptionRenewalUpcoming) {
				return fmt.Errorf("events.%s.lead_days: only supported for %s", kind, models.NotificationSubscriptionRenewalUpcoming)
			}
			if *ev.LeadDays < 1 || *ev.LeadDays > subscriptions.MaxRenewalReminderLeadDays {
				return fmt.Errorf("events.%s.lead_days: must be between 1 and %d", kind, subscriptions.MaxRenewalReminderLeadDays)
			}
		}
	}
	return nil
}
