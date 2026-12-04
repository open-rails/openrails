//go:build integration

package admissionstate

import (
	"context"
	"os"
	"testing"
	"time"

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
}
