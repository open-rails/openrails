package pgsession

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/internal/retry"
	"github.com/stretchr/testify/require"
)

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
		calls := 0
		probing := make(chan struct{})
		cfg.ConnConfig.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
			calls++
			switch calls {
			case 1:
				<-ctx.Done()
				return nil, ctx.Err()
			case 2:
				close(probing)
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

		timed, cancelTimeout := context.WithTimeout(ctx, time.Millisecond)
		defer cancelTimeout()
		_, err = dial(timed, "tcp", address)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		_, err = dial(ctx, "tcp", address)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 1, calls, "a timed-out dial opens a cooldown")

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

		conn, err := dial(ctx, "tcp", address)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		require.Equal(t, 3, calls, "canceling a probe permits the next caller to try")
	})
}
