package riverjobs

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/jobargs"
)

func TestQueueConstants(t *testing.T) {
	require.Equal(t, jobargs.Queue, QueueBilling)
	require.Equal(t, jobargs.QueueConverge, QueueConverge)
}
