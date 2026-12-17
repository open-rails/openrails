package ledger

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSingleflightCacheClaimAndRelease(t *testing.T) {
	c := newSingleflightCache[string, int]()
	v1 := 10
	c.entries["fresh"] = &v1

	hits := map[string]int{}
	claim1 := c.claimLocked([]string{"fresh", "coldA", "coldB"}, func(_ string, v *int) bool {
		return v != nil && *v > 0
	}, func(k string, v *int) {
		hits[k] = *v
	})
	require.Equal(t, map[string]int{"fresh": 10}, hits)
	require.Equal(t, []string{"coldA", "coldB"}, claim1.mine)
	require.Empty(t, claim1.wait)
	require.NotNil(t, claim1.done)

	// Second concurrent caller sees coldA as in-flight and claims coldC.
	claim2 := c.claimLocked([]string{"coldA", "coldC"}, func(_ string, _ *int) bool {
		return false
	}, nil)
	require.Equal(t, []string{"coldC"}, claim2.mine)
	require.Equal(t, []string{"coldA"}, claim2.wait)
	require.Len(t, claim2.waitChs, 1)

	// Canceled context unblocks waitChannels immediately.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, waitChannels(canceledCtx, claim2.waitChs), context.Canceled)

	// Releasing claim1 unblocks waitChannels cleanly.
	c.releaseLocked(claim1.mine, claim1.done)
	require.NoError(t, waitChannels(t.Context(), claim2.waitChs))
	require.NotContains(t, c.fetching, "coldA")
	require.Contains(t, c.fetching, "coldC")
	c.releaseLocked(claim2.mine, claim2.done)
	require.Empty(t, c.fetching)
}
