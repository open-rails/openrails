package ledger

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestOpenedAccountsSplitPermanentOpenedAndQueuedDue(t *testing.T) {
	mid := uuid.New()
	c1 := uuid.New()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	k := openedAccount{merchant: mid, customer: c1, currency: "USD"}

	o := newOpenedAccounts()
	require.False(t, o.isOpened(k))
	require.False(t, o.isQueued(k, now))

	due := now.Add(time.Hour)
	o.markQueued(k, due)
	require.True(t, o.isOpened(k))
	require.True(t, o.isQueued(k, now))

	// Once due passes, queued expires so a new sync queues posting again,
	// while opened stays permanent so customer/wallet upserts are skipped.
	require.False(t, o.isQueued(k, due))
	require.True(t, o.isOpened(k))
}

func TestEnsureUsageAccountsSingleflightPartitionsDisjointAndRetriesFailure(t *testing.T) {
	mid := uuid.New()
	c1, c2, c3 := uuid.New(), uuid.New(), uuid.New()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	t.Run("overlapping callers run disjoint transactions with zero collision", func(t *testing.T) {
		s := NewService(nil, nil)
		started := make(chan []uuid.UUID, 4)
		release := make(chan struct{})

		openTx := func(_ context.Context, mine []UsageAccountDue) error {
			ids := make([]uuid.UUID, len(mine))
			for i, a := range mine {
				ids[i] = a.Customer
			}
			started <- ids
			<-release
			for _, a := range mine {
				s.opened.markQueued(openedAccount{mid, a.Customer, a.Currency}, now.Add(time.Hour))
			}
			return nil
		}

		var wg sync.WaitGroup
		var errA, errB, errC error

		wg.Add(1)
		go func() {
			defer wg.Done()
			errA = s.EnsureUsageAccounts(t.Context(), mid, []UsageAccountDue{
				{Customer: c1, Currency: "USD", OccurredAt: now},
				{Customer: c2, Currency: "USD", OccurredAt: now},
			}, now, openTx)
		}()
		batchA := <-started
		require.ElementsMatch(t, []uuid.UUID{c1, c2}, batchA)

		// Caller B overlaps on c2 and adds c3: must open only c3 in parallel.
		wg.Add(1)
		go func() {
			defer wg.Done()
			errB = s.EnsureUsageAccounts(t.Context(), mid, []UsageAccountDue{
				{Customer: c2, Currency: "USD", OccurredAt: now},
				{Customer: c3, Currency: "USD", OccurredAt: now},
			}, now, openTx)
		}()
		batchB := <-started
		require.Equal(t, []uuid.UUID{c3}, batchB)

		// Caller C asks for [c1, c2]: must run zero transactions and just await A.
		var callsC atomic.Int32
		wg.Add(1)
		go func() {
			defer wg.Done()
			errC = s.EnsureUsageAccounts(t.Context(), mid, []UsageAccountDue{
				{Customer: c1, Currency: "USD", OccurredAt: now},
				{Customer: c2, Currency: "USD", OccurredAt: now},
			}, now, func(_ context.Context, _ []UsageAccountDue) error {
				callsC.Add(1)
				return nil
			})
		}()

		time.Sleep(15 * time.Millisecond)
		close(release)
		wg.Wait()

		require.NoError(t, errA)
		require.NoError(t, errB)
		require.NoError(t, errC)
		require.Zero(t, callsC.Load(), "waiting peer must not open a transaction when leader succeeds")
	})

	t.Run("peer retries when leader fails and respects context cancellation", func(t *testing.T) {
		s := NewService(nil, nil)
		inFlight := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32

		openTx := func(_ context.Context, mine []UsageAccountDue) error {
			if calls.Add(1) == 1 {
				close(inFlight)
				<-release
				return errors.New("lock timeout")
			}
			for _, a := range mine {
				s.opened.markQueued(openedAccount{mid, a.Customer, a.Currency}, now.Add(time.Hour))
			}
			return nil
		}

		var wg sync.WaitGroup
		var errLeader, errPeer error
		acct := []UsageAccountDue{{Customer: c1, Currency: "USD", OccurredAt: now}}

		wg.Add(1)
		go func() {
			defer wg.Done()
			errLeader = s.EnsureUsageAccounts(t.Context(), mid, acct, now, openTx)
		}()
		<-inFlight

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, s.EnsureUsageAccounts(canceled, mid, acct, now, openTx), context.Canceled)

		wg.Add(1)
		go func() {
			defer wg.Done()
			errPeer = s.EnsureUsageAccounts(t.Context(), mid, acct, now, openTx)
		}()
		time.Sleep(15 * time.Millisecond)
		close(release)
		wg.Wait()

		require.ErrorContains(t, errLeader, "lock timeout")
		require.NoError(t, errPeer)
		require.Equal(t, int32(2), calls.Load())
	})
}
