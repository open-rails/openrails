package abusestate

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type stubRedisHook struct {
	mu       sync.Mutex
	commands []string
	handle   func(ctx context.Context, cmd redis.Cmder) error
}

func (h *stubRedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *stubRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.mu.Lock()
		h.commands = append(h.commands, cmd.Name())
		fn := h.handle
		h.mu.Unlock()
		if fn != nil {
			return fn(ctx, cmd)
		}
		return errors.New("unexpected redis command: " + cmd.Name())
	}
}

func (h *stubRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func newStubRedis(t *testing.T, handle func(ctx context.Context, cmd redis.Cmder) error) (*redis.Client, *stubRedisHook) {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: 0})
	t.Cleanup(func() { _ = rdb.Close() })
	hook := &stubRedisHook{handle: handle}
	rdb.AddHook(hook)
	return rdb, hook
}

func TestClaimFloorsTTLInRedis(t *testing.T) {
	var seenPX []int64
	rdb, _ := newStubRedis(t, func(_ context.Context, cmd redis.Cmder) error {
		if cmd.Name() != "evalsha" && cmd.Name() != "eval" {
			return errors.New("unexpected command: " + cmd.Name())
		}
		args := cmd.Args()
		// EVALSHA <sha> <numkeys> <key> <now_ms> <next_ms> <px_ms>
		pxArg := args[len(args)-1]
		var px int64
		switch v := pxArg.(type) {
		case int64:
			px = v
		case int:
			px = int64(v)
		case string:
			var err error
			px, err = strconv.ParseInt(v, 10, 64)
			if err != nil {
				return err
			}
		default:
			return errors.New("unexpected px arg type")
		}
		seenPX = append(seenPX, px)
		cmd.(*redis.Cmd).SetVal(int64(0))
		return nil
	})

	s := New(slog.New(slog.DiscardHandler), rdb)
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	for _, next := range []time.Time{now.Add(-time.Second), now, now.Add(100 * time.Millisecond)} {
		if _, ok := s.Claim(t.Context(), "slot", now, next); !ok {
			t.Fatalf("Claim(now, %v) was not granted", next)
		}
	}
	if _, ok := s.Claim(t.Context(), "slot", now, now.Add(5*time.Second)); !ok {
		t.Fatal("Claim(now, now+5s) was not granted")
	}

	if s.Fallbacks() != 0 {
		t.Fatalf("Fallbacks() = %d, want 0", s.Fallbacks())
	}
	wantPX := []int64{1000, 1000, 1000, 10000}
	if len(seenPX) != len(wantPX) {
		t.Fatalf("seenPX = %v, want %v", seenPX, wantPX)
	}
	for i := range wantPX {
		if seenPX[i] != wantPX[i] {
			t.Fatalf("seenPX[%d] = %d, want %d", i, seenPX[i], wantPX[i])
		}
	}
}

func TestKeepIsAtomicInRedis(t *testing.T) {
	stored := map[string][]byte{}
	var seenPX []int64
	rdb, hook := newStubRedis(t, func(_ context.Context, cmd redis.Cmder) error {
		if cmd.Name() != "evalsha" && cmd.Name() != "eval" {
			return errors.New("Keep must use a single Lua script, got: " + cmd.Name())
		}
		args := cmd.Args()
		// EVALSHA <sha> 1 <key> <value> <px_ms>
		key := args[3].(string)
		val, ok := args[4].([]byte)
		if !ok {
			val = []byte(args[4].(string))
		}
		px := args[5].(int64)
		seenPX = append(seenPX, px)
		if existing, exists := stored[key]; exists {
			cmd.(*redis.Cmd).SetVal(string(existing))
			return nil
		}
		stored[key] = append([]byte(nil), val...)
		cmd.(*redis.Cmd).SetVal(string(val))
		return nil
	})

	s := New(slog.New(slog.DiscardHandler), rdb)
	first := []byte{0x00, 0x01, 0xff, 0xfe, 'a', 'b'}
	second := []byte{0x09, 0x08, 0x07}

	got1 := s.Keep(t.Context(), "hmac:key", first, 500*time.Microsecond)
	if !bytes.Equal(got1, first) {
		t.Fatalf("first Keep = %x, want %x", got1, first)
	}
	got2 := s.Keep(t.Context(), "hmac:key", second, time.Minute)
	if !bytes.Equal(got2, first) {
		t.Fatalf("second Keep = %x, want %x (first kept value)", got2, first)
	}
	if s.Fallbacks() != 0 {
		t.Fatalf("Fallbacks() = %d, want 0", s.Fallbacks())
	}
	if len(hook.commands) != 2 {
		t.Fatalf("commands = %v, want exactly 2 single-command script calls", hook.commands)
	}
	if seenPX[0] != 1 || seenPX[1] != 60000 {
		t.Fatalf("seenPX = %v, want [1, 60000]", seenPX)
	}
}

func TestKeepFallsBackToMemoryOnRedisError(t *testing.T) {
	rdb, _ := newStubRedis(t, func(_ context.Context, _ redis.Cmder) error {
		return errors.New("redis down")
	})
	s := New(slog.New(slog.DiscardHandler), rdb)
	v := []byte("secret-bytes")
	if got := s.Keep(t.Context(), "hmac:key", v, time.Minute); !bytes.Equal(got, v) {
		t.Fatalf("Keep = %q, want %q", got, v)
	}
	if s.Fallbacks() != 1 {
		t.Fatalf("Fallbacks() = %d, want 1", s.Fallbacks())
	}
}
