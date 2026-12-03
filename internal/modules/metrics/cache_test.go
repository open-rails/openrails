package metrics

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type cacheRedisHook struct {
	handle func(ctx context.Context, cmd redis.Cmder) error
}

func (h *cacheRedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *cacheRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		return h.handle(ctx, cmd)
	}
}

func (h *cacheRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func newTestResultCache(t *testing.T, handle func(ctx context.Context, cmd redis.Cmder) error) *resultCache {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: 0})
	t.Cleanup(func() { _ = rdb.Close() })
	rdb.AddHook(&cacheRedisHook{handle: handle})
	return &resultCache{
		rdb:     rdb,
		now:     func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC) },
		memory:  map[string]cachedResult{},
		pending: map[string]*flight{},
	}
}

func TestResultCacheLockUsesShortTTLUniqueTokenAndCompareAndDelete(t *testing.T) {
	var (
		mu          sync.Mutex
		locks       = map[string]string{}
		tokens      []string
		lockTTLs    []time.Duration
		releaseHits int
	)

	cache := newTestResultCache(t, func(_ context.Context, cmd redis.Cmder) error {
		mu.Lock()
		defer mu.Unlock()
		switch cmd.Name() {
		case "get":
			cmd.(*redis.StringCmd).SetErr(redis.Nil)
			return redis.Nil
		case "set":
			args := cmd.Args()
			key := args[1].(string)
			val := fmt.Sprint(args[2])
			// SetNX emits: set <key> <val> ex <secs> nx (or px <ms> nx)
			if len(args) >= 6 && args[5] == "nx" {
				if ttl, ok := args[4].(int64); ok {
					unit := time.Millisecond
					if args[3] == "ex" {
						unit = time.Second
					}
					lockTTLs = append(lockTTLs, time.Duration(ttl)*unit)
				}
				if _, held := locks[key]; held {
					cmd.(*redis.BoolCmd).SetVal(false)
					return nil
				}
				locks[key] = val
				tokens = append(tokens, val)
				cmd.(*redis.BoolCmd).SetVal(true)
				return nil
			}
			// Cache put: ignore storage so second call recomputes.
			cmd.(*redis.StatusCmd).SetVal("OK")
			return nil
		case "evalsha", "eval":
			args := cmd.Args()
			// EVALSHA <sha> 1 <lockKey> <token>
			key := args[3].(string)
			tok := fmt.Sprint(args[4])
			if locks[key] == tok {
				delete(locks, key)
				releaseHits++
				cmd.(*redis.Cmd).SetVal(int64(1))
				return nil
			}
			cmd.(*redis.Cmd).SetVal(int64(0))
			return nil
		default:
			return errors.New("unexpected command: " + cmd.Name())
		}
	})

	want := &Result{Grain: "day"}
	got, err := cache.do(t.Context(), "k1", func(context.Context) (*Result, error) { return want, nil })
	if err != nil {
		t.Fatalf("first do: %v", err)
	}
	if got != want {
		t.Fatalf("first do returned unexpected result")
	}

	// Simulate lock expiry + takeover by another replica mid-compute on the second call.
	got, err = cache.do(t.Context(), "k1", func(context.Context) (*Result, error) {
		mu.Lock()
		locks["k1:computing"] = "other-replica-token"
		mu.Unlock()
		return want, nil
	})
	if err != nil {
		t.Fatalf("second do: %v", err)
	}
	if got != want {
		t.Fatalf("second do returned unexpected result")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(tokens) != 2 || tokens[0] == "" || tokens[0] == "1" || tokens[0] == tokens[1] {
		t.Fatalf("tokens = %v, want two distinct non-static tokens", tokens)
	}
	for i, ttl := range lockTTLs {
		if ttl != computeLockTTL {
			t.Fatalf("lockTTLs[%d] = %v, want %v", i, ttl, computeLockTTL)
		}
	}
	if releaseHits != 1 {
		t.Fatalf("releaseHits = %d, want 1 (second attempt must not delete another replica's lock)", releaseHits)
	}
	if locks["k1:computing"] != "other-replica-token" {
		t.Fatalf("other replica's lock was overwritten or deleted: %q", locks["k1:computing"])
	}
}

func TestResultCacheUnlockHasBoundedTimeout(t *testing.T) {
	var unlockDeadline time.Time
	var unlockHasDeadline bool
	cache := newTestResultCache(t, func(ctx context.Context, cmd redis.Cmder) error {
		switch cmd.Name() {
		case "get":
			cmd.(*redis.StringCmd).SetErr(redis.Nil)
			return redis.Nil
		case "set":
			if len(cmd.Args()) >= 6 && cmd.Args()[5] == "nx" {
				cmd.(*redis.BoolCmd).SetVal(true)
				return nil
			}
			cmd.(*redis.StatusCmd).SetVal("OK")
			return nil
		case "evalsha", "eval":
			unlockDeadline, unlockHasDeadline = ctx.Deadline()
			// Confirm unlock survives a canceled caller context until its own deadline.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			cmd.(*redis.Cmd).SetVal(int64(1))
			return nil
		default:
			return errors.New("unexpected command: " + cmd.Name())
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	wantErr := errors.New("caller went away")
	_, err := cache.do(ctx, "k-cancel", func(context.Context) (*Result, error) {
		cancel()
		return nil, wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("do err = %v, want %v", err, wantErr)
	}
	if !unlockHasDeadline {
		t.Fatal("unlock context had no deadline")
	}
	if remaining := time.Until(unlockDeadline); remaining <= 0 || remaining > computeUnlockTimeout+time.Second {
		t.Fatalf("unlock deadline remaining = %v, want within (0, %v]", remaining, computeUnlockTimeout)
	}
	cache.mu.Lock()
	_, stuck := cache.pending["k-cancel"]
	cache.mu.Unlock()
	if stuck {
		t.Fatal("pending flight remained stuck after unlock")
	}
}

func TestResultCacheFallsBackOnRedisError(t *testing.T) {
	cache := newTestResultCache(t, func(_ context.Context, _ redis.Cmder) error {
		return errors.New("redis unreachable")
	})
	want := &Result{Grain: "day"}
	got, err := cache.do(t.Context(), "k-err", func(context.Context) (*Result, error) { return want, nil })
	if err != nil {
		t.Fatalf("do with failing redis: %v", err)
	}
	if got != want {
		t.Fatal("do did not return computed result on redis error")
	}
}
