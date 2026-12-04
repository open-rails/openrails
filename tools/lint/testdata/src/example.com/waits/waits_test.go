package waits

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestElsewhere(t *testing.T) {
	require.Eventually(t, func() bool { return true }, time.Second, time.Millisecond)
}
