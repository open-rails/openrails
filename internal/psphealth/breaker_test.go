package psphealth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/gatewaybackoff"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/rails"
)

func TestBreakerClosedOpenHalfOpenClosedLifecycle(t *testing.T) {
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(start)
	b := NewBreaker(WithClock(clk))

	merchantID := uuid.New()
	pspID := uuid.New()
	cfg := DefaultBreakerConfig() // Window=60s, MinSamples=5, ErrorRate=50%, Cooldown=60s, MaxCooldown=5m

	// Initially closed.
	allowed, state, tok := b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.True(t, allowed)
	require.Equal(t, StateClosed, state)
	require.Zero(t, tok)

	// 4 failures (< MinSamples=5) stay closed.
	for range 4 {
		b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, false)
	}
	allowed, state, _ = b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.True(t, allowed)
	require.Equal(t, StateClosed, state)

	snap := b.Status(t.Context(), merchantID, pspID)
	require.Equal(t, StateClosed, snap.State)
	require.Equal(t, 4, snap.WindowFailures)
	require.Equal(t, 100.0, snap.ErrorRatePercent)

	// 5th failure hits MinSamples=5 and 100% >= 50% -> opens for 60s.
	b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, false)
	allowed, state, tok = b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.False(t, allowed)
	require.Equal(t, StateOpen, state)
	require.Zero(t, tok)

	snap = b.Status(t.Context(), merchantID, pspID)
	require.Equal(t, StateOpen, snap.State)
	require.Equal(t, 1, snap.ConsecutiveOpens)
	require.True(t, snap.OpenUntil.Equal(start.Add(60*time.Second)))

	// Still open at 59s.
	clk.Advance(59 * time.Second)
	allowed, state, _ = b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.False(t, allowed)
	require.Equal(t, StateOpen, state)

	// At 60s cooldown elapses: Status reports HalfOpen ready, Allow grants single probe.
	clk.Advance(time.Second)
	require.Equal(t, StateHalfOpen, b.Status(t.Context(), merchantID, pspID).State)
	require.False(t, b.Status(t.Context(), merchantID, pspID).ProbeInFlight)

	allowed, state, tok = b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.True(t, allowed)
	require.Equal(t, StateHalfOpen, state)
	require.NotZero(t, tok)
	require.True(t, b.Status(t.Context(), merchantID, pspID).ProbeInFlight)

	// Second caller while probe is in flight is rejected.
	allowed2, state2, tok2 := b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.False(t, allowed2)
	require.Equal(t, StateHalfOpen, state2)
	require.Zero(t, tok2)

	// Stale request with probeToken=0 cannot close the HalfOpen breaker prematurely.
	b.RecordSuccess(t.Context(), merchantID, pspID, 0)
	require.Equal(t, StateHalfOpen, b.Status(t.Context(), merchantID, pspID).State)

	// Active probe succeeds -> closes breaker and resets consecutive opens.
	b.RecordSuccess(t.Context(), merchantID, pspID, tok)
	snap = b.Status(t.Context(), merchantID, pspID)
	require.Equal(t, StateClosed, snap.State)
	require.Equal(t, 0, snap.ConsecutiveOpens)
	require.False(t, snap.ProbeInFlight)

	allowed, state, tok = b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.True(t, allowed)
	require.Equal(t, StateClosed, state)
	require.Zero(t, tok)
}

func TestBreakerExponentialCooldownCapAndResetAfterRecovery(t *testing.T) {
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(start)
	b := NewBreaker(WithClock(clk))

	merchantID := uuid.New()
	pspID := uuid.New()
	cfg := BreakerConfig{
		Enabled:          true,
		Window:           60 * time.Second,
		MinSamples:       5,
		ErrorRatePercent: 50,
		Cooldown:         60 * time.Second,
		MaxCooldown:      5 * time.Minute,
	}

	// Open 1: 60s
	b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, true)
	expectedCooldowns := []time.Duration{
		60 * time.Second,
		120 * time.Second,
		240 * time.Second,
		300 * time.Second, // capped at 5m
		300 * time.Second, // stays capped at 5m
	}

	for i, wantCooldown := range expectedCooldowns {
		snap := b.Status(t.Context(), merchantID, pspID)
		require.Equal(t, StateOpen, snap.State, "cycle %d", i+1)
		require.Equal(t, i+1, snap.ConsecutiveOpens, "cycle %d", i+1)
		require.Equal(t, wantCooldown, snap.OpenUntil.Sub(clk.Now()), "cycle %d cooldown", i+1)

		// Advance past cooldown and fail the half-open probe.
		clk.Advance(wantCooldown)
		allowed, state, tok := b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
		require.True(t, allowed)
		require.Equal(t, StateHalfOpen, state)
		require.NotZero(t, tok)

		if i < len(expectedCooldowns)-1 {
			b.RecordFailure(t.Context(), merchantID, pspID, cfg, tok, false)
		} else {
			// Finally recover on the last probe.
			b.RecordSuccess(t.Context(), merchantID, pspID, tok)
		}
	}

	// After recovery, a fresh open resets back to base 60s cooldown.
	require.Equal(t, StateClosed, b.Status(t.Context(), merchantID, pspID).State)
	b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, true)
	snap := b.Status(t.Context(), merchantID, pspID)
	require.Equal(t, 1, snap.ConsecutiveOpens)
	require.Equal(t, 60*time.Second, snap.OpenUntil.Sub(clk.Now()))
}

func TestBreakerSlidingWindowExpiryAndErrorRateThreshold(t *testing.T) {
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(start)
	b := NewBreaker(WithClock(clk))

	merchantID := uuid.New()
	pspID := uuid.New()
	cfg := DefaultBreakerConfig()

	// 4 failures at t=0.
	for range 4 {
		b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, false)
	}
	// Advance past the 60s window so those 4 failures expire.
	clk.Advance(61 * time.Second)
	b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, false)
	require.Equal(t, StateClosed, b.Status(t.Context(), merchantID, pspID).State)
	require.Equal(t, 1, b.Status(t.Context(), merchantID, pspID).WindowFailures)

	// 5 successes + 3 more failures = 5 successes, 4 failures (44.4% < 50%) -> stays closed.
	for range 5 {
		b.RecordSuccess(t.Context(), merchantID, pspID, 0)
	}
	for range 3 {
		b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, false)
	}
	require.Equal(t, StateClosed, b.Status(t.Context(), merchantID, pspID).State)

	// 1 more failure -> 5 successes, 5 failures (50% >= 50%) -> opens.
	b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, false)
	require.Equal(t, StateOpen, b.Status(t.Context(), merchantID, pspID).State)
}

func TestBreakerConcurrentHalfOpenSingleProbe(t *testing.T) {
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(start)
	b := NewBreaker(WithClock(clk))

	merchantID := uuid.New()
	pspID := uuid.New()
	cfg := DefaultBreakerConfig()

	b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, true)
	clk.Advance(cfg.Cooldown)

	const callers = 32
	var (
		wg      sync.WaitGroup
		granted atomic.Int64
		denied  atomic.Int64
		startCh = make(chan struct{})
	)
	for range callers {
		wg.Go(func() {
			<-startCh
			ok, state, tok := b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
			if ok {
				granted.Add(1)
				require.Equal(t, StateHalfOpen, state)
				require.NotZero(t, tok)
			} else {
				denied.Add(1)
				require.Equal(t, StateHalfOpen, state)
				require.Zero(t, tok)
			}
		})
	}
	close(startCh)
	wg.Wait()

	require.Equal(t, int64(1), granted.Load(), "exactly one concurrent caller may acquire the half-open probe")
	require.Equal(t, int64(callers-1), denied.Load())
}

func TestBreakerImmediateOpenOnCredentialsError(t *testing.T) {
	require.True(t, IsImmediateOpenError(rails.ErrCredentialsRejected))
	require.True(t, IsImmediateOpenError(fmt.Errorf("wrapped: %w", rails.ErrKeyRefused)))
	require.False(t, IsImmediateOpenError(rails.ErrCardRefused))
	require.False(t, IsImmediateOpenError(errors.New("generic")))

	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(start)
	b := NewBreaker(WithClock(clk))

	merchantID := uuid.New()
	pspID := uuid.New()
	cfg := DefaultBreakerConfig()

	// Single credentials failure opens immediately without waiting for MinSamples.
	b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, IsImmediateOpenError(rails.ErrCredentialsRejected))
	allowed, state, _ := b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.False(t, allowed)
	require.Equal(t, StateOpen, state)

	// A second concurrent immediate failure while still in cooldown does not escalate consecutiveOpens.
	b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, true)
	require.Equal(t, 1, b.Status(t.Context(), merchantID, pspID).ConsecutiveOpens)
}

func TestBreakerDisabledAllowsAllAndDoesNotTrip(t *testing.T) {
	b := NewBreaker()
	merchantID := uuid.New()
	pspID := uuid.New()
	disabled := BreakerConfig{Enabled: false}

	b.RecordFailure(t.Context(), merchantID, pspID, disabled, 0, true)
	allowed, state, tok := b.AllowDispatch(t.Context(), merchantID, pspID, disabled, false)
	require.True(t, allowed)
	require.Equal(t, StateClosed, state)
	require.Zero(t, tok)
}

func TestBreakerReleaseProbeAndProbeTimeout(t *testing.T) {
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(start)
	b := NewBreaker(WithClock(clk), WithProbeTimeout(15*time.Second))

	merchantID := uuid.New()
	pspID := uuid.New()
	cfg := DefaultBreakerConfig()

	b.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, true)
	clk.Advance(cfg.Cooldown)

	// Acquire probe and explicitly release it: next caller immediately acquires a new token.
	ok, state, tok1 := b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.True(t, ok)
	require.Equal(t, StateHalfOpen, state)
	b.ReleaseProbe(merchantID, pspID, tok1)

	ok, state, tok2 := b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.True(t, ok)
	require.Equal(t, StateHalfOpen, state)
	require.NotEqual(t, tok1, tok2)

	// If caller never reports or releases, probe times out after probeTimeout.
	clk.Advance(14 * time.Second)
	ok, _, _ = b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.False(t, ok)

	clk.Advance(time.Second)
	ok, state, tok3 := b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
	require.True(t, ok)
	require.Equal(t, StateHalfOpen, state)
	require.NotEqual(t, tok2, tok3)
}

type blockingSharedStore struct {
	block chan struct{}
	opens atomic.Int64
}

func (s *blockingSharedStore) ProbeDeadline(ctx context.Context, _ string) (time.Time, error) {
	s.opens.Add(1)
	select {
	case <-s.block:
		return time.Time{}, errors.New("shared breaker state unavailable")
	case <-ctx.Done():
		return time.Time{}, ctx.Err()
	}
}
func (*blockingSharedStore) OpenProbeCircuit(context.Context, string, time.Time) bool { return false }
func (*blockingSharedStore) CompleteProbe(context.Context, string, string, time.Time) bool {
	return false
}
func (*blockingSharedStore) AcquireProbe(context.Context, string, string, time.Duration) bool {
	return false
}
func (*blockingSharedStore) ReleaseProbe(context.Context, string, string) {}
func (*blockingSharedStore) ProbeBusy(context.Context, string) bool       { return true }

func TestAllOpenAndHalfOpenShareOneProbe(t *testing.T) {
	clock := clockwork.NewFakeClock()
	shared := abusestate.New(slog.New(slog.DiscardHandler), nil)
	shared.SetClock(clock.Now)
	first := NewBreaker(WithClock(clock), WithSharedStore(shared), WithProbeTimeout(2*time.Minute))
	second := NewBreaker(WithClock(clock), WithSharedStore(shared))
	cfg := DefaultBreakerConfig()
	merchant, psp := uuid.New(), uuid.New()
	first.RecordFailure(t.Context(), merchant, psp, cfg, 0, true)

	ok, _, token := first.AllowDispatch(t.Context(), merchant, psp, cfg, true)
	require.True(t, ok)
	require.NotZero(t, token)
	ok, _, _ = second.AllowDispatch(t.Context(), merchant, psp, cfg, true)
	require.False(t, ok, "another replica cannot probe an open provider")
	clock.Advance(cfg.Cooldown + time.Millisecond)
	ok, _, _ = second.AllowDispatch(t.Context(), merchant, psp, cfg, false)
	require.False(t, ok, "cooldown ending does not grant a second probe")
	first.ReleaseProbe(merchant, psp, token)
	ok, _, next := second.AllowDispatch(t.Context(), merchant, psp, cfg, false)
	require.True(t, ok)
	require.NotZero(t, next)
	first.ReleaseProbe(merchant, psp, token)
	ok, _, _ = first.AllowDispatch(t.Context(), merchant, psp, cfg, true)
	require.False(t, ok, "a stale release cannot erase the current lease")
}

func TestRecoveryProbeRequiresBackend(t *testing.T) {
	store := &blockingSharedStore{block: make(chan struct{})}
	close(store.block)
	b := NewBreaker(WithSharedStore(store))
	cfg := DefaultBreakerConfig()
	merchant, psp := uuid.New(), uuid.New()
	b.RecordFailure(t.Context(), merchant, psp, cfg, 0, true)
	ok, _, token := b.AllowDispatch(t.Context(), merchant, psp, cfg, true)
	require.False(t, ok)
	require.Zero(t, token)
}

func TestBreakerSharedStoreConvergence(t *testing.T) {
	t.Run("converges open and extended cooldown across pods via abusestate.Store", func(t *testing.T) {
		start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		clk := clockwork.NewFakeClockAt(start)

		shared := abusestate.New(slog.New(slog.DiscardHandler), nil)
		shared.SetClock(clk.Now)

		podA := NewBreaker(WithClock(clk), WithSharedStore(shared), WithPollInterval(500*time.Millisecond))
		podB := NewBreaker(WithClock(clk), WithSharedStore(shared), WithPollInterval(500*time.Millisecond))

		merchantID := uuid.New()
		pspID := uuid.New()
		cfg := DefaultBreakerConfig()

		// Pod B warms its local cache while healthy.
		ok, state, _ := podB.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
		require.True(t, ok)
		require.Equal(t, StateClosed, state)

		// Pod A opens the breaker at t=100ms.
		clk.Advance(100 * time.Millisecond)
		podA.RecordFailure(t.Context(), merchantID, pspID, cfg, 0, true)

		// Status can still use its local cache. Dispatch verifies the
		// shared deadline even within the poll interval.
		require.Equal(t, StateClosed, podB.Status(t.Context(), merchantID, pspID).State)
		ok, _, _ = podB.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
		require.False(t, ok)

		// After pollInterval elapses, Pod B converges to Open.
		clk.Advance(400 * time.Millisecond)
		ok, state, _ = podB.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
		require.False(t, ok)
		require.Equal(t, StateOpen, state)

		// At cooldown expiry, Pod A probes and fails -> extends cooldown to 120s.
		clk.Advance(60 * time.Second)
		ok, state, tok := podA.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
		require.True(t, ok)
		require.Equal(t, StateHalfOpen, state)
		podA.RecordFailure(t.Context(), merchantID, pspID, cfg, tok, false)

		// Pod B refreshes shared store before transitioning to HalfOpen and sees the extended 120s cooldown.
		ok, state, _ = podB.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
		require.False(t, ok)
		require.Equal(t, StateOpen, state)
		require.True(t, podB.Status(t.Context(), merchantID, pspID).OpenUntil.Equal(podA.Status(t.Context(), merchantID, pspID).OpenUntil))
	})

	t.Run("a replica observes recovery without polling after its own open", func(t *testing.T) {
		clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 16, 12, 0, 0, 1234, time.UTC))
		shared := abusestate.New(slog.New(slog.DiscardHandler), nil)
		shared.SetClock(clock.Now)
		a := NewBreaker(WithClock(clock), WithSharedStore(shared))
		b := NewBreaker(WithClock(clock), WithSharedStore(shared))
		cfg := DefaultBreakerConfig()
		merchant, psp := uuid.New(), uuid.New()

		a.RecordFailure(t.Context(), merchant, psp, cfg, 0, true)
		ok, _, token := b.AllowDispatch(t.Context(), merchant, psp, cfg, true)
		require.True(t, ok)
		b.RecordSuccess(t.Context(), merchant, psp, token)

		ok, state, token := a.AllowDispatch(t.Context(), merchant, psp, cfg, false)
		require.True(t, ok)
		require.Equal(t, StateClosed, state)
		require.Zero(t, token)
	})

	t.Run("remote recovery closes a shorter open cycle after local recovery", func(t *testing.T) {
		clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
		shared := abusestate.New(slog.New(slog.DiscardHandler), nil)
		shared.SetClock(clock.Now)
		a := NewBreaker(WithClock(clock), WithSharedStore(shared))
		b := NewBreaker(WithClock(clock), WithSharedStore(shared))
		cfg := DefaultBreakerConfig()
		merchant, psp := uuid.New(), uuid.New()
		ctx := t.Context()

		a.RecordFailure(ctx, merchant, psp, cfg, 0, true)
		ok, _, token := a.AllowDispatch(ctx, merchant, psp, cfg, true)
		require.True(t, ok)
		a.RecordFailure(ctx, merchant, psp, cfg, token, false)

		clock.Advance(5 * time.Second)
		ok, _, token = a.AllowDispatch(ctx, merchant, psp, cfg, true)
		require.True(t, ok)
		a.RecordSuccess(ctx, merchant, psp, token)

		clock.Advance(5 * time.Second)
		a.RecordFailure(ctx, merchant, psp, cfg, 0, true)
		clock.Advance(5 * time.Second)
		ok, _, token = b.AllowDispatch(ctx, merchant, psp, cfg, true)
		require.True(t, ok)
		b.RecordSuccess(ctx, merchant, psp, token)

		ok, state, token := a.AllowDispatch(ctx, merchant, psp, cfg, false)
		require.Equal(t, StateClosed, state)
		require.True(t, ok)
		require.Zero(t, token)
	})

	t.Run("a longer shared deadline preserves an in-flight probe", func(t *testing.T) {
		clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 16, 12, 0, 0, 1234, time.UTC))
		shared := abusestate.New(slog.New(slog.DiscardHandler), nil)
		shared.SetClock(clock.Now)
		b := NewBreaker(WithClock(clock), WithSharedStore(shared))
		cfg := DefaultBreakerConfig()
		merchant, psp := uuid.New(), uuid.New()
		key := (pspKey{merchant, psp}).storeKey()

		b.RecordFailure(t.Context(), merchant, psp, cfg, 0, true)
		ok, _, token := b.AllowDispatch(t.Context(), merchant, psp, cfg, true)
		require.True(t, ok)
		shared.OpenProbeCircuit(t.Context(), key, clock.Now().Add(cfg.Cooldown+time.Second))
		ok, _, _ = b.AllowDispatch(t.Context(), merchant, psp, cfg, true)
		require.False(t, ok)
		require.True(t, b.Status(t.Context(), merchant, psp).ProbeInFlight)

		b.RecordSuccess(t.Context(), merchant, psp, token)
		deadline, err := shared.ProbeDeadline(t.Context(), key)
		require.NoError(t, err)
		require.True(t, deadline.IsZero())
		require.Equal(t, StateClosed, b.Status(t.Context(), merchant, psp).State)
	})

	t.Run("hung shared store refuses dispatch within opTimeout", func(t *testing.T) {
		blocker := make(chan struct{})
		defer close(blocker)

		store := &blockingSharedStore{block: blocker}
		b := NewBreaker(WithSharedStore(store), WithOpTimeout(25*time.Millisecond), WithPollInterval(time.Second))

		merchantID := uuid.New()
		pspID := uuid.New()
		cfg := DefaultBreakerConfig()

		t0 := time.Now()
		ok, state, _ := b.AllowDispatch(t.Context(), merchantID, pspID, cfg, false)
		elapsed := time.Since(t0)

		require.False(t, ok, "an unavailable shared breaker cannot clear a dispatch")
		require.Equal(t, StateOpen, state)
		require.Less(t, elapsed, 250*time.Millisecond)
		require.Equal(t, int64(1), store.opens.Load())
	})
}

func TestFilterHealthyCandidatesAndAllOpenFailSafe(t *testing.T) {
	merchantID := uuid.New()
	pspPrimary := uuid.New()
	pspSecondary := uuid.New()
	pspTertiary := uuid.New()

	newDisarmedPosture := func(t *testing.T, disarmedID uuid.UUID) (*providerposture.Tracked, *providerposture.Registry) {
		t.Helper()
		reg := providerposture.NewRegistry(nil)
		tracked := &providerposture.Tracked{}
		key := providerposture.Key{
			Rail:       "stripe",
			MerchantID: merchantID,
			PSPID:      disarmedID,
			AccountID:  "acct_bad",
			Endpoint:   "https://api.stripe.com",
			Credential: providerposture.Fingerprint("sk_test_wrong_env"),
			Expect:     providerposture.Live,
		}
		check := func(context.Context) (providerposture.Verdict, error) {
			return providerposture.Simulated, nil
		}
		status := reg.Verify(t.Context(), key, check)
		require.False(t, status.Armed())
		tracked.AddPSP(merchantID, disarmedID, key, check)
		require.True(t, tracked.PSPDisarmed(reg, disarmedID))
		return tracked, reg
	}

	t.Run("filters disarmed, credentials_missing, rate_limited, and circuit_open in order", func(t *testing.T) {
		clk := clockwork.NewFakeClockAt(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
		tracked, reg := newDisarmedPosture(t, pspPrimary)

		// Hold pspSecondary for missing credentials via real holds package.
		holds.NotePSPHeld(t.Context(), slog.New(slog.DiscardHandler), holds.PSPMissing(merchantID, pspSecondary, "sec", "nmi", "NMI_KEY"))
		t.Cleanup(func() {
			holds.ClearPSPHeld(context.Background(), slog.New(slog.DiscardHandler), merchantID, pspSecondary)
		})

		// Rate-limit pspRateLimited via gatewaybackoff.
		pspRateLimited := uuid.New()
		backoff := gatewaybackoff.NewCached(nil, time.Second)
		backoff.SetClock(clk.Now)
		backoff.Record(t.Context(), "stripe:backoff:rl", clk.Now().Add(30*time.Second))

		// Open circuit breaker on pspOpen.
		pspOpen := uuid.New()
		breaker := NewBreaker(WithClock(clk))
		cfg := DefaultBreakerConfig()
		breaker.RecordFailure(t.Context(), merchantID, pspOpen, cfg, 0, true)

		candidates := []Candidate{
			{PSPID: pspPrimary, Key: "disarmed"},
			{PSPID: pspSecondary, Key: "held"},
			{PSPID: pspRateLimited, Key: "rl", BackoffKey: "stripe:backoff:rl"},
			{PSPID: pspOpen, Key: "open"},
			{PSPID: pspTertiary, Key: "healthy"},
		}

		res := FilterHealthyCandidates(t.Context(), merchantID, candidates, HealthDeps{
			Posture:         tracked,
			PostureRegistry: reg,
			Backoff:         backoff,
			Breaker:         breaker,
			BreakerConfig:   cfg,
		})

		require.False(t, res.AllOpenFailSafe)
		require.Len(t, res.Healthy, 1)
		require.Equal(t, pspTertiary, res.Healthy[0].PSPID)
		require.False(t, res.Healthy[0].FailSafe)

		require.Len(t, res.Skipped, 4)
		require.Equal(t, SkipReasonDisarmed, res.Skipped[0].Reason)
		require.Equal(t, SkipReasonCredentialsMissing, res.Skipped[1].Reason)
		require.Equal(t, "NMI_KEY", res.Skipped[1].Detail)
		require.Equal(t, SkipReasonRateLimited, res.Skipped[2].Reason)
		require.Equal(t, SkipReasonCircuitOpen, res.Skipped[3].Reason)
	})

	t.Run("all-open fail-safe promotes primary when every candidate is circuit_open", func(t *testing.T) {
		clk := clockwork.NewFakeClockAt(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
		breaker := NewBreaker(WithClock(clk))
		cfg := DefaultBreakerConfig()
		breaker.RecordFailure(t.Context(), merchantID, pspPrimary, cfg, 0, true)
		breaker.RecordFailure(t.Context(), merchantID, pspSecondary, cfg, 0, true)

		res := FilterHealthyCandidates(t.Context(), merchantID, []Candidate{
			{PSPID: pspPrimary, Key: "primary"},
			{PSPID: pspSecondary, Key: "secondary"},
		}, HealthDeps{
			Breaker:       breaker,
			BreakerConfig: cfg,
			IsHeld:        func(uuid.UUID, uuid.UUID) (*holds.PSPHeld, bool) { return nil, false },
		})

		require.True(t, res.AllOpenFailSafe)
		require.Len(t, res.Healthy, 1)
		require.Equal(t, pspPrimary, res.Healthy[0].PSPID)
		require.True(t, res.Healthy[0].FailSafe)
		require.Equal(t, StateOpen, res.Healthy[0].BreakerState)

		require.Len(t, res.Skipped, 1)
		require.Equal(t, pspSecondary, res.Skipped[0].PSPID)
		require.Equal(t, SkipReasonCircuitOpen, res.Skipped[0].Reason)
	})

	t.Run("all-open fail-safe NEVER bypasses disarmed primary", func(t *testing.T) {
		clk := clockwork.NewFakeClockAt(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
		tracked, reg := newDisarmedPosture(t, pspPrimary)
		breaker := NewBreaker(WithClock(clk))
		cfg := DefaultBreakerConfig()
		breaker.RecordFailure(t.Context(), merchantID, pspSecondary, cfg, 0, true)

		// Primary is disarmed, secondary is circuit_open -> primary stays skipped, secondary is promoted.
		res := FilterHealthyCandidates(t.Context(), merchantID, []Candidate{
			{PSPID: pspPrimary, Key: "disarmed-primary"},
			{PSPID: pspSecondary, Key: "open-secondary"},
		}, HealthDeps{
			Posture:         tracked,
			PostureRegistry: reg,
			Breaker:         breaker,
			BreakerConfig:   cfg,
			IsHeld:          func(uuid.UUID, uuid.UUID) (*holds.PSPHeld, bool) { return nil, false },
		})

		require.True(t, res.AllOpenFailSafe)
		require.Len(t, res.Healthy, 1)
		require.Equal(t, pspSecondary, res.Healthy[0].PSPID)
		require.True(t, res.Healthy[0].FailSafe)
		require.Len(t, res.Skipped, 1)
		require.Equal(t, pspPrimary, res.Skipped[0].PSPID)
		require.Equal(t, SkipReasonDisarmed, res.Skipped[0].Reason)

		// Only disarmed candidates -> zero healthy candidates (disarmed is NEVER bypassed).
		onlyDisarmed := FilterHealthyCandidates(t.Context(), merchantID, []Candidate{
			{PSPID: pspPrimary, Key: "disarmed-only"},
		}, HealthDeps{
			Posture:         tracked,
			PostureRegistry: reg,
			Breaker:         breaker,
			BreakerConfig:   cfg,
			IsHeld:          func(uuid.UUID, uuid.UUID) (*holds.PSPHeld, bool) { return nil, false },
		})

		require.False(t, onlyDisarmed.AllOpenFailSafe)
		require.Empty(t, onlyDisarmed.Healthy)
		require.Len(t, onlyDisarmed.Skipped, 1)
		require.Equal(t, SkipReasonDisarmed, onlyDisarmed.Skipped[0].Reason)
	})
}
