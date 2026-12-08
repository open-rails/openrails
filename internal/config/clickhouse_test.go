package config

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/eventstore"
)

func TestValidateClickHouseBoundsEventsKeptDays(t *testing.T) {
	for _, ok := range []int{0, eventstore.MinEventsKeptDays, eventstore.DefaultEventsKeptDays, eventstore.MaxEventsKeptDays} {
		require.NoError(t, ValidateClickHouse(billing.ClickHouseConfig{Database: "openrails", EventsKeptDays: ok}), "days=%d", ok)
	}
	for _, bad := range []int{-1, eventstore.MinEventsKeptDays - 1, eventstore.MaxEventsKeptDays + 1, 106752} {
		require.Error(t, ValidateClickHouse(billing.ClickHouseConfig{Database: "openrails", EventsKeptDays: bad}), "days=%d", bad)
	}
}
