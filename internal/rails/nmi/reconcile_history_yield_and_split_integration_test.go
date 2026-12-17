//go:build integration

package nmi

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestNMIHistoryWallClockYieldTimeoutBisectionAndReadNewTransactionsEndedSettle(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "nmi_histfix_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	seedBase := func(t *testing.T, tag string) (billing.MerchantID, uuid.UUID, uuid.UUID, uuid.UUID) {
		t.Helper()
		mid := billing.MerchantID(uuid.New())
		pspID := uuid.New()
		prodID := uuid.New()
		priceID := uuid.New()
		mctx := merchant.WithID(t.Context(), mid)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "nmi-"+tag+"-"+uuid.NewString()[:6]); err != nil {
				return err
			}
			if _, err := database.NewWithPgxTx(tx).Gen(ctx).RegisterPSP(ctx, gen.RegisterPSPParams{
				ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "gw-" + tag,
			}); err != nil {
				return err
			}
			if err := database.NewWithPgxTx(tx).Gen(ctx).EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{
				MerchantID: mid.UUID(), PspID: pspID,
			}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`, mid.UUID(), prodID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, public_id, kind, provider_owned, provider_psp_id, provider_snapshot, archived, revision, edits, amount, currency, billing_interval_hours, provider_access_default)
				VALUES ($1, $2, $3, 'pro-30d', $4, 'fixed', true, $5::uuid, jsonb_build_object('psp_id', $5::uuid::text), false, 1, 0, 19000000, 'USD', 720, true)`,
				mid.UUID(), priceID, prodID, "price_"+tag, pspID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.price_psp_bindings (merchant_id, price_id, psp_id, rail, configuration, plan_id) VALUES ($1, $2, $3, 'nmi', '{}'::jsonb, 'monthly')`, mid.UUID(), priceID, pspID)
			return err
		}))
		return mid, pspID, prodID, priceID
	}

	t.Run("wall_clock_yield_commits_progress_after_budget", func(t *testing.T) {
		mid, pspID, productID, priceID := seedBase(t, "yield")
		mctx := merchant.WithID(t.Context(), mid)
		customerID, subID, futureSubID := uuid.New(), uuid.New(), uuid.New()
		start := now.Add(-nmiHistoryWindow - time.Hour)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := database.NewWithPgxTx(tx).Gen(ctx)
			if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), customerID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `WITH ended AS (INSERT INTO `+schema+`.subscriptions
				(merchant_id, id, customer_id, psp_id, product_id, price_id, rail, collection_policy, card_subscription, rail_subscription_id, status, end_reason, started_at, canceled_at, ended_at)
				VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'ended-read', 'ended', 'user', $7, $8, $8),
				       ($1, $9, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'future-read', 'ended', 'user', $10, $11, $11) RETURNING id)
				INSERT INTO `+schema+`.subscription_items
				(merchant_id, subscription_id, customer_id, product_id, price_id, position, is_primary)
				SELECT $1, id, $3, $5, $6, 0, true FROM ended`,
				mid.UUID(), subID, customerID, pspID, productID, priceID, start, start.Add(time.Hour), futureSubID, now.Add(30*time.Second), now.Add(time.Minute))
			if err != nil {
				return err
			}
			return mrrhistory.RebuildCustomersMRR(ctx, q, mid.UUID(), []uuid.UUID{customerID})
		}))
		countMovements := func(id uuid.UUID) int {
			var count int
			require.NoError(t, rawPool.QueryRow(mctx, `SELECT count(*) FROM `+schema+`.mrr_movement_lines
				WHERE merchant_id = $1 AND subscription_id = $2`, mid.UUID(), id).Scan(&count))
			return count
		}
		require.Positive(t, countMovements(futureSubID), "the later start is provisional before the first watermark")

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var queryCalls atomic.Int32
		var blocker pgx.Tx
		var budgetElapsed atomic.Bool
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			call := queryCalls.Add(1)
			if call == 1 {
				// Leave a stale projection for a read whose start is beyond the stream's bound.
				if _, err := rawPool.Exec(r.Context(), `UPDATE `+schema+`.subscriptions
					SET provider_read_at = ended_at WHERE merchant_id = $1 AND id = $2`, mid.UUID(), futureSubID); err != nil {
					return nil, err
				}
			}
			if call == 2 {
				if _, err := blocker.Exec(r.Context(), `UPDATE `+schema+`.subscriptions
					SET provider_read_at = $1 WHERE merchant_id = $2 AND id = $3`, now, mid.UUID(), subID); err != nil {
					return nil, err
				}
				if err := mrrhistory.RebuildCustomersMRR(r.Context(), database.NewWithPgxTx(blocker).Gen(r.Context()), mid.UUID(), []uuid.UUID{customerID}); err != nil {
					return nil, err
				}
			}
			response := serve()
			if call == 1 || call == 3 {
				budgetElapsed.Store(true)
			}
			return response, nil
		})
		client := newMockNMIClient(t, gateway)

		// Expire the run budget as the empty window finishes streaming.
		origClock := nmiHistoryWallClock
		t.Cleanup(func() { nmiHistoryWallClock = origClock })
		wallNow := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		nmiHistoryWallClock = func() time.Time {
			if budgetElapsed.Load() {
				return wallNow.Add(nmiHistoryRunBudget + time.Minute)
			}
			return wallNow
		}

		require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			wait, err := StepHistory(ctx, database, nil, client, mid.UUID(), pspID, now)
			require.NoError(t, err)
			require.Equal(t, time.Second, wait, "must yield cleanly with 1s wait once wall-clock budget elapses")
			require.Equal(t, int32(1), queryCalls.Load(), "must yield after completing 1 window instead of running all 12")

			cursor, started, err := reconcile.HistoryMark(ctx, database.Gen(ctx), mid.UUID(), pspID, reconcile.HistoryCursor)
			require.NoError(t, err)
			require.True(t, started)
			require.True(t, cursor.Equal(now.Add(-nmiHistoryWindow)), "first window's cursor must be durably committed before yielding")
			return nil
		}))
		require.Zero(t, countMovements(futureSubID), "the first watermark covers starts after the stream's upper bound")

		// A shared holder permits the empty startup drain to skip locking. The
		// following advance must hit lock_timeout while the holder is still in flight.
		blocker, err := rawPool.Begin(mctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = blocker.Rollback(context.Background()) })
		require.NoError(t, database.NewWithPgxTx(blocker).Gen(mctx).LockMRRHistoryCoverageShared(mctx, mid.UUID()))
		budgetElapsed.Store(false)
		attempt, cancel := context.WithTimeout(mctx, 5*time.Second)
		defer cancel()
		began := time.Now()
		wait, err := StepHistory(attempt, database, nil, client, mid.UUID(), pspID, now)
		require.NoError(t, err)
		require.Equal(t, time.Second, wait)
		require.GreaterOrEqual(t, time.Since(began), 2400*time.Millisecond, "the batch retries and waits out lock_timeout")
		require.NoError(t, attempt.Err(), "lock_timeout must yield before the job context expires")
		require.Equal(t, int32(2), queryCalls.Load(), "the empty drain must reach the provider with the lock held")
		cursor, _, err := reconcile.HistoryMark(mctx, database.Gen(mctx), mid.UUID(), pspID, reconcile.HistoryCursor)
		require.NoError(t, err)
		require.WithinDuration(t, now.Add(-nmiHistoryWindow), cursor, 0, "the prior window remains committed")

		require.NoError(t, blocker.Commit(mctx))
		require.Positive(t, countMovements(subID), "the provider read committed provisional MRR against the old cursor")
		wait, err = StepHistory(mctx, database, nil, client, mid.UUID(), pspID, now)
		require.NoError(t, err)
		require.Equal(t, time.Second, wait)
		require.Equal(t, int32(3), queryCalls.Load())
		require.Zero(t, countMovements(subID), "the retry sees the committed provider read and removes the provisional MRR")
	})

	t.Run("coverage_advances_with_overlapping_shared_writers", func(t *testing.T) {
		mid, pspID, _, _ := seedBase(t, "writers")
		mctx := merchant.WithID(t.Context(), mid)
		hotCutoff := now.Add(-reconcile.HotHistoryWindow)
		q := database.Gen(mctx)
		require.NoError(t, q.UpsertPSPHistoryMark(mctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: reconcile.HistoryCursor, WatermarkAt: hotCutoff.Add(time.Hour),
		}))
		require.NoError(t, q.UpsertPSPHistoryMark(mctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: reconcile.HistoryRows, WatermarkAt: now,
		}))

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var queryCalls atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
			queryCalls.Add(1)
			return serve(), nil
		})
		client := newMockNMIClient(t, gateway)

		attempt, cancel := context.WithTimeout(mctx, 5*time.Second)
		defer cancel()
		workerConfig := rawPool.Config()
		workerConfig.MaxConns = 1
		workerConfig.ConnConfig.RuntimeParams["application_name"] = schema
		workerPool, err := pgxpool.NewWithConfig(attempt, workerConfig)
		require.NoError(t, err)
		defer workerPool.Close()
		workerDB, err := db.NewWithPGXPool(logger, workerPool, schema)
		require.NoError(t, err)

		holder, err := rawPool.Begin(attempt)
		require.NoError(t, err)
		defer func() { _ = holder.Rollback(mctx) }()
		require.NoError(t, gen.New(holder).LockMRRHistoryCoverageShared(attempt, mid.UUID()))
		step := make(chan error, 1)
		go func() {
			defer close(step)
			_, err := StepHistory(attempt, workerDB, nil, client, mid.UUID(), pspID, now)
			step <- err
		}()
		defer func() { cancel(); <-step }()

		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		rotations := 0
		var releasedWhileBusy bool
		for {
			select {
			case err := <-step:
				require.NoError(t, err)
				t.Fatal("history returned before its exclusive request queued")
			case <-attempt.Done():
				t.Fatal("history did not queue while shared writers kept arriving")
			case <-tick.C:
			}
			// Keep at least one shared holder until the queued exclusive request
			// prevents the next writer from taking the lock.
			next, err := rawPool.Begin(attempt)
			require.NoError(t, err)
			var acquired bool
			lockErr := next.QueryRow(attempt, `SELECT pg_try_advisory_xact_lock_shared(hashtextextended('mrr_coverage:' || $1::uuid::text, 0))`, mid.UUID()).Scan(&acquired)
			releaseErr := holder.Commit(attempt)
			holder = next
			require.NoError(t, lockErr)
			require.NoError(t, releaseErr)
			if !acquired {
				require.NoError(t, holder.Rollback(attempt))
				break
			}
			rotations++
			if !releasedWhileBusy {
				var rolledBack bool
				require.NoError(t, rawPool.QueryRow(attempt, `SELECT EXISTS (SELECT FROM pg_stat_activity
					WHERE application_name = $1 AND state = 'idle' AND query = 'rollback')`, schema).Scan(&rolledBack))
				releasedWhileBusy = rolledBack && workerPool.Stat().IdleConns() == 1
			}
		}
		require.Greater(t, rotations, 1, "shared writers acquired and released the lock repeatedly")
		require.NoError(t, <-step)
		require.True(t, releasedWhileBusy, "a busy try-lock must roll back and release the connection while shared writers are still acquiring locks")
		cursor, _, err := reconcile.HistoryMark(mctx, q, mid.UUID(), pspID, reconcile.HistoryCursor)
		require.NoError(t, err)
		require.WithinDuration(t, hotCutoff, cursor, 0, "the streamed window must commit in the same job")
		require.Equal(t, int32(1), queryCalls.Load(), "the provider window is read once")
	})

	t.Run("empty_window_rebuilds_newly_covered_mrr_in_resumable_batches", func(t *testing.T) {
		mid, pspID, productID, priceID := seedBase(t, "coverage")
		mctx := merchant.WithID(t.Context(), mid)
		floor := now.Add(-reconcile.HistoryQuiet)
		start := floor.Add(24 * time.Hour)
		end := start.Add(24 * time.Hour)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `INSERT INTO `+schema+`.customers (merchant_id)
				SELECT $1 FROM generate_series(1, $2::int) RETURNING id`, mid.UUID(), nmiHistoryMRRBatchSize+1)
			if err != nil {
				return err
			}
			customers, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `WITH ended AS (INSERT INTO `+schema+`.subscriptions
				(merchant_id, id, customer_id, psp_id, product_id, price_id, rail, collection_policy, card_subscription, rail_subscription_id, status, end_reason, started_at, canceled_at, ended_at, provider_read_at)
				SELECT $1, uuidv7(), c.id, $2, $3, $4, 'nmi', 'nmi_schedule', true, c.id::text, 'ended', 'user', $5, $6, $6, $7
				FROM `+schema+`.customers c WHERE c.merchant_id = $1 RETURNING id, customer_id)
				INSERT INTO `+schema+`.subscription_items
				(merchant_id, id, subscription_id, customer_id, product_id, price_id, position, is_primary)
				SELECT $1, uuidv7(), id, customer_id, $3, $4, 0, true FROM ended`,
				mid.UUID(), pspID, productID, priceID, start, end, now); err != nil {
				return err
			}
			q := database.NewWithPgxTx(tx).Gen(ctx)
			if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: mid.UUID(), PspID: pspID, EventDomain: reconcile.HistoryCursor, WatermarkAt: start.Add(nmiHistoryWindow),
			}); err != nil {
				return err
			}
			if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: mid.UUID(), PspID: pspID, EventDomain: reconcile.HistoryRows, WatermarkAt: now,
			}); err != nil {
				return err
			}
			return mrrhistory.RebuildCustomersMRR(ctx, q, mid.UUID(), customers)
		}))
		customersWithMRR := func() int {
			var count int
			require.NoError(t, database.DataPool().QueryRow(mctx,
				`SELECT count(DISTINCT customer_id) FROM `+schema+`.mrr_movements WHERE merchant_id = $1`, mid.UUID()).Scan(&count))
			return count
		}
		require.Equal(t, nmiHistoryMRRBatchSize+1, customersWithMRR(), "partial history leaves provisional MRR")

		clock := nmiHistoryWallClock
		t.Cleanup(func() { nmiHistoryWallClock = clock })
		var tick int
		nmiHistoryWallClock = func() time.Time {
			tick++
			if tick >= 5 {
				return now.Add(nmiHistoryRunBudget)
			}
			return now
		}

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var queryCalls, backlogWhenResuming atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			if queryCalls.Add(1) == 2 {
				var count int32
				if err := rawPool.QueryRow(r.Context(), `SELECT count(*) FROM `+schema+`.mrr_movements WHERE merchant_id = $1`, mid.UUID()).Scan(&count); err != nil {
					return nil, err
				}
				backlogWhenResuming.Store(count)
			}
			return serve(), nil
		})
		client := newMockNMIClient(t, gateway)
		wait, err := StepHistory(mctx, database, nil, client, mid.UUID(), pspID, now)
		require.NoError(t, err)
		require.Equal(t, time.Second, wait)
		require.Equal(t, 1, customersWithMRR(), "the first batch commits its projection with the cursor")
		cursor, _, err := reconcile.HistoryMark(mctx, database.Gen(mctx), mid.UUID(), pspID, reconcile.HistoryCursor)
		require.NoError(t, err)
		require.WithinDuration(t, start, cursor, 0)
		rowsMark, _, err := reconcile.HistoryMark(mctx, database.Gen(mctx), mid.UUID(), pspID, reconcile.HistoryRows)
		require.NoError(t, err)
		require.WithinDuration(t, now, rowsMark, 0, "an empty read does not advance the row watermark")
		require.Equal(t, int32(1), queryCalls.Load())

		nmiHistoryWallClock = clock
		wait, err = StepHistory(mctx, database, nil, client, mid.UUID(), pspID, now)
		require.NoError(t, err)
		require.Zero(t, wait)
		require.Equal(t, int32(2), queryCalls.Load())
		require.Zero(t, backlogWhenResuming.Load(), "the retry drains the cursor second before streaming the older window")
		require.Zero(t, customersWithMRR())
		cursor, _, err = reconcile.HistoryMark(mctx, database.Gen(mctx), mid.UUID(), pspID, reconcile.HistoryCursor)
		require.NoError(t, err)
		require.WithinDuration(t, floor, cursor, 0)
	})

	t.Run("provider_timeout_inside_recordNMIHistory_bisects_window", func(t *testing.T) {
		mid, pspID, prodID, priceID := seedBase(t, "split")
		mctx := merchant.WithID(t.Context(), mid)

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		// Two overlapping schedules on the same vault force tieByFilteredReport inside recordNMIHistory
		// when a charge has no recurring schedule ID.
		sched1 := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "19.00", Days: 30, Created: now.Add(-60 * 24 * time.Hour), NextBilling: now.Add(20 * 24 * time.Hour)})
		sched2 := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "19.00", Days: 30, Created: now.Add(-60 * 24 * time.Hour), NextBilling: now.Add(20 * 24 * time.Hour)})
		saleAt := now.Add(-2 * 24 * time.Hour)
		sale := gateway.AddSale(nmimock.Sale{Vault: vault, ScheduleID: sched1, Amount: "19.00", At: saleAt})

		cid := uuid.New()
		sub1, sub2 := uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
				return err
			}
			if _, err := database.NewWithPgxTx(tx).Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: cid, Rail: string(models.RailNMI),
				RailCustomerRef: vault, RailMethodRef: gateway.Vault(vault).BillingID, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			for _, pair := range []struct {
				id    uuid.UUID
				sched string
			}{{sub1, sched1}, {sub2, sched2}} {
				if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
					VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, $7, 'active', $8, $9, true)`,
					mid.UUID(), pair.id, cid, prodID, priceID, pspID, pair.sched, now.Add(-60*24*time.Hour), now); err != nil {
					return err
				}
				if err := observed.AcceptTerms(ctx, database.NewWithPgxTx(tx), "test-seed:"+pair.sched, observed.Terms{
					SubscriptionID: pair.id,
					PriceID:        priceID,
					Amount:         19000000,
					Currency:       "USD",
					FromDue:        now.Add(20 * 24 * time.Hour),
					Hours:          720,
				}, now); err != nil {
					return err
				}
			}
			return nil
		}))

		// Fail the FIRST filtered report call (from the full 7-day chunk) with context.DeadlineExceeded;
		// once StepHistory splits 7d -> 3.5d, let it succeed!
		var mu sync.Mutex
		var bulkSpans []time.Duration
		var filteredFailed atomic.Bool
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, _ := url.ParseQuery(string(body))
			if form.Get("subscription_id") != "" {
				if filteredFailed.CompareAndSwap(false, true) {
					return nil, context.DeadlineExceeded
				}
				return serve(), nil
			}
			if sd, ed := form.Get("start_date"), form.Get("end_date"); sd != "" && ed != "" {
				s, _ := time.ParseInLocation(nmiint.QueryTimeFormat, sd, time.UTC)
				e, _ := time.ParseInLocation(nmiint.QueryTimeFormat, ed, time.UTC)
				mu.Lock()
				bulkSpans = append(bulkSpans, e.Add(time.Second).Sub(s))
				mu.Unlock()
			}
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			wait, err := StepHistory(ctx, database, nil, client, mid.UUID(), pspID, now)
			require.NoError(t, err, "provider timeout inside recordNMIHistory must bisect the 7d chunk instead of failing StepHistory")
			require.Equal(t, time.Second, wait)
			return nil
		}))

		require.True(t, filteredFailed.Load(), "timeout intercept must have triggered")
		mu.Lock()
		sawSplit := false
		for _, d := range bulkSpans {
			if d == 84*time.Hour {
				sawSplit = true
				break
			}
		}
		mu.Unlock()
		require.True(t, sawSplit, "expected 7d window to bisect into 84h (3.5d) halves, spans=%v", bulkSpans)

		var payCount int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1 AND subscription_id = $2 AND transaction_id = $3`,
			mid.UUID(), sub1, sale.TransactionID).Scan(&payCount))
		require.Equal(t, 1, payCount, "sale must be recorded cleanly after bisection")
	})

	t.Run("read_new_transactions_settles_discovery_ended_subscription", func(t *testing.T) {
		mid, pspID, prodID, priceID := seedBase(t, "dailyend")
		mctx := merchant.WithID(t.Context(), mid)

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "19.00", Days: 30, Created: now.Add(-60 * 24 * time.Hour), NextBilling: now.Add(-5 * 24 * time.Hour)})
		saleAt := now.Add(-40 * 24 * time.Hour)
		gateway.AddSale(nmimock.Sale{Vault: vault, ScheduleID: sched, Amount: "19.00", At: saleAt})
		gateway.DeleteSchedule(sched)

		cid := uuid.New()
		subID := uuid.New()
		started := now.Add(-60 * 24 * time.Hour)
		discoveryEnded := now
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
				return err
			}
			if _, err := database.NewWithPgxTx(tx).Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: cid, Rail: string(models.RailNMI),
				RailCustomerRef: vault, RailMethodRef: gateway.Vault(vault).BillingID, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, end_reason, started_at, canceled_at, ended_at, provider_read_at, provider_access_default_snapshot)
				VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, $7, 'ended', 'provider_ended', $8, $9, $9, $9, true)`,
				mid.UUID(), subID, cid, prodID, priceID, pspID, sched, started, discoveryEnded)
			return err
		}))

		client := newMockNMIClient(t, gateway)
		require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			// Call streamNMITransactions with skipRecorded=false (same path ReadNewTransactions uses).
			_, _, err := streamNMITransactions(ctx, database, nil, client, mid.UUID(), pspID, saleAt.Add(-time.Hour), saleAt.Add(time.Hour), false, now)
			require.NoError(t, err)
			return nil
		}))

		var gotEndedAt time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT ended_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subID).Scan(&gotEndedAt))
		wantEndedAt := saleAt.Add(30 * 24 * time.Hour)
		require.True(t, gotEndedAt.UTC().Equal(wantEndedAt), "ReadNewTransactions path (skipRecorded=false) must settle discovery-ended ended_at to %s, got %s", wantEndedAt, gotEndedAt.UTC())
	})

	t.Run("inner_budget_yield_stops_inside_tieCharges_before_window_completes", func(t *testing.T) {
		require.Equal(t, 15*time.Minute, nmiHistoryRunBudget)
		require.Equal(t, 10*time.Minute, nmiHistoryWindowTimeout)

		mid, pspID, prodID, priceID := seedBase(t, "innerbudget")
		mctx := merchant.WithID(t.Context(), mid)

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		// Three overlapping schedules force multiple filtered TransactionReport calls inside tieCharges.
		sched1 := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "19.00", Days: 30, Created: now.Add(-60 * 24 * time.Hour), NextBilling: now.Add(20 * 24 * time.Hour)})
		sched2 := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "19.00", Days: 30, Created: now.Add(-60 * 24 * time.Hour), NextBilling: now.Add(20 * 24 * time.Hour)})
		sched3 := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "19.00", Days: 30, Created: now.Add(-60 * 24 * time.Hour), NextBilling: now.Add(20 * 24 * time.Hour)})
		gateway.AddSale(nmimock.Sale{Vault: vault, ScheduleID: sched1, Amount: "19.00", At: now.Add(-2 * 24 * time.Hour)})

		cid := uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
				return err
			}
			if _, err := database.NewWithPgxTx(tx).Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: cid, Rail: string(models.RailNMI),
				RailCustomerRef: vault, RailMethodRef: gateway.Vault(vault).BillingID, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			for _, sched := range []string{sched1, sched2, sched3} {
				subID := uuid.New()
				if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
					VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, $7, 'active', $8, $9, true)`,
					mid.UUID(), subID, cid, prodID, priceID, pspID, sched, now.Add(-60*24*time.Hour), now); err != nil {
					return err
				}
			}
			return nil
		}))

		wallNow := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		var budgetElapsed atomic.Bool
		origClock := nmiHistoryWallClock
		t.Cleanup(func() { nmiHistoryWallClock = origClock })
		nmiHistoryWallClock = func() time.Time {
			if budgetElapsed.Load() {
				return wallNow.Add(nmiHistoryRunBudget + time.Minute)
			}
			return wallNow
		}

		var filteredCalls atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, _ := url.ParseQuery(string(body))
			if form.Get("subscription_id") != "" {
				if filteredCalls.Add(1) == 1 {
					// Expire the wall-clock budget during the very first filtered report.
					budgetElapsed.Store(true)
				}
			}
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			wait, err := StepHistory(ctx, database, nil, client, mid.UUID(), pspID, now)
			require.NoError(t, err, "inner wall-clock budget expiration must yield cleanly rather than returning an error")
			require.Equal(t, time.Second, wait)
			return nil
		}))
		require.Equal(t, int32(1), filteredCalls.Load(), "tieCharges must yield immediately after budget expires instead of running all 3 filtered schedule reports")
	})
}
