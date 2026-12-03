package pgsession

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/internal/retry"
	"github.com/stretchr/testify/require"
)

func TestPaceReconnectsAfterStartupRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, err := pgxpool.ParseConfig("postgres://127.0.0.1/database?sslmode=disable")
		require.NoError(t, err)
		calls := 0
		cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
			calls++
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				backend := pgproto3.NewBackend(server, server)
				if _, err := backend.ReceiveStartupMessage(); err != nil {
					return
				}
				backend.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "57P03", Message: "the database system is starting up"})
				_ = backend.Flush()
			}()
			return client, nil
		}
		PaceReconnects(cfg)
		connect := func() {
			conn, err := pgx.ConnectConfig(t.Context(), cfg.Copy().ConnConfig)
			require.Nil(t, conn)
			var rejected *pgconn.PgError
			require.ErrorAs(t, err, &rejected)
			require.Equal(t, "57P03", rejected.Code)
		}
		connect()
		connect()
		require.Equal(t, 1, calls, "an immediate retry uses the last startup failure")
		time.Sleep(retry.Base)
		connect()
		require.Equal(t, 2, calls, "the next probe reaches PostgreSQL again")
	})
}

func TestPaceReconnects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, err := pgxpool.ParseConfig("postgres://example.invalid/database")
		require.NoError(t, err)
		const primary = "primary.invalid:5432"
		const secondary = "secondary.invalid:5432"
		refused := errors.New("connection refused")
		calls := map[string]int{}
		probing := make(chan struct{})
		release := make(chan struct{})
		defer close(release)
		cfg.ConnConfig.DialFunc = func(ctx context.Context, _, address string) (net.Conn, error) {
			calls[address]++
			if address == primary {
				switch calls[address] {
				case 1:
					return nil, refused
				case 2:
					close(probing)
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			conn, peer := net.Pipe()
			_ = peer.Close()
			return conn, nil
		}
		PaceReconnects(cfg)
		dial, dialClone := cfg.ConnConfig.DialFunc, cfg.Copy().ConnConfig.DialFunc
		ctx := t.Context()

		_, err = dial(ctx, "tcp", primary)
		require.ErrorIs(t, err, refused)
		_, err = dialClone(ctx, "tcp", primary)
		require.ErrorIs(t, err, refused)
		require.Equal(t, 1, calls[primary], "clones share the same cooldown")

		conn, err := dialClone(ctx, "tcp", secondary)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		require.Equal(t, 1, calls[secondary], "another endpoint can still connect")

		time.Sleep(retry.Max)
		result := make(chan error, 1)
		go func() {
			conn, err := dialClone(ctx, "tcp", primary)
			if conn != nil {
				_ = conn.Close()
			}
			result <- err
		}()
		<-probing
		_, err = dial(ctx, "tcp", primary)
		require.ErrorIs(t, err, refused)
		require.Equal(t, 2, calls[primary], "only one caller probes the failed endpoint")
		release <- struct{}{}
		require.NoError(t, <-result)

		conn, err = dial(ctx, "tcp", primary)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		require.Equal(t, 3, calls[primary], "a successful probe clears the cooldown")
	})
}

func TestPaceReconnectsDeadlineAndCanceledProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, err := pgxpool.ParseConfig("postgres://example.invalid/database")
		require.NoError(t, err)
		const address = "primary.invalid:5432"
		dialTimeout := errors.New("dial tcp: i/o timeout")
		calls := 0
		probing := make(chan struct{})
		cfg.ConnConfig.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
			calls++
			switch calls {
			case 1:
				<-ctx.Done()
				return nil, ctx.Err()
			case 2:
				conn, peer := net.Pipe()
				_ = peer.Close()
				return conn, nil
			case 3:
				return nil, dialTimeout
			case 4:
				close(probing)
				<-ctx.Done()
				return nil, ctx.Err()
			case 5:
				<-ctx.Done()
				return nil, ctx.Err()
			default:
				conn, peer := net.Pipe()
				_ = peer.Close()
				return conn, nil
			}
		}
		PaceReconnects(cfg)
		dial := cfg.ConnConfig.DialFunc
		ctx := t.Context()

		// A single caller's short deadline must not open a pool-wide cooldown.
		timed, cancelTimeout := context.WithTimeout(ctx, time.Millisecond)
		defer cancelTimeout()
		_, err = dial(timed, "tcp", address)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		conn, err := dial(ctx, "tcp", address)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		require.Equal(t, 2, calls, "a short caller deadline does not poison subsequent healthy callers")

		// A dial failure while the caller context is live opens the cooldown.
		_, err = dial(ctx, "tcp", address)
		require.ErrorIs(t, err, dialTimeout)
		_, err = dial(ctx, "tcp", address)
		require.ErrorIs(t, err, dialTimeout)
		require.Equal(t, 3, calls, "a server dial timeout opens a cooldown")

		// Canceling a probe permits the next caller to try.
		time.Sleep(retry.Max)
		probe, cancelProbe := context.WithCancel(ctx)
		defer cancelProbe()
		result := make(chan error, 1)
		go func() {
			_, err := dial(probe, "tcp", address)
			result <- err
		}()
		<-probing
		cancelProbe()
		require.ErrorIs(t, <-result, context.Canceled)

		// A probe whose own short deadline expires also releases probing.
		timedProbe, cancelTimedProbe := context.WithTimeout(ctx, time.Millisecond)
		defer cancelTimedProbe()
		_, err = dial(timedProbe, "tcp", address)
		require.ErrorIs(t, err, context.DeadlineExceeded)

		conn, err = dial(ctx, "tcp", address)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		require.Equal(t, 6, calls, "canceling or timing out a probe permits the next caller to try")
	})
}

func TestPaceReconnectsConnectTimeoutAndNilDialFunc(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, err := pgxpool.ParseConfig("postgres://127.0.0.1/database?sslmode=disable&connect_timeout=1")
		require.NoError(t, err)
		calls := 0
		cfg.ConnConfig.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
			calls++
			<-ctx.Done()
			return nil, ctx.Err()
		}
		PaceReconnects(cfg)

		// ConnectTimeout expiring while the caller context is healthy opens cooldown.
		_, err = pgx.ConnectConfig(t.Context(), cfg.Copy().ConnConfig)
		require.Error(t, err)
		_, err = pgx.ConnectConfig(t.Context(), cfg.Copy().ConnConfig)
		require.Error(t, err)
		require.Equal(t, 1, calls, "a ConnectTimeout dial failure opens cooldown")
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	go func() {
		if c, acceptErr := listener.Accept(); acceptErr == nil {
			_ = c.Close()
		}
	}()
	cfg, err := pgxpool.ParseConfig("postgres://127.0.0.1/database")
	require.NoError(t, err)
	cfg.ConnConfig.DialFunc = nil
	PaceReconnects(cfg)
	conn, err := cfg.ConnConfig.DialFunc(t.Context(), "tcp", listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}
