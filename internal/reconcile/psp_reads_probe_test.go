package reconcile

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/retry"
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

type stubHTTPStatusErr struct {
	status int
}

func (e stubHTTPStatusErr) Error() string   { return fmt.Sprintf("http %d", e.status) }
func (e stubHTTPStatusErr) HTTPStatus() int { return e.status }

type stubCredentialsRefusedErr struct{}

func (stubCredentialsRefusedErr) Error() string            { return "credentials refused" }
func (stubCredentialsRefusedErr) CredentialsRefused() bool { return true }

func TestProbePSPReaderVerifyClassifiesOutageVsPermanentPerSubError(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	makeSubs := func(n int) []*models.Subscription {
		subs := make([]*models.Subscription, n)
		for i := range n {
			subs[i] = &models.Subscription{ID: uuid.New(), RailSubscriptionID: uuid.NewString()}
		}
		return subs
	}

	t.Run("proven_permanent_errors_stay_per_subscription", func(t *testing.T) {
		for _, permErr := range []error{
			stubHTTPStatusErr{status: http.StatusBadRequest},
			stubHTTPStatusErr{status: http.StatusUnprocessableEntity},
			&xml.SyntaxError{Msg: "unexpected EOF", Line: 3},
			subscriptions.ErrNoCaseInvoice,
			observed.ErrNoTerms,
		} {
			prober := &seqProber{fn: func(int, ProbeSubject) (*RemoteSnapshot, error) {
				return nil, permErr
			}}
			reader := probePSPReader{provider: ProviderStripe, psp: uuid.New(), prober: prober}
			subs := makeSubs(2)

			reads, err := reader.Verify(t.Context(), subs, now)
			require.NoError(t, err, "per-subscription permanent error %v must not become provider-wide Verify error", permErr)
			require.Len(t, reads, 2)
			for _, s := range subs {
				require.ErrorIs(t, reads[s.ID].Err, permErr)
			}
		}
	})

	t.Run("fails_closed_on_outage_auth_untyped_or_non_permanent_404_errors", func(t *testing.T) {
		for _, batchErr := range []error{
			retry.ErrUnavailable,
			context.DeadlineExceeded,
			stubCredentialsRefusedErr{},
			ErrProviderUnread,
			errors.New("untyped provider 503 error"),
			rails.ErrNotFound,
			stubHTTPStatusErr{status: http.StatusNotFound},
			&json.SyntaxError{Offset: 1},
		} {
			prober := &seqProber{fn: func(int, ProbeSubject) (*RemoteSnapshot, error) {
				return nil, batchErr
			}}
			reader := probePSPReader{provider: ProviderStripe, psp: uuid.New(), prober: prober}
			subs := makeSubs(2)

			reads, err := reader.Verify(t.Context(), subs, now)
			require.Nil(t, reads, "must fail closed when no row succeeded and error %v is not proven permanent", batchErr)
			require.ErrorIs(t, err, batchErr)
		}
	})

	t.Run("mixed_permanent_and_untyped_errors_with_zero_successes_fails_closed", func(t *testing.T) {
		untyped := errors.New("untyped stripe failure")
		prober := &seqProber{fn: func(call int, _ ProbeSubject) (*RemoteSnapshot, error) {
			if call == 1 {
				return nil, &xml.SyntaxError{Msg: "bad xml", Line: 1}
			}
			return nil, untyped
		}}
		reader := probePSPReader{provider: ProviderStripe, psp: uuid.New(), prober: prober}
		subs := makeSubs(2)

		reads, err := reader.Verify(t.Context(), subs, now)
		require.Nil(t, reads)
		require.Error(t, err)
	})

	t.Run("all_wrong_account_errors_stay_per_subscription_not_outage", func(t *testing.T) {
		wrongErr := fmt.Errorf("ccbill probe: %w", ErrWrongProviderAccount)
		prober := &seqProber{fn: func(int, ProbeSubject) (*RemoteSnapshot, error) {
			return nil, wrongErr
		}}
		reader := probePSPReader{provider: ProviderCCBill, psp: uuid.New(), prober: prober}
		subs := makeSubs(3)

		reads, err := reader.Verify(t.Context(), subs, now)
		require.NoError(t, err, "wrong-account (-4) batch must never become a provider-wide outage")
		require.Len(t, reads, 3)
		for _, s := range subs {
			require.True(t, IsWrongAccount(reads[s.ID].Err))
		}
	})

	t.Run("mixed_wrong_account_and_outage_with_zero_successes_fails_closed", func(t *testing.T) {
		prober := &seqProber{fn: func(call int, _ ProbeSubject) (*RemoteSnapshot, error) {
			if call == 1 {
				return nil, ErrWrongProviderAccount
			}
			return nil, retry.ErrUnavailable
		}}
		reader := probePSPReader{provider: ProviderCCBill, psp: uuid.New(), prober: prober}
		subs := makeSubs(2)

		reads, err := reader.Verify(t.Context(), subs, now)
		require.Nil(t, reads)
		require.ErrorIs(t, err, retry.ErrUnavailable)
	})

	t.Run("all_not_found_exhaustive_snapshots_succeed_without_batch_error", func(t *testing.T) {
		prober := &seqProber{fn: func(_ int, subj ProbeSubject) (*RemoteSnapshot, error) {
			return &RemoteSnapshot{
				Provider:     ProviderCCBill,
				FetchedAt:    subj.ObservedAt,
				Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
				Capabilities: Capabilities{Subscriptions: true},
			}, nil
		}}
		reader := probePSPReader{provider: ProviderCCBill, psp: uuid.New(), prober: prober}
		subs := makeSubs(3)

		reads, err := reader.Verify(t.Context(), subs, now)
		require.NoError(t, err, "batch of definitive not-found snapshots must succeed instead of failing closed as provider unread")
		require.Len(t, reads, 3)
		for _, s := range subs {
			require.NoError(t, reads[s.ID].Err)
			require.NotNil(t, reads[s.ID].Snapshot)
			require.True(t, reads[s.ID].Snapshot.Coverage.SubscriptionsExhaustive)
			require.Empty(t, reads[s.ID].Snapshot.Subscriptions)
		}
	})
}

func TestIsPermanentPSPReadErrorAndShouldAbandon(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	permanent := []error{
		stubHTTPStatusErr{status: http.StatusBadRequest},
		stubHTTPStatusErr{status: http.StatusUnprocessableEntity},
		&rails.CardRefusal{StatusCode: http.StatusBadRequest, Code: "E_INVALID_SUBMISSION"},
		&rails.CardRefusal{StatusCode: http.StatusUnprocessableEntity, Code: "E_UNPROCESSABLE"},
		&xml.SyntaxError{Msg: "unexpected EOF", Line: 1},
		fmt.Errorf("decide: %w", subscriptions.ErrNoCaseInvoice),
		fmt.Errorf("decide: %w", observed.ErrNoTerms),
	}
	for _, err := range permanent {
		require.True(t, isPermanentPSPReadError(err), "expected permanent: %v", err)
		require.True(t, shouldAbandonPSPRead(err, 0), "permanent error must abandon on first attempt: %v", err)
	}

	// Route/proxy 404s, non-JSON proxy 400s, and JSON syntax errors (e.g. WAF
	// HTML-200 maintenance pages) must NOT abandon immediately on attempt 0;
	// they retry with backoff and only stop if they persist through maxPSPReadAttempts.
	retryThenCap := []error{
		rails.ErrNotFound,
		fmt.Errorf("nmi schedule read: %w", rails.ErrNotFound),
		stubHTTPStatusErr{status: http.StatusNotFound},
		&rails.CardRefusal{StatusCode: http.StatusBadRequest, Code: ""},
		&json.SyntaxError{Offset: 4},
		errors.New("unclassified deterministic failure"),
	}
	for _, err := range retryThenCap {
		require.False(t, isPermanentPSPReadError(err), "must not be immediately permanent on attempt 0: %v", err)
		for attempt := range int32(maxPSPReadAttempts - 1) {
			require.False(t, shouldAbandonPSPRead(err, attempt), "attempt %d should still retry for %v", attempt, err)
		}
		require.True(t, shouldAbandonPSPRead(err, maxPSPReadAttempts-1), "attempt %d (10th failure) must abandon for %v", maxPSPReadAttempts-1, err)
	}

	neverAbandon := []error{
		nil,
		retry.ErrUnavailable,
		fmt.Errorf("503: %w", retry.ErrUnavailable),
		context.DeadlineExceeded,
		context.Canceled,
		stubBackoffErr{until: now.Add(time.Minute)},
		stubCredentialsBackoffErr{until: now.Add(time.Hour)},
		stubCredentialsRefusedErr{},
		stubHTTPStatusErr{status: http.StatusUnauthorized},
		stubHTTPStatusErr{status: http.StatusForbidden},
		stubHTTPStatusErr{status: http.StatusRequestTimeout},
		stubHTTPStatusErr{status: http.StatusTooManyRequests},
		stubHTTPStatusErr{status: http.StatusServiceUnavailable},
		ErrProviderUnread,
		ErrWrongProviderAccount,
		fmt.Errorf("ccbill probe: %w", ErrWrongProviderAccount),
	}
	for _, err := range neverAbandon {
		require.False(t, isPermanentPSPReadError(err), "must never be permanent: %v", err)
		require.False(t, shouldAbandonPSPRead(err, 100), "must never be abandoned even after 100 attempts: %v", err)
	}
	require.True(t, IsWrongAccount(ErrWrongProviderAccount))
	require.True(t, IsWrongAccount(fmt.Errorf("ccbill probe: %w", ErrWrongProviderAccount)))
	require.False(t, IsWrongAccount(nil))
	require.False(t, IsWrongAccount(retry.ErrUnavailable))
	require.False(t, isProviderReadOutage(ErrWrongProviderAccount))

	// Canonical reason dedupes distinct XML syntax line numbers onto the same cause string.
	r1 := canonicalPSPReadUnreadableReason(fmt.Errorf("sched-1: %w", &xml.SyntaxError{Msg: "unexpected EOF", Line: 12}), true)
	r2 := canonicalPSPReadUnreadableReason(fmt.Errorf("sched-2: %w", &xml.SyntaxError{Msg: "syntax error", Line: 99}), true)
	require.Equal(t, r1, r2)
	require.NotContains(t, r1, "sched-")
}
