package reconcile

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
)

type stubBackoffErr struct {
	until time.Time
}

func (e stubBackoffErr) Error() string           { return "provider auth lockout backoff" }
func (e stubBackoffErr) BackoffUntil() time.Time { return e.until }

type stubCredentialsBackoffErr struct {
	until time.Time
}

func (e stubCredentialsBackoffErr) Error() string            { return "provider credentials refused backoff" }
func (e stubCredentialsBackoffErr) BackoffUntil() time.Time  { return e.until }
func (e stubCredentialsBackoffErr) CredentialsRefused() bool { return true }

type seqProber struct {
	fn    func(call int, subj ProbeSubject) (*RemoteSnapshot, error)
	calls int
}

func (p *seqProber) ProbeSubscription(_ context.Context, subj ProbeSubject) (*RemoteSnapshot, error) {
	p.calls++
	return p.fn(p.calls, subj)
}

func TestProbePSPReaderStopsAndSurfacesBackoff(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	backoffUntil := now.Add(time.Hour)

	makeSubs := func(n int) []*models.Subscription {
		subs := make([]*models.Subscription, n)
		for i := range n {
			subs[i] = &models.Subscription{ID: uuid.New(), RailSubscriptionID: uuid.NewString()}
		}
		return subs
	}

	t.Run("stops after auth failure trips backoff and surfaces backoff from Verify", func(t *testing.T) {
		prober := &seqProber{fn: func(call int, _ ProbeSubject) (*RemoteSnapshot, error) {
			if call == 1 {
				return nil, errors.New("auth refused once")
			}
			return nil, stubBackoffErr{until: backoffUntil}
		}}
		reader := probePSPReader{provider: ProviderCCBill, psp: uuid.New(), prober: prober}
		subs := makeSubs(10)

		reads, err := reader.Verify(t.Context(), subs, now)
		require.Nil(t, reads)
		require.Error(t, err)
		gotUntil, ok := BackoffUntil(err)
		require.True(t, ok, "Verify must surface BackoffUntil error instead of masking it behind an earlier error")
		require.True(t, gotUntil.Equal(backoffUntil))
		require.Equal(t, 2, prober.calls, "Read must stop immediately once a backoff error is encountered")
	})

	t.Run("stops mid-batch after earlier success and surfaces backoff from Verify", func(t *testing.T) {
		prober := &seqProber{fn: func(call int, subj ProbeSubject) (*RemoteSnapshot, error) {
			if call == 1 {
				return &RemoteSnapshot{
					Provider:      ProviderCCBill,
					FetchedAt:     now,
					Subscriptions: []RemoteSubscription{{RailSubscriptionID: subj.RailSubscriptionID, Status: SubscriptionStatusActive}},
				}, nil
			}
			return nil, stubBackoffErr{until: backoffUntil}
		}}
		reader := probePSPReader{provider: ProviderCCBill, psp: uuid.New(), prober: prober}
		subs := makeSubs(5)

		reads, err := reader.Verify(t.Context(), subs, now)
		require.Nil(t, reads)
		require.Error(t, err)
		gotUntil, ok := BackoffUntil(err)
		require.True(t, ok)
		require.True(t, gotUntil.Equal(backoffUntil))
		require.Equal(t, 2, prober.calls)
	})
}

func TestBatchBackoffRecordsCredentialsRefused(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	credErr := stubCredentialsBackoffErr{until: now.Add(time.Hour)}
	paceErr := stubBackoffErr{until: now.Add(5 * time.Second)}

	t.Run("credentials-refused backoff invokes failure recorder and classifies PSPCredentialsRefused", func(t *testing.T) {
		var recorded error
		got := batchBackoffError([]error{nil, credErr}, func(err error) {
			recorded = err
		})
		require.ErrorIs(t, got, credErr)
		require.ErrorIs(t, recorded, credErr)
		require.Equal(t, PSPCredentialsRefused, ReadFailureOf(recorded))
	})

	t.Run("non-credentials pacing backoff does not record a credentials failure", func(t *testing.T) {
		called := false
		got := batchBackoffError([]error{paceErr}, func(error) {
			called = true
		})
		require.ErrorIs(t, got, paceErr)
		require.False(t, called)
	})
}

func TestDecideCatchUpBackoffNeverSleepsOnCredentialsOrLongLockout(t *testing.T) {
	now := time.Now().UTC()

	t.Run("credentials-refused lockout stops cleanly without inline sleep", func(t *testing.T) {
		err := stubCredentialsBackoffErr{until: now.Add(time.Hour)}
		until, action, ok := decideCatchUpBackoff(err, now)
		require.True(t, ok)
		require.True(t, until.Equal(err.until))
		require.Equal(t, catchUpStopRecorded, action)
	})

	t.Run("long non-credentials backoff releases DB conn instead of sleeping", func(t *testing.T) {
		err := stubBackoffErr{until: now.Add(time.Hour)}
		until, action, ok := decideCatchUpBackoff(err, now)
		require.True(t, ok)
		require.True(t, until.Equal(err.until))
		require.Equal(t, catchUpReturnBackoff, action)
	})

	t.Run("short pacing backoff may still sleep inline", func(t *testing.T) {
		err := stubBackoffErr{until: now.Add(2 * time.Second)}
		until, action, ok := decideCatchUpBackoff(err, now)
		require.True(t, ok)
		require.True(t, until.Equal(err.until))
		require.Equal(t, catchUpSleep, action)
	})
}

func TestProviderUnreadBatchDetection(t *testing.T) {
	wrapped := fmt.Errorf("%w: nmi schedule roster: %w", ErrProviderUnread, context.DeadlineExceeded)
	plain := errors.New("single row bad currency")

	require.ErrorIs(t, firstProviderUnread(nil, plain, wrapped), ErrProviderUnread)
	require.Nil(t, firstProviderUnread(nil, plain))

	subA := &models.Subscription{ID: uuid.New()}
	subB := &models.Subscription{ID: uuid.New()}

	require.True(t, allBatchUnread(
		[]*models.Subscription{subA, subB},
		map[uuid.UUID]*PSPRead{subA.ID: {Err: wrapped}, subB.ID: {Err: wrapped}},
		nil, nil,
	), "all subs failed with provider unread")

	require.False(t, allBatchUnread(
		[]*models.Subscription{subA, subB},
		map[uuid.UUID]*PSPRead{subA.ID: {Err: nil}, subB.ID: {Err: wrapped}},
		nil, nil,
	), "partial batch with one success is not all-unread")

	require.True(t, allBatchUnread(
		nil, nil,
		map[uuid.UUID]string{subA.ID: "txn-1"}, wrapped,
	), "charge-only batch where ChargeSchedules failed is all-unread")

	require.False(t, allBatchUnread(nil, nil, nil, nil), "empty batch is not all-unread")
}

func TestUnreadCooldownUsesCurrentClockNotPassStart(t *testing.T) {
	start := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(start)

	// Simulate a slow failing scan that takes 6m (> unreadRetryCooldown = 5m)
	// while remaining rows still have due_at == start.
	clock.Advance(6 * time.Minute)
	dueAt := start
	next := unreadNextDue(&dueAt, clock.Now())
	require.NotNil(t, next)

	wait := max(next.Sub(clock.Now()), 0)
	require.Equal(t, unreadRetryCooldown, wait, "cooldown must be measured from post-failure clock so slow failing scans never collapse wait to 0s")

	// When all rows were already deferred beyond the cooldown (e.g. +1h), preserve +1h.
	later := clock.Now().Add(time.Hour)
	kept := unreadNextDue(&later, clock.Now())
	require.NotNil(t, kept)
	require.True(t, kept.Equal(later))
	require.Nil(t, unreadNextDue(nil, clock.Now()))
}
