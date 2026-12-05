package gateview

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestSentinelKeySharesHashTag(t *testing.T) {
	s := New(nil, "app:", "m1", "ust_1")
	k := s.Key("c1", "balance", "USD", "", nil)
	got := sentinelKey(k)
	want := "app:{m1:c1}:sentinel"
	if got != want {
		t.Fatalf("sentinelKey(%q) = %q, want %q", k, got, want)
	}
}

func TestWriteScriptRefusesStaleEpochSet(t *testing.T) {
	rawURL := os.Getenv("OPENRAILS_CRITICAL_REDIS_URL")
	if rawURL == "" {
		t.Skip("OPENRAILS_CRITICAL_REDIS_URL not set")
	}
	opts, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { _ = rdb.Close() })

	ctx := t.Context()
	prefix := "unit-gateview:" + uuid.NewString() + ":"
	scope := uuid.NewString()
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for it := rdb.Scan(cctx, 0, prefix+"*", 1000).Iterator(); it.Next(cctx); {
			rdb.Del(cctx, it.Val())
		}
	})

	a := New(rdb, prefix, scope, "ust_a")
	b := New(rdb, prefix, scope, "ust_b")
	key := a.Key("cust-1", "balance", "USD", "", nil)
	sent := sentinelKey(key)

	// Both join E1.
	t0 := time.Now().Add(-time.Second)
	ans := Answer{Standing: 100, AsOf: t0, Version: 10, CoveredSeq: 10}
	a.Publish(ctx, map[string]Answer{key: ans}, nil, 0)
	b.Publish(ctx, map[string]Answer{key: ans}, nil, 0)
	e1 := a.Epoch()
	if e1 == "" {
		t.Fatal("expected initialized epoch E1")
	}

	// Advance Redis to E2 and have A hold 80 under E2.
	e2, err := a.evalLoad(ctx, bumpEpochScript, []string{a.epochKey()}, e1, uuid.NewString()).Text()
	if err != nil {
		t.Fatal(err)
	}
	if e2 == e1 {
		t.Fatalf("expected bumped epoch != %q", e1)
	}
	if err := a.adoptEpochAndRewrite(ctx, e2); err != nil {
		t.Fatal(err)
	}
	refused, err := a.Admit(ctx, []Claim{{Key: key, Cost: 80, Answer: Answer{Standing: 100, AsOf: t0, Version: 10, CoveredSeq: 10, Epoch: e2}}})
	if err != nil || refused >= 0 {
		t.Fatalf("a.Admit under E2: refused=%d err=%v (e1=%q e2=%q a.Epoch=%q sent=%q key=%v)",
			refused, err, e1, e2, a.Epoch(), rdb.Get(ctx, sent).Val(), rdb.HGetAll(ctx, key).Val())
	}

	// Simulate an in-flight stale writeScript(mode='set', ep=E1) arriving late
	// from Replica B: MUST return -1 and MUST NOT overwrite sentinel or delete
	// A's 80 hold under E2!
	got, err := b.evalLoad(ctx, writeScript, []string{sent, key},
		b.stream, e1, holdLease.Milliseconds(), idle.Milliseconds(),
		"set", int64(5), "", int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), "", 0).Int()
	if err != nil {
		t.Fatal(err)
	}
	if got != -1 {
		t.Fatalf("stale writeScript(mode=set, ep=%s) returned %d, want -1", e1, got)
	}
	curSent, err := rdb.Get(ctx, sent).Result()
	if err != nil || curSent != e2 {
		t.Fatalf("sentinel = %q (err=%v), want %q", curSent, err, e2)
	}
	recA, err := a.Recorded(ctx, key)
	if err != nil || recA != 80 {
		t.Fatalf("A's recorded hold = %d (err=%v), want 80", recA, err)
	}
}

func TestRunExitsPromptlyOnStop(t *testing.T) {
	rawURL := os.Getenv("OPENRAILS_CRITICAL_REDIS_URL")
	if rawURL == "" {
		t.Skip("OPENRAILS_CRITICAL_REDIS_URL not set")
	}
	opts, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { _ = rdb.Close() })

	s := New(rdb, "unit-stop:"+uuid.NewString()+":", uuid.NewString(), "ust_stop")
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		s.Run(stop)
		close(done)
	}()
	// Give watchWipes time to subscribe to Redis Pub/Sub.
	time.Sleep(50 * time.Millisecond)
	close(stop)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Store.Run did not exit within 1s after stop closed (watchWipes/PubSub leak)")
	}
}
