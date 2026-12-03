package app

import (
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"
)

// A test clock ahead of the wall clock that moves less than the real time
// already elapsed never takes River's time back.
func TestRiverTestTimeNeverGoesBack(t *testing.T) {
	clock := clockwork.NewFakeClockAt(time.Now().Add(time.Hour))
	river := riverTime(clock)
	river.Now()
	time.Sleep(20 * time.Millisecond)
	before := river.Now()
	clock.Advance(time.Millisecond)
	after := river.Now()
	require.False(t, after.Before(before), "%s after %s", after, before)
	require.False(t, river.Now().Before(clock.Now()), "it follows the test clock ahead of the wall clock")
}
