package critical_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWaits(t *testing.T) {
	ready := func() bool { return true }
	require.Eventually(t, func() bool { return true }, time.Second, time.Millisecond, "ready") // want `require.Eventually checks on a goroutine that can outlive the test`
	require.Eventually(t, ready, time.Second, time.Millisecond)                                // want `require.Eventually checks on a goroutine`
	require.Eventuallyf(t, ready, time.Second, time.Millisecond, "ready %d", 1)                // want `require.Eventuallyf checks on a goroutine`
	require.Never(t, ready, time.Second, time.Millisecond)                                     // want `require.Never checks on a goroutine`
	_ = assert.Eventually(t, ready, time.Second, time.Millisecond)                             // want `assert.Eventually checks on a goroutine`
	require.EventuallyWithT(t, func(*assert.CollectT) {}, time.Second, time.Millisecond)       // want `require.EventuallyWithT checks on a goroutine`
}
