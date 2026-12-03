package pgsession

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/internal/retry"
)

type dialFailure struct {
	err     error
	next    time.Time
	attempt int
	probing bool
}

// PaceReconnects applies to a pool before it opens. Clones share the same
// backoff per address, including the worker and listener connections. While
// an address is down, one caller dials again and the others fail promptly.
func PaceReconnects(cfg *pgxpool.Config) {
	dial := cfg.ConnConfig.DialFunc
	var mu sync.Mutex
	failed := map[string]*dialFailure{}
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mu.Lock()
		previous := failed[address]
		if previous != nil {
			if previous.probing || time.Now().Before(previous.next) {
				mu.Unlock()
				return nil, previous.err
			}
			previous.probing = true
		}
		mu.Unlock()

		conn, err := dial(ctx, network, address)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err == nil:
			delete(failed, address)
		case failed[address] != previous:
			// Another dial already recorded this address's new state.
		case ctx.Err() == context.Canceled:
			if previous != nil {
				previous.probing = false
			}
		default:
			attempt := 0
			if previous != nil {
				attempt = previous.attempt
			}
			delay := retry.Backoff(attempt, retry.Base, retry.Max)
			failed[address] = &dialFailure{err: err, next: time.Now().Add(max(delay, retry.Base)), attempt: attempt + 1}
		}
		return conn, err
	}
}
