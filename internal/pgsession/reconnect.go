package pgsession

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/multitracer"
	"github.com/jackc/pgx/v5/pgconn"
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
// backoff for failed TCP dials and for PostgreSQL refusing startup connections.
func PaceReconnects(cfg *pgxpool.Config) {
	dial := cfg.ConnConfig.DialFunc
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	tracer := &multitracer.Tracer{}
	if cfg.ConnConfig.Tracer != nil {
		tracer = multitracer.New(cfg.ConnConfig.Tracer)
	}
	tracer.ConnectTracers = append(tracer.ConnectTracers, &startupBackoff{})
	cfg.ConnConfig.Tracer = tracer
	var mu sync.Mutex
	failed := map[string]*dialFailure{}
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attempt, _ := ctx.Value(startupAttemptKey{}).(*startupAttempt)
		if attempt != nil && attempt.refusal != nil {
			return nil, attempt.refusal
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
		case callerEnded(ctx, attempt):
			if previous != nil {
				previous.probing = false
			}
		default:
			failed[address] = nextFailure(err, previous)
		}
		return conn, err
	}
}

// callerEnded reports whether the caller's own context expired or canceled,
// as opposed to a server refusal or pgconn's ConnectTimeout firing while the
// caller is still live.
func callerEnded(ctx context.Context, attempt *startupAttempt) bool {
	if attempt != nil && attempt.callerErr != nil {
		return attempt.callerErr() != nil
	}
	return ctx.Err() != nil
}

func nextFailure(err error, previous *dialFailure) *dialFailure {
	attempt := 0
	if previous != nil {
		attempt = previous.attempt
	}
	delay := retry.Backoff(attempt, retry.Base, retry.Max)
	return &dialFailure{err: err, next: time.Now().Add(max(delay, retry.Base)), attempt: attempt + 1}
}

type startupAttemptKey struct{}

type startupAttempt struct {
	previous  *dialFailure
	refusal   error
	callerErr func() error
}

// A PostgreSQL server in recovery can accept TCP and reject the startup
// handshake. Track that result across clones of the same connection config.
type startupBackoff struct {
	mu     sync.Mutex
	failed *dialFailure
}

func (b *startupBackoff) TraceConnectStart(ctx context.Context, _ pgx.TraceConnectStartData) context.Context {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := &startupAttempt{previous: b.failed, callerErr: ctx.Err}
	if a.previous != nil {
		if a.previous.probing || time.Now().Before(a.previous.next) {
			a.refusal = a.previous.err
		} else {
			a.previous.probing = true
		}
	}
	return context.WithValue(ctx, startupAttemptKey{}, a)
}

func (b *startupBackoff) TraceConnectEnd(ctx context.Context, result pgx.TraceConnectEndData) {
	a, _ := ctx.Value(startupAttemptKey{}).(*startupAttempt)
	if a == nil || a.refusal != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var pgErr *pgconn.PgError
	switch {
	case result.Err == nil:
		b.failed = nil
	case b.failed != a.previous:
		// Another connection already recorded the new state.
	case errors.As(result.Err, &pgErr) && pgErr.Code == "57P03":
		b.failed = nextFailure(pgErr, a.previous)
	case a.previous != nil:
		a.previous.probing = false
	}
}
