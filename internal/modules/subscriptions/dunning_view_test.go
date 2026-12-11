package subscriptions

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
)

func TestDunningOf_NMIScheduleRespectsThreeDayCutoff(t *testing.T) {
	t.Parallel()

	periodStart := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	sub := &models.Subscription{
		ID:               uuid.New(),
		Status:           models.StatusPastDue,
		Rail:             models.RailNMI,
		CollectionPolicy: models.CollectionPolicyNMISchedule,
	}

	// Next retry 2 days before NMI's next scheduled rebill: 0 retries shown.
	nearNext := periodEnd.Add(-48 * time.Hour)
	view, err := dunningOf(collection.DefaultPolicy, sub, collection.Case{
		InvoiceID:     uuid.New(),
		Due:           periodStart,
		PeriodStart:   periodStart,
		PeriodEnd:     periodEnd,
		Renewal:       true,
		Declines:      1,
		NextAttemptAt: &nearNext,
	}, true, nil)
	require.NoError(t, err)
	require.Nil(t, view.NextRetryAt)
	require.NotNil(t, view.RetriesLeft)
	require.Equal(t, 0, *view.RetriesLeft)
	require.Nil(t, view.FinalRetryAt)

	// Next retry 5 days before NMI's next scheduled rebill (Feb 24):
	// Feb 24 (+2d -> Feb 26 at cutoff, excluded), so 1 retry left with final = Feb 24.
	fiveDaysBefore := periodEnd.Add(-5 * 24 * time.Hour)
	view, err = dunningOf(collection.DefaultPolicy, sub, collection.Case{
		InvoiceID:     uuid.New(),
		Due:           periodStart,
		PeriodStart:   periodStart,
		PeriodEnd:     periodEnd,
		Renewal:       true,
		Declines:      1,
		NextAttemptAt: &fiveDaysBefore,
	}, true, nil)
	require.NoError(t, err)
	require.NotNil(t, view.NextRetryAt)
	require.True(t, view.NextRetryAt.Equal(fiveDaysBefore))
	require.NotNil(t, view.RetriesLeft)
	require.Equal(t, 1, *view.RetriesLeft)
	require.NotNil(t, view.FinalRetryAt)
	require.True(t, view.FinalRetryAt.Equal(fiveDaysBefore))
}
