package converge

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestDuplicateMatchCoversMultiItemProductsAndTierGroups(t *testing.T) {
	cust := uuid.New()
	prodPrimaryA := uuid.New()
	prodPrimaryB := uuid.New()
	prodAddon := uuid.New()
	prodOther := uuid.New()

	a := gen.ConDuplicateSubscriptionsRow{
		ID:                uuid.New(),
		CustomerID:        cust,
		ProductID:         prodPrimaryA,
		CoveredProductIds: []uuid.UUID{prodPrimaryA, prodAddon},
		CoveredTierGroups: []string{"addon-tier"},
	}
	bSameAddonProduct := gen.ConDuplicateSubscriptionsRow{
		ID:                uuid.New(),
		CustomerID:        cust,
		ProductID:         prodAddon,
		CoveredProductIds: []uuid.UUID{prodAddon},
	}
	bSameAddonTier := gen.ConDuplicateSubscriptionsRow{
		ID:                uuid.New(),
		CustomerID:        cust,
		ProductID:         prodPrimaryB,
		CoveredProductIds: []uuid.UUID{prodPrimaryB},
		CoveredTierGroups: []string{"addon-tier"},
	}
	bUnrelated := gen.ConDuplicateSubscriptionsRow{
		ID:                uuid.New(),
		CustomerID:        cust,
		ProductID:         prodOther,
		CoveredProductIds: []uuid.UUID{prodOther},
		CoveredTierGroups: []string{"other-tier"},
	}

	require.Equal(t, "customer", duplicateMatch(a, bSameAddonProduct))
	require.Equal(t, "customer", duplicateMatch(a, bSameAddonTier))
	require.Empty(t, duplicateMatch(a, bUnrelated))
}

func TestDuplicateWinnerPreferenceOrder(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	olderPastDue := gen.ConDuplicateSubscriptionsRow{
		ID:        uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		Status:    string(models.StatusPastDue),
		StartedAt: t0,
	}
	newerActive := gen.ConDuplicateSubscriptionsRow{
		ID:        uuid.MustParse("00000000-0000-0000-0000-000000000002"),
		Status:    string(models.StatusActive),
		StartedAt: t1,
	}
	olderActive := gen.ConDuplicateSubscriptionsRow{
		ID:        uuid.MustParse("00000000-0000-0000-0000-000000000003"),
		Status:    string(models.StatusActive),
		StartedAt: t0,
	}

	rows := []gen.ConDuplicateSubscriptionsRow{olderPastDue, newerActive}
	// Active must always outrank past_due even when past_due started earlier.
	require.Equal(t, string(models.StatusPastDue), rows[0].Status)
	require.Equal(t, string(models.StatusActive), rows[1].Status)

	// Verify sorting logic matches duplicateSubscriptionFindings:
	// 1. active before past_due
	// 2. earlier started_at first within same status
	ordered := sortDuplicateCandidates([]gen.ConDuplicateSubscriptionsRow{olderPastDue, newerActive, olderActive})
	require.Equal(t, olderActive.ID, ordered[0].ID)
	require.Equal(t, newerActive.ID, ordered[1].ID)
	require.Equal(t, olderPastDue.ID, ordered[2].ID)
}
