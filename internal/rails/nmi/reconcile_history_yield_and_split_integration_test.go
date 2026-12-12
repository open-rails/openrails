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
		mid, pspID, _, _ := seedBase(t, "yield")
		mctx := merchant.WithID(t.Context(), mid)

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var queryCalls atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			queryCalls.Add(1)
			return serve(), nil
		})
		client := newMockNMIClient(t, gateway)

		// Simulate wall clock jumping past nmiHistoryRunBudget after the first window completes.
		origClock := nmiHistoryWallClock
		t.Cleanup(func() { nmiHistoryWallClock = origClock })
		wallNow := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		var tick atomic.Int32
		nmiHistoryWallClock = func() time.Time {
			if tick.Add(1) >= 2 {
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
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, sub_status, cancel_type, started_at, canceled_at, ended_at, provider_read_at, provider_access_default_snapshot)
				VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, $7, 'ended', 'provider_ended', 'provider', $8, $9, $9, $9, true)`,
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
