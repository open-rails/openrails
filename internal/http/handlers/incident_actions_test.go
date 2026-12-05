package handlers

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestIncidentActionWeight(t *testing.T) {
	require.Equal(t, int64(1), incidentActionWeight(billing.IncidentActionParams{}))
	require.Equal(t, int64(1), incidentActionWeight(billing.IncidentActionParams{Items: []string{"a"}}))
	require.Equal(t, int64(5), incidentActionWeight(billing.IncidentActionParams{Items: []string{"a", "b", "c", "d", "e"}}))
	over := make([]string, billing.MaxBatchItems+50)
	for i := range over {
		over[i] = "k"
	}
	require.Equal(t, int64(billing.MaxBatchItems), incidentActionWeight(billing.IncidentActionParams{Items: over}))
}
