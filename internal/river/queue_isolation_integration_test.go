//go:build integration

package riverjobs

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/migrate"
)

type blockingConvergeWorker struct {
	WorkerDefaults[jobargs.SubscriptionConvergeArgs]
	started chan struct{}
	release <-chan struct{}
	ran     atomic.Int32
}

func (w *blockingConvergeWorker) Work(ctx context.Context, _ *river.Job[jobargs.SubscriptionConvergeArgs]) error {
	w.ran.Add(1)
	select {
	case w.started <- struct{}{}:
	default:
	}
	select {
	case <-w.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type signalWorker[T river.JobArgs] struct {
	WorkerDefaults[T]
	done chan string
}

func (w *signalWorker[T]) Work(_ context.Context, job *river.Job[T]) error {
	w.done <- job.Kind
	return nil
}

// TestConvergeBurstDoesNotStarveBillingQueue proves that saturating every slot
// of QueueConverge with slow subscription_converge jobs never blocks psp_reads,
// psp_history, psp_catch_up, or mrr_projector on QueueBilling.
func TestConvergeBurstDoesNotStarveBillingQueue(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_iso_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	convergeWorkers := 2
	convergeW := &blockingConvergeWorker{
		started: make(chan struct{}, 16),
		release: release,
	}
	billingDone := make(chan string, 16)

	workers := river.NewWorkers()
	river.AddWorker(workers, convergeW)
	river.AddWorker(workers, &signalWorker[jobargs.CustomerConvergeArgs]{done: make(chan string, 16)})
	river.AddWorker(workers, &signalWorker[jobargs.PSPReadsArgs]{done: billingDone})
	river.AddWorker(workers, &signalWorker[jobargs.PSPHistoryArgs]{done: billingDone})
	river.AddWorker(workers, &signalWorker[jobargs.PSPCatchUpArgs]{done: billingDone})
	river.AddWorker(workers, &signalWorker[MRRProjectorArgs]{done: billingDone})

	client, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{
		Schema:            schema,
		Logger:            logger,
		Workers:           workers,
		FetchCooldown:     20 * time.Millisecond,
		FetchPollInterval: 50 * time.Millisecond,
		Queues: map[string]river.QueueConfig{
			QueueBilling:  {MaxWorkers: 4},
			QueueConverge: {MaxWorkers: convergeWorkers},
		},
	})
	require.NoError(t, err)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.StopAndCancel(stopCtx)
	})

	mid, psp := uuid.New(), uuid.New()
	// Enqueue 6 blocking subscription_converge jobs (3x convergeWorkers) plus
	// customer_converge jobs to completely saturate QueueConverge.
	for i := range 6 {
		err := jobargs.EnqueueWake(ctx, jobargs.WakeClient{River: client}, jobargs.SubscriptionConvergeArgs{
			MerchantID:            mid,
			PSPID:                 psp,
			Rail:                  "nmi",
			SubscriptionReference: fmt.Sprintf("gap-%d", i),
		}, time.Millisecond)
		require.NoError(t, err)
	}
	_, err = client.Insert(ctx, jobargs.CustomerConvergeArgs{MerchantID: mid, CustomerID: uuid.New()}, nil)
	require.NoError(t, err)

	// Wait until every QueueConverge worker slot is occupied and blocked.
	for range convergeWorkers {
		select {
		case <-convergeW.started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for QueueConverge slots to saturate")
		}
	}

	// While QueueConverge is 100% blocked, insert all four critical catch-up /
	// projection jobs using their production InsertOpts and assert every one
	// completes promptly on QueueBilling.
	for _, args := range []river.JobArgs{
		jobargs.PSPReadsArgs{MerchantID: mid, PSPID: psp},
		jobargs.PSPHistoryArgs{MerchantID: mid, PSPID: psp},
		jobargs.PSPCatchUpArgs{MerchantID: mid, PSPID: psp},
		MRRProjectorArgs{},
	} {
		res, err := client.Insert(ctx, args, nil)
		require.NoError(t, err)
		require.Equal(t, QueueBilling, res.Job.Queue, "job %s must run on billing queue", args.Kind())
		require.Equal(t, 1, res.Job.Priority, "job %s must run at priority 1", args.Kind())
	}

	got := map[string]bool{}
	deadline := time.After(5 * time.Second)
	for len(got) < 4 {
		select {
		case kind := <-billingDone:
			got[kind] = true
		case <-deadline:
			t.Fatalf("billing jobs starved while QueueConverge was saturated; completed=%v", got)
		}
	}
	require.True(t, got[jobargs.KindPSPReads])
	require.True(t, got[jobargs.KindPSPHistory])
	require.True(t, got[jobargs.KindPSPCatchUp])
	require.True(t, got[KindMRRProjector])

	// Release the blocked converge workers so shutdown completes cleanly.
	close(release)
}
