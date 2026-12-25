//go:build integration

package reconcile

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestExpeditePSPReadsLeavesHeldReadsBlocked(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "reconcile_exp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	prodID := uuid.New()
	pspHeld := uuid.New()
	pspFree := uuid.New()
	subHeld := uuid.New()
	subFree := uuid.New()
	holdIncident := uuid.New()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)

	pool := database.DataPool()
	_, err = pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "exp-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspHeld, MerchantID: mid.UUID(), Key: "stripe-held", Rail: "stripe", Environment: "test", AccountID: "acct_held"})
		require.NoError(t, err)
		_, err = q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspFree, MerchantID: mid.UUID(), Key: "stripe-free", Rail: "stripe", Environment: "test", AccountID: "acct_free"})
		require.NoError(t, err)

		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		for _, sub := range []struct {
			id  uuid.UUID
			psp uuid.UUID
			ref string
		}{
			{subHeld, pspHeld, "sub_held"},
			{subFree, pspFree, "sub_free"},
		} {
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
				VALUES ($1, $2, $3, 'active', 'stripe', 'provider', true, $4, $5, $6)`,
				mid.UUID(), sub.id, prodID, sub.ref, custID, sub.psp)
			require.NoError(t, err)
		}

		_, err = q.QueuePSPReads(ctx, gen.QueuePSPReadsParams{MerchantID: mid.UUID(), Ids: []uuid.UUID{subHeld, subFree}, Reason: "requested", DueAt: later})
		require.NoError(t, err)

		n, err := q.BlockPSPReads(ctx, gen.BlockPSPReadsParams{MerchantID: mid.UUID(), PspID: pspHeld, IncidentID: holdIncident})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)

		psps, err := q.ExpeditePSPReads(ctx, gen.ExpeditePSPReadsParams{MerchantID: mid.UUID(), Now: now})
		require.NoError(t, err)
		require.Equal(t, []uuid.UUID{pspFree}, psps, "only unblocked PSP reads must be expedited")

		var heldBlocked *uuid.UUID
		var heldDue time.Time
		require.NoError(t, tx.QueryRow(ctx, `SELECT blocked_by, due_at FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND subscription_id = $2`,
			mid.UUID(), subHeld).Scan(&heldBlocked, &heldDue))
		require.NotNil(t, heldBlocked, "blocked read must retain its holding incident")
		require.Equal(t, holdIncident, *heldBlocked)
		require.True(t, heldDue.Equal(later), "blocked read due_at must not be modified")

		var freeBlocked *uuid.UUID
		var freeDue time.Time
		require.NoError(t, tx.QueryRow(ctx, `SELECT blocked_by, due_at FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND subscription_id = $2`,
			mid.UUID(), subFree).Scan(&freeBlocked, &freeDue))
		require.Nil(t, freeBlocked)
		require.True(t, freeDue.Equal(now), "unblocked read must be expedited to now")
		return nil
	})
	require.NoError(t, err)
}

type wakeTestReadsWorker struct {
	river.WorkerDefaults[jobargs.PSPReadsArgs]
	db      *db.DB
	now     time.Time
	onPass  func(ctx context.Context, pass int, ids []uuid.UUID)
	passes  atomic.Int32
	mu      sync.Mutex
	readIDs map[uuid.UUID]bool
}

func (w *wakeTestReadsWorker) Work(ctx context.Context, job *river.Job[jobargs.PSPReadsArgs]) error {
	pass := int(w.passes.Add(1))
	mid := billing.MerchantID(job.Args.MerchantID)
	mctx := merchant.WithID(ctx, mid)
	var ids []uuid.UUID
	err := w.db.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := w.db.NewWithPgxTx(tx).Gen(ctx)
		rows, err := q.ListDuePSPReads(ctx, gen.ListDuePSPReadsParams{
			MerchantID: job.Args.MerchantID,
			PspID:      job.Args.PSPID,
			Now:        w.now,
			RowLimit:   100,
		})
		if err != nil {
			return err
		}
		for _, r := range rows {
			ids = append(ids, r.SubscriptionID)
		}
		if len(ids) > 0 {
			if err := q.DeletePSPReads(ctx, gen.DeletePSPReadsParams{MerchantID: job.Args.MerchantID, Ids: ids}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		w.mu.Lock()
		for _, id := range ids {
			w.readIDs[id] = true
		}
		w.mu.Unlock()
	}
	if w.onPass != nil {
		w.onPass(ctx, pass, ids)
	}
	return nil
}

func (w *wakeTestReadsWorker) wasRead(id uuid.UUID) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.readIDs[id]
}

func TestWakePSPReadsQueuedWhilePassRunning(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	setup := func(t *testing.T, onPass func(ctx context.Context, pass int, ids []uuid.UUID)) (context.Context, *db.DB, billing.MerchantID, [3]uuid.UUID, *wakeTestReadsWorker) {
		t.Helper()
		ctx := t.Context()
		rawPool, err := pgxpool.New(ctx, dsn)
		require.NoError(t, err)
		t.Cleanup(rawPool.Close)

		schema := "reconcile_wake_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
		t.Cleanup(func() {
			_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		})

		database, err := db.NewWithPGXPool(logger, rawPool, schema)
		require.NoError(t, err)

		worker := &wakeTestReadsWorker{db: database, now: now, onPass: onPass, readIDs: map[uuid.UUID]bool{}}
		workers := river.NewWorkers()
		river.AddWorker(workers, worker)
		rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{
			Schema:            schema,
			Logger:            logger,
			Workers:           workers,
			FetchCooldown:     10 * time.Millisecond,
			FetchPollInterval: 20 * time.Millisecond,
			Queues: map[string]river.QueueConfig{
				jobargs.Queue: {MaxWorkers: 4},
			},
		})
		require.NoError(t, err)
		database.SetRiverJobInserter(rc)
		require.NoError(t, rc.Start(ctx))
		t.Cleanup(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = rc.Stop(stopCtx)
		})

		mid := billing.MerchantID(uuid.New())
		custID := uuid.New()
		prodID := uuid.New()
		pspID := uuid.New()
		subs := [3]uuid.UUID{uuid.New(), uuid.New(), uuid.New()}

		_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "wake-"+uuid.NewString()[:8])
		require.NoError(t, err)

		mctx := merchant.WithID(ctx, mid)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := database.NewWithPgxTx(tx).Gen(ctx)
			_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "nmi-wake", Rail: "nmi", Environment: "test", AccountID: "gw-wake"})
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
			require.NoError(t, err)
			for i, sid := range subs {
				_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
					VALUES ($1, $2, $3, 'active', 'nmi', 'nmi_schedule', true, $4, $5, $6)`,
					mid.UUID(), sid, prodID, fmt.Sprintf("sched_%d", i), custID, pspID)
				require.NoError(t, err)
			}
			return nil
		}))
		return mctx, database, mid, subs, worker
	}

	queueOne := func(t *testing.T, ctx context.Context, database *db.DB, mid billing.MerchantID, sid uuid.UUID) {
		t.Helper()
		require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return QueuePSPReads(ctx, database.NewWithPgxTx(tx), mid.UUID(), PSPReadImport, []uuid.UUID{sid}, now)
		}))
	}

	waitRead := func(t *testing.T, worker *wakeTestReadsWorker, sid uuid.UUID, msg string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if worker.wasRead(sid) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal(msg)
	}

	t.Run("chains follow-up when read is queued while two passes are running", func(t *testing.T) {
		pass1Scanned := make(chan struct{})
		pass2Scanned := make(chan struct{})
		releasePasses := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releasePasses:
			default:
				close(releasePasses)
			}
		})

		mctx, database, mid, subs, worker := setup(t, func(ctx context.Context, pass int, _ []uuid.UUID) {
			switch pass {
			case 1:
				close(pass1Scanned)
				select {
				case <-releasePasses:
				case <-ctx.Done():
				}
			case 2:
				close(pass2Scanned)
				select {
				case <-releasePasses:
				case <-ctx.Done():
				}
			}
		})

		queueOne(t, mctx, database, mid, subs[0])
		select {
		case <-pass1Scanned:
		case <-time.After(5 * time.Second):
			t.Fatal("pass 1 did not start")
		}

		queueOne(t, mctx, database, mid, subs[1])
		select {
		case <-pass2Scanned:
		case <-time.After(5 * time.Second):
			t.Fatal("pass 2 did not start")
		}

		// Both passes are running after scanning psp_reads: queuing subs[2]
		// must chain a follow-up that reads it after they finish.
		queueOne(t, mctx, database, mid, subs[2])
		close(releasePasses)

		waitRead(t, worker, subs[2], "subscription queued while two passes were running was never read")
	})

	t.Run("ListDuePSPReadAccounts recovers non-unverified due unblocked rows", func(t *testing.T) {
		ctx := t.Context()
		rawPool, err := pgxpool.New(ctx, dsn)
		require.NoError(t, err)
		t.Cleanup(rawPool.Close)

		schema := "reconcile_due_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
		t.Cleanup(func() {
			_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		})

		database, err := db.NewWithPGXPool(logger, rawPool, schema)
		require.NoError(t, err)

		mid := billing.MerchantID(uuid.New())
		custID := uuid.New()
		prodID := uuid.New()
		pspDue := uuid.New()
		pspBlocked := uuid.New()
		pspFuture := uuid.New()
		subDue := uuid.New()
		subBlocked := uuid.New()
		subFuture := uuid.New()

		_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "due-"+uuid.NewString()[:8])
		require.NoError(t, err)

		mctx := merchant.WithID(ctx, mid)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := database.NewWithPgxTx(tx).Gen(ctx)
			for i, psp := range []uuid.UUID{pspDue, pspBlocked, pspFuture} {
				_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: psp, MerchantID: mid.UUID(), Key: fmt.Sprintf("nmi-%d", i), Rail: "nmi", Environment: "test", AccountID: fmt.Sprintf("gw-%d", i)})
				require.NoError(t, err)
			}
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
			require.NoError(t, err)
			for i, pair := range []struct {
				sub uuid.UUID
				psp uuid.UUID
			}{{subDue, pspDue}, {subBlocked, pspBlocked}, {subFuture, pspFuture}} {
				_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
					VALUES ($1, $2, $3, 'active', 'nmi', 'nmi_schedule', true, $4, $5, $6)`,
					mid.UUID(), pair.sub, prodID, fmt.Sprintf("sched_%d", i), custID, pair.psp)
				require.NoError(t, err)
			}
			_, err = q.QueuePSPReads(ctx, gen.QueuePSPReadsParams{MerchantID: mid.UUID(), Ids: []uuid.UUID{subDue, subBlocked}, Reason: PSPReadImport, DueAt: now})
			require.NoError(t, err)
			_, err = q.BlockPSPReads(ctx, gen.BlockPSPReadsParams{MerchantID: mid.UUID(), PspID: pspBlocked, IncidentID: uuid.New()})
			require.NoError(t, err)
			_, err = q.QueuePSPReads(ctx, gen.QueuePSPReadsParams{MerchantID: mid.UUID(), Ids: []uuid.UUID{subFuture}, Reason: PSPReadImport, DueAt: now.Add(time.Hour)})
			require.NoError(t, err)
			return nil
		}))

		accounts, err := database.GenDirectory().ListDuePSPReadAccounts(ctx, now)
		require.NoError(t, err)
		require.Equal(t, []gen.ListDuePSPReadAccountsRow{{MerchantID: mid.UUID(), PspID: pspDue}}, accounts)
	})
}
