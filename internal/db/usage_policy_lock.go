package db

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// LockUsagePolicy serializes merchant defaults with customer overrides. The
// external configuration write may need database connections of its own, so
// this session never consumes a slot in the caller's pool or holds a SQL
// transaction open. Closing it releases the advisory lock even after failure.
func (d *DB) LockUsagePolicy(ctx context.Context, merchant billing.MerchantID) (func(), error) {
	return d.lockMerchant(ctx, merchant, "usage policy", false)
}

// LockMerchantConfiguration excludes PSP deletion from merchant document and
// PSP edits. PSP edits, and edits with an explicit Vault revision, share the
// lock and use CAS.
func (d *DB) LockMerchantConfiguration(ctx context.Context, merchant billing.MerchantID, shared bool) (func(), error) {
	return d.lockMerchant(ctx, merchant, "merchant configuration", shared)
}

// LockPSPArchive serializes archive and restore decisions across replicas.
func (d *DB) LockPSPArchive(ctx context.Context, merchant billing.MerchantID) (func(), error) {
	return d.lockMerchant(ctx, merchant, "PSP archive", false)
}

// lockMerchant holds the merchant's advisory lock named name on its own session.
func (d *DB) lockMerchant(ctx context.Context, merchant billing.MerchantID, name string, shared bool) (func(), error) {
	if d == nil || d.pool == nil || merchant.IsZero() {
		return nil, fmt.Errorf("%s lock requires a pool and merchant", name)
	}
	acquire, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	busy := func(err error) bool {
		return errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
	}
	conn, err := d.ConnectSession(acquire)
	if err != nil {
		if busy(err) {
			return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "another edit of this merchant's "+name+" is still running; retry")
		}
		return nil, fmt.Errorf("connect %s lock: %w", name, err)
	}
	close := func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(cleanup)
	}
	key := "openrails:" + strings.ReplaceAll(name, " ", "-") + ":" + d.rw.schema() + ":" + merchant.String()
	q := gen.New(conn)
	if shared {
		err = q.LockMerchantConfigurationShared(acquire, key) //openrails:session conn is a session dialed for the lock
	} else {
		err = q.LockUsagePolicy(acquire, key) //openrails:session conn is a session dialed for the lock
	}
	if err != nil {
		close()
		if busy(err) {
			return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "another edit of this merchant's "+name+" is still running; retry")
		}
		return nil, fmt.Errorf("lock %s: %w", name, err)
	}
	return close, nil
}
