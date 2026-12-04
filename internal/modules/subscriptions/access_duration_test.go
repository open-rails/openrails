package subscriptions

import (
	"testing"
	"time"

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
