package subscriptions

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
)

func TestPeriodSpanClampsMonthEndWithoutDrift(t *testing.T) {
	oneMonth := 1
	sub := &models.Subscription{
		Price: &models.Price{BillingIntervalMonths: &oneMonth},
	}

	// Mar 31 - 1 calendar month = Feb 28 (31 days), NOT Mar 3 (28 days from AddDate).
	mar31 := time.Date(2026, time.March, 31, 0, 0, 0, 0, time.UTC)
	require.Equal(t, 31*24*time.Hour, periodSpan(sub, nil, mar31))

	// Leap year: Mar 31 2028 - 1 calendar month = Feb 29 2028 (31 days).
	mar31Leap := time.Date(2028, time.March, 31, 0, 0, 0, 0, time.UTC)
	require.Equal(t, 31*24*time.Hour, periodSpan(sub, nil, mar31Leap))
}
