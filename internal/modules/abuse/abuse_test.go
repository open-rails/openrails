package abuse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/captcha"
)

func TestRecordInvoiceDeclineDoesNotDoubleCountAcrossUTCMidnight(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 7, 23, 59, 59, 0, time.UTC)
	state := abusestate.New(slog.New(slog.DiscardHandler), nil)
	state.SetClock(func() time.Time { return now })
	challenges := captcha.NewChallengeStore(slog.New(slog.DiscardHandler), state)

	cfg := DefaultCardAbuseConfig()
	cfg.CaptchaAfter = 1
	cfg.BlockAfter = 6
	guard := NewCardAbuseGuard(slog.New(slog.DiscardHandler), state, challenges, cfg)

	mid := uuid.New()
	opID := uuid.New()
	subjects := []string{"ip:sub1"}

	// First observation at 23:59:59 UTC records the failure and challenges the subject.
	guard.RecordInvoiceDecline(ctx, mid, opID, subjects, false)
	require.True(t, challenges.IsChallenged(ctx, "ip:sub1"))
	challenges.ClearChallenged(ctx, "ip:sub1")
	require.False(t, challenges.IsChallenged(ctx, "ip:sub1"))

	// Second concurrent observation of the same operation at 00:00:01 UTC must
	// be deduplicated (clock-aligned 24h Count would have reset at UTC midnight
	// and re-triggered RecordChargeFailure).
	now = now.Add(2 * time.Second)
	guard.RecordInvoiceDecline(ctx, mid, opID, subjects, false)
	require.False(t, challenges.IsChallenged(ctx, "ip:sub1"), "same invoice decline across UTC midnight must not double-count")

	// A distinct operation at 00:00:01 UTC DOES record and trigger the challenge.
	guard.RecordInvoiceDecline(ctx, mid, uuid.New(), subjects, false)
	require.True(t, challenges.IsChallenged(ctx, "ip:sub1"))
}

func TestFailureLedgerAttackModeCappedAndDecaysExactly(t *testing.T) {
	ctx := t.Context()
	t0 := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(t0)
	state := abusestate.New(slog.New(slog.DiscardHandler), nil)
	state.SetClock(clock.Now)

	cfg := DefaultCardAbuseConfig()
	cfg.GlobalAttackAfter = 20
	cfg.GlobalAttackSubjects = 5
	cfg.GlobalWindow = 24 * time.Hour

	ledger := NewFailureLedger(state, clock, cfg)
	mid := uuid.New()

	// 19 failures from 10 distinct customers & IPs: below GlobalAttackAfter=20.
	for i := range 19 {
		ledger.Record(ctx, mid,
			MerchantSubject,
			CustomerSubject(fmt.Sprintf("c-%d", i%10)),
			AddressSubject(fmt.Sprintf("203.0.113.%d", (i%10)+1)),
		)
	}
	require.False(t, ledger.AttackMode(ctx, mid))

	// Botnet flood: 500 more failures across 50 distinct customers & IPs.
	for i := range 500 {
		ledger.Record(ctx, mid,
			MerchantSubject,
			CustomerSubject(fmt.Sprintf("bot-%d", i%50)),
			AddressSubject(fmt.Sprintf("198.51.100.%d", (i%50)+1)),
		)
	}
	require.True(t, ledger.AttackMode(ctx, mid))

	// Underlying sets must be capped at their thresholds.
	counts := state.Marked(ctx, clock.Now(),
		attackKey(mid, "failures"),
		attackKey(mid, "customers"),
		attackKey(mid, "addresses"),
	)
	require.Equal(t, []int64{cfg.GlobalAttackAfter, cfg.GlobalAttackSubjects, cfg.GlobalAttackSubjects}, counts)

	// One straggler failure at t=+12h keeps attack mode active while t=0 entries live.
	clock.Advance(12 * time.Hour)
	ledger.Record(ctx, mid, MerchantSubject, CustomerSubject("straggler"), AddressSubject("192.0.2.99"))
	require.True(t, ledger.AttackMode(ctx, mid))

	// At t=+24h+1s, all t=0 flood entries expire; only 1 straggler remains -> AttackMode ends.
	clock.Advance(12*time.Hour + time.Second)
	require.False(t, ledger.AttackMode(ctx, mid))
}

type keepCountingHook struct {
	mu     sync.Mutex
	values map[string][]byte
	keeps  atomic.Int64
}

func (h *keepCountingHook) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no dial") }
}

func (h *keepCountingHook) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		switch cmd.Name() {
		case "ping":
			cmd.(*redis.StatusCmd).SetVal("PONG")
		case "evalsha", "eval":
			args := cmd.Args()
			key := fmt.Sprint(args[3])
			val := fmt.Sprint(args[4])
			h.keeps.Add(1)
			h.mu.Lock()
			if kept, ok := h.values[key]; ok {
				cmd.(*redis.Cmd).SetVal(string(kept))
			} else {
				h.values[key] = []byte(val)
				cmd.(*redis.Cmd).SetVal(val)
			}
			h.mu.Unlock()
		}
		return nil
	}
}

func (h *keepCountingHook) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(context.Context, []redis.Cmder) error { return nil }
}

func TestFailureLedgerNetworkCachesKeyInMemory(t *testing.T) {
	ctx := t.Context()
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(t0)

	hook := &keepCountingHook{values: map[string][]byte{}}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: 0})
	rdb.AddHook(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	state := abusestate.New(slog.New(slog.DiscardHandler), rdb)
	state.SetClock(clock.Now)
	require.NoError(t, state.Probe(ctx))

	ledger := NewFailureLedger(state, clock, DefaultCardAbuseConfig())
	mid := uuid.New()

	h1 := ledger.Network(ctx, mid, "203.0.113.10")
	h2 := ledger.Network(ctx, mid, "203.0.113.20") // same /24 -> same network hash
	h3 := ledger.Network(ctx, mid, "203.0.114.10") // different /24 -> different hash
	require.NotEmpty(t, h1)
	require.Equal(t, h1, h2)
	require.NotEqual(t, h1, h3)
	require.EqualValues(t, 1, hook.keeps.Load(), "repeated Network() calls within 1 minute must use cached key")

	// Next UTC day rotates to a fresh Redis key.
	clock.Advance(24 * time.Hour)
	hNextDay := ledger.Network(ctx, mid, "203.0.113.10")
	require.NotEmpty(t, hNextDay)
	require.NotEqual(t, h1, hNextDay)
	require.EqualValues(t, 2, hook.keeps.Load())
}
