//go:build integration

package admissionstate

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// TestRedis runs the memory store's cases on a disposable Redis
// (OPENRAILS_CRITICAL_REDIS_URL) and deletes its keys.
func TestRedis(t *testing.T) {
	url := os.Getenv("OPENRAILS_CRITICAL_REDIS_URL")
	if url == "" {
		t.Fatal("OPENRAILS_CRITICAL_REDIS_URL must name a disposable Redis")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		iter := rdb.Scan(ctx, 0, prefix+"*", 1000).Iterator()
		for iter.Next(ctx) {
			rdb.Del(ctx, iter.Val())
		}
		_ = rdb.Close()
	})
	exercise(t, New(rdb))
	t.Run("redis_eviction_before_release_clamps_at_zero", func(t *testing.T) {
		ctx := t.Context()
		s := New(rdb)
		m, c := uuid.New(), uuid.New()
		fixed := Throttle{Meter: "evict_votes", Fixed: true, WindowSeconds: 86400}
		if refused := must(s.Take(ctx, m, c, t0, "ev1", []Take{{Throttle: fixed, Allowance: "votes", Capacity: 5, Units: 3}})); refused != -1 {
			t.Fatalf("take refused at %d", refused)
		}
		// Simulate LRU eviction of the throttle hash while the take record survives.
		tk := throttleKey(m, c, fixed)
		if err := rdb.Del(ctx, tk).Err(); err != nil {
			t.Fatal(err)
		}
		if gave := must(s.Release(ctx, m, c, t0, "ev1", true)); len(gave) != 1 {
			t.Fatalf("release gave %v, want 1 meter", gave)
		}
		// Throttle key must not be resurrected with a negative count.
		if exists := must(rdb.Exists(ctx, tk).Result()); exists != 0 {
			t.Fatalf("evicted throttle key was resurrected: %v", must(rdb.HGetAll(ctx, tk).Result()))
		}
		rd := must(s.Read(ctx, t0, []ReadRequest{{Merchant: m, Customer: c, SkipHolds: true, Throttles: []Throttle{fixed}, Capacities: []int64{5}}}))[0]
		if rd.Levels[0].Used != 0 {
			t.Fatalf("used after release of evicted key = %d, want 0", rd.Levels[0].Used)
		}
	})
	t.Run("redis_replace_prunes_expired_streams", func(t *testing.T) {
		ctx := t.Context()
		s := New(rdb)
		m, c, dead, live := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		if err := s.ReplaceHolds(ctx, m, dead, t0, []Hold{{Customer: c, Allowance: "votes", Unit: "votes", Amount: 5}}); err != nil {
			t.Fatal(err)
		}
		if err := s.ReplaceHolds(ctx, m, live, t0.Add(Lease), []Hold{{Customer: c, Allowance: "votes", Unit: "votes", Amount: 2}}); err != nil {
			t.Fatal(err)
		}
		fields := must(rdb.HGetAll(ctx, holdsKey(m, c)).Result())
		if len(fields) != 2 {
			t.Fatalf("expected only live stream's 2 fields (h| and x|), got %v", fields)
		}
		if _, hasDead := fields["x|"+dead.String()]; hasDead {
			t.Fatalf("dead stream lease was not pruned: %v", fields)
		}
	})
}
