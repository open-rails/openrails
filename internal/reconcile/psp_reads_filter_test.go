package reconcile

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

func TestFilterPausedEndedImport(t *testing.T) {
	liveImport := gen.ListDuePSPReadsRow{SubscriptionID: uuid.New(), Imported: true, Preparatory: true, Ended: false}
	liveRequested := gen.ListDuePSPReadsRow{SubscriptionID: uuid.New(), Imported: false, Preparatory: true, Ended: false}
	endedImport := gen.ListDuePSPReadsRow{SubscriptionID: uuid.New(), Imported: true, Preparatory: true, Ended: true}
	endedRequested := gen.ListDuePSPReadsRow{SubscriptionID: uuid.New(), Imported: false, Preparatory: true, Ended: true}

	t.Run("passes all rows through when deferral is off", func(t *testing.T) {
		in := []gen.ListDuePSPReadsRow{liveImport, endedImport, endedRequested}
		kept, paused := filterPausedEndedImport(in, false)
		require.False(t, paused)
		require.Equal(t, in, kept)
	})

	t.Run("strips only ended import rows in mixed batches while deferring", func(t *testing.T) {
		in := []gen.ListDuePSPReadsRow{liveImport, liveRequested, endedImport, endedRequested}
		kept, paused := filterPausedEndedImport(in, true)
		require.True(t, paused)
		require.Equal(t, []gen.ListDuePSPReadsRow{liveImport, liveRequested, endedRequested}, kept)
	})

	t.Run("returns empty slice when only ended import rows are present", func(t *testing.T) {
		in := []gen.ListDuePSPReadsRow{endedImport}
		kept, paused := filterPausedEndedImport(in, true)
		require.True(t, paused)
		require.Empty(t, kept)
	})

	t.Run("does not flag paused when batch holds only live rows", func(t *testing.T) {
		in := []gen.ListDuePSPReadsRow{liveImport, liveRequested}
		kept, paused := filterPausedEndedImport(in, true)
		require.False(t, paused)
		require.Equal(t, in, kept)
	})
}
