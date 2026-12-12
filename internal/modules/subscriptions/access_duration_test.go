package subscriptions

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/models"
)

// A calendar period's span counts back whole months, clamped at month end:
// the month before March 31 starts February 28 (29 in a leap year).
func TestPeriodSpanCountsBackCalendarMonths(t *testing.T) {
	monthly := 1
	sub := &models.Subscription{Price: &models.Price{BillingIntervalMonths: &monthly}}
	for _, year := range []int{2026, 2028} {
		end := time.Date(year, time.March, 31, 0, 0, 0, 0, time.UTC)
		if got := periodSpan(sub, nil, end); got != 31*24*time.Hour {
			t.Fatalf("the month ending %s spans %s, want 31 days", end.Format(time.DateOnly), got)
		}
	}
}

func TestCalendarAnchoredPrimaryAccessUsesPeriodEnd(t *testing.T) {
	start := time.Date(2027, time.January, 31, 12, 0, 0, 0, time.UTC)
	end := time.Date(2027, time.February, 28, 12, 0, 0, 0, time.UTC)
	sub := &models.Subscription{
		ID:                    uuid.New(),
		CustomerID:            uuid.New(),
		ProductID:             uuid.New(),
		CalendarAnchorAt:      &start,
		CurrentPeriodStartsAt: &start,
		CurrentPeriodEndsAt:   &end,
	}

	if got := subscriptionAccessEnd(sub, &start); got == nil || !got.Equal(end) {
		t.Fatalf("subscriptionAccessEnd = %v, want %v", got, end)
	}
	grant := subscriptionAccessForPeriod(sub, start, &end)
	if grant.Indefinite || grant.EndsAt == nil || !grant.EndsAt.Equal(end) {
		t.Fatalf("subscriptionAccessForPeriod = (ends=%v indefinite=%v), want (ends=%v indefinite=false)", grant.EndsAt, grant.Indefinite, end)
	}
	unknownStart := subscriptionAccessFrom(sub, nil, &end)
	if unknownStart.Indefinite || !unknownStart.StartUnknown || unknownStart.EndsAt == nil || !unknownStart.EndsAt.Equal(end) {
		t.Fatalf("subscriptionAccessFrom = (ends=%v indefinite=%v startUnknown=%v), want (ends=%v indefinite=false startUnknown=true)", unknownStart.EndsAt, unknownStart.Indefinite, unknownStart.StartUnknown, end)
	}
}
