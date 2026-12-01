package db

import (
	"context"
	"fmt"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// LockUsagePolicy serializes merchant defaults with customer overrides. The
// external configuration write may need database connections of its own, so
// this session never consumes a slot in the caller's pool or holds a SQL
// transaction open. Closing it releases the advisory lock even after failure.
func (d *DB) LockUsagePolicy(ctx context.Context, merchant billing.MerchantID) (func(), error) {
	return d.lockMerchant(ctx, merchant, "usage policy", "openrails:usage-policy:")
}

// LockMerchantConfiguration serializes merchant document edits without a revision.
func (d *DB) LockMerchantConfiguration(ctx context.Context, merchant billing.MerchantID) (func(), error) {
	return d.lockMerchant(ctx, merchant, "merchant configuration", "openrails:merchant-configuration:")
}

func (d *DB) lockMerchant(ctx context.Context, merchant billing.MerchantID, name, prefix string) (func(), error) {
	if d == nil || d.pool == nil || merchant.IsZero() {
		return nil, fmt.Errorf("%s lock requires a pool and merchant", name)
	}
	acquire, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := d.ConnectSession(acquire)
	if err != nil {
		return nil, fmt.Errorf("connect %s lock: %w", name, err)
	}
	close := func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(cleanup)
	}
	key := prefix + d.rw.schema() + ":" + merchant.String()
	if err := gen.New(conn).LockUsagePolicy(acquire, key); err != nil {
		close()
		return nil, fmt.Errorf("lock %s: %w", name, err)
	}
	return close, nil
}
