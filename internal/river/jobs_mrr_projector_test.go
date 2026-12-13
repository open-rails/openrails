package riverjobs

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/jobargs"
)

func TestMRRProjectorAndConvergeQueueConstants(t *testing.T) {
	require.Equal(t, jobargs.Queue, QueueBilling)
	require.Equal(t, jobargs.QueueConverge, QueueConverge)

	opts := (MRRProjectorArgs{}).InsertOpts()
	require.Equal(t, QueueBilling, opts.Queue)
	require.Equal(t, 1, opts.Priority)
}
