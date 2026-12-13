//go:build integration

package nmi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestStepHistoryStreamingMultiPageCrashSafeAdaptiveAndBisection(t *testing.T) {
	database, schema := testNMIPostgres(t, "nmi_stream_hist")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	seedBase := func(t *testing.T, key string) (billing.MerchantID, uuid.UUID, uuid.UUID, uuid.UUID) {
		t.Helper()
		mid := billing.MerchantID(uuid.New())
		pspID := uuid.New()
		prodID := uuid.New()
		priceID := uuid.New()
		_, err := database.DataPool().Exec(t.Context(),
			`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
			mid.UUID(), "hist-"+key+"-"+uuid.NewString()[:8])
		require.NoError(t, err)
		mctx := merchant.WithID(t.Context(), mid)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
				ID: pspID, MerchantID: mid.UUID(), Key: "nmi-" + key, Rail: "nmi", Environment: "test", AccountID: "gw-" + key,
			}); err != nil {
				return err
			}
			if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
				 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
				mid.UUID(), priceID, prodID, now, pspID); err != nil {
				return err
			}
			return nil
		}))
		return mid, pspID, prodID, priceID
	}

	t.Run("multi_page_streams_per_page_and_mid_window_error_never_advances_cursor", func(t *testing.T) {
		mid, pspID, prodID, priceID := seedBase(t, "mp")
		mctx := merchant.WithID(t.Context(), mid)

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		fillerVault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "0000"})
		fillerSched := gateway.AddSchedule(nmimock.Schedule{
			Vault: fillerVault, Plan: "monthly", Amount: "10.00", Days: 30,
			Created: now.Add(-30 * 24 * time.Hour), NextBilling: now.Add(20 * 24 * time.Hour),
		})

		// Create 3 tracked subscriptions whose sales land on page 0 (index 5),
		// page 1 (index 1005), and page 2 (index 2005) of a 2,150-txn window.
		type trackedSub struct {
			id    uuid.UUID
			sched string
			vault string
			index int
		}
		tracked := []trackedSub{
			{id: uuid.New(), index: 5},
			{id: uuid.New(), index: nmiint.QueryPageLimit + 5},
			{id: uuid.New(), index: 2*nmiint.QueryPageLimit + 5},
		}
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := database.NewWithPgxTx(tx)
			q := txdb.Gen(ctx)
			fillerCust := uuid.New()
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), fillerCust); err != nil {
				return err
			}
			if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: fillerCust, Rail: string(models.RailNMI),
				RailCustomerRef: fillerVault, RailMethodRef: gateway.Vault(fillerVault).BillingID, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			// Filler subscription has price_id = NULL so 2,147 filler sales place
			// cleanly onto it in one batch without 2,147 per-row orphan txs.
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, unverified_reason, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, NULL, 'unverified', 'awaiting_provider', 'nmi', 'nmi_schedule', true, $5, $6)`,
				mid.UUID(), uuid.New(), fillerCust, prodID, fillerSched, pspID); err != nil {
				return err
			}
			for i := range tracked {
				cid := uuid.New()
				v := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
				sched := gateway.AddSchedule(nmimock.Schedule{
					Vault: v, Plan: "monthly", Amount: "10.00", Days: 30,
					Created: now.Add(-30 * 24 * time.Hour), NextBilling: now.Add(20 * 24 * time.Hour),
				})
				tracked[i].vault = v
				tracked[i].sched = sched
				if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
					return err
				}
				if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
					ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: cid, Rail: string(models.RailNMI),
					RailCustomerRef: v, RailMethodRef: gateway.Vault(v).BillingID, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
				}); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx,
					`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, started_at, current_period_starts_at, current_period_ends_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
					 VALUES ($1, $2, $3, $4, $5, 'active', $6, $6, $7, 'nmi', 'nmi_schedule', true, $8, $9)`,
					mid.UUID(), tracked[i].id, cid, prodID, priceID, now.Add(-30*24*time.Hour), now.Add(20*24*time.Hour), sched, pspID); err != nil {
					return err
				}
				if err := observed.AcceptTerms(ctx, txdb, "nmi_subscription:"+sched, observed.Terms{
					SubscriptionID: tracked[i].id, PriceID: priceID, Amount: 10_000_000, Currency: "USD",
					FromDue: now.Add(20 * 24 * time.Hour), Hours: 720,
				}, now); err != nil {
					return err
				}
			}
			return nil
		}))

		// Seed 2,150 sales inside [now - 7d, now) so PageTransactions spans 3 pages (1000, 1000, 150).
		const totalSales = 2*nmiint.QueryPageLimit + 150
		trackedByIdx := map[int]trackedSub{}
		for _, ts := range tracked {
			trackedByIdx[ts.index] = ts
		}
		saleBase := now.Add(-6 * 24 * time.Hour)
		for i := range totalSales {
			if ts, ok := trackedByIdx[i]; ok {
				gateway.AddSale(nmimock.Sale{
					Vault:      ts.vault,
					ScheduleID: ts.sched,
					Amount:     "10.00",
					At:         saleBase.Add(time.Duration(i) * time.Minute),
				})
				continue
			}
			gateway.AddSale(nmimock.Sale{
				Vault:      fillerVault,
				ScheduleID: fillerSched,
				Amount:     "10.00",
				At:         saleBase.Add(time.Duration(i) * time.Minute),
			})
		}

		// Fail page 0 on its SECOND fetch (during last-to-first streaming, after
		// pages 2 and 1 have already been streamed and written to Postgres!).
		// Note: page 0 omits page_number on the wire (empty string or "0").
		var failPage0 atomic.Bool
		failPage0.Store(true)
		var page0Hits atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, _ := url.ParseQuery(string(body))
			pn := form.Get("page_number")
			if (pn == "" || pn == "0") && failPage0.Load() {
				if page0Hits.Add(1) == 2 {
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": {"text/plain"}},
						Body:       io.NopCloser(strings.NewReader("temporary outage")),
						Request:    r,
					}, nil
				}
			}
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		trackedIDs := []uuid.UUID{tracked[0].id, tracked[1].id, tracked[2].id}
		err := database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			_, err := StepHistory(ctx, database, nil, client, mid.UUID(), pspID, now)
			require.Error(t, err, "mid-window page failure must return error")

			// HistoryCursor MUST NOT have advanced past the partially processed window!
			_, started, markErr := reconcile.HistoryMark(ctx, database.Gen(ctx), mid.UUID(), pspID, reconcile.HistoryCursor)
			require.NoError(t, markErr)
			require.False(t, started, "HistoryCursor must NOT advance when a mid-window page fails")

			// Pages 2 and 1 were streamed and persisted incrementally before page 0 failed:
			// tracked[2] (page 2) and tracked[1] (page 1) are already recorded; tracked[0] (page 0) is not!
			var partialCount int
			require.NoError(t, database.DataPool().QueryRow(ctx,
				`SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1 AND subscription_id = ANY($2::uuid[])`,
				mid.UUID(), trackedIDs).Scan(&partialCount))
			require.Equal(t, 2, partialCount, "streaming must persist completed pages 2 and 1 incrementally before page 0 fails")

			// Clear the outage and retry: completes idempotently and advances cursor.
			failPage0.Store(false)
			wait, err := StepHistory(ctx, database, nil, client, mid.UUID(), pspID, now)
			require.NoError(t, err)
			require.Equal(t, time.Second, wait)

			cursor, started, markErr := reconcile.HistoryMark(ctx, database.Gen(ctx), mid.UUID(), pspID, reconcile.HistoryCursor)
			require.NoError(t, markErr)
			require.True(t, started)
			// Window 1 [now-7d, now) was dense (>=2000 txns), shrinking window -> 84h;
			// subsequent sparse windows recovered to 7d and landed cleanly on hotCutoff (now - 60d)!
			hotCutoff := now.Add(-reconcile.HotHistoryWindow)
			require.True(t, cursor.Equal(hotCutoff), "Phase 2a must land cleanly on exact HotHistoryWindow boundary %s, got %s", hotCutoff, cursor)

			var finalCount int
			require.NoError(t, database.DataPool().QueryRow(ctx,
				`SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1 AND subscription_id = ANY($2::uuid[])`,
				mid.UUID(), trackedIDs).Scan(&finalCount))
			require.Equal(t, 3, finalCount, "retry must record all 3 tracked subscriptions' sales with zero duplicates")
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("adaptive_shrink_on_dense_hot_boundary_and_grow_on_sparse_cold_ranges", func(t *testing.T) {
		mid, pspID, prodID, _ := seedBase(t, "adapt")
		mctx := merchant.WithID(t.Context(), mid)

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		fillerSched := gateway.AddSchedule(nmimock.Schedule{
			Vault: vault, Plan: "monthly", Amount: "1.00", Days: 30,
			Created: now.Add(-30 * 24 * time.Hour), NextBilling: now.Add(20 * 24 * time.Hour),
		})
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			cid := uuid.New()
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
				return err
			}
			if _, err := gen.New(tx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: cid, Rail: string(models.RailNMI),
				RailCustomerRef: vault, RailMethodRef: gateway.Vault(vault).BillingID, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, unverified_reason, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, NULL, 'unverified', 'awaiting_provider', 'nmi', 'nmi_schedule', true, $5, $6)`,
				mid.UUID(), uuid.New(), cid, prodID, fillerSched, pspID)
			return err
		}))
		// Put 2,050 sales in [now - 7d, now) to trigger dense shrink (7d -> 84h) in Phase 2a.
		saleBase := now.Add(-6 * 24 * time.Hour)
		for i := range 2*nmiint.QueryPageLimit + 50 {
			gateway.AddSale(nmimock.Sale{
				Vault:      vault,
				ScheduleID: fillerSched,
				Amount:     "1.00",
				At:         saleBase.Add(time.Duration(i) * time.Minute),
			})
		}

		var mu sync.Mutex
		type queriedSpan struct {
			start, end time.Time
			dur        time.Duration
		}
		var spans []queriedSpan
		seenWindow := map[string]bool{}
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, _ := url.ParseQuery(string(body))
			sd, ed := form.Get("start_date"), form.Get("end_date")
			key := sd + "|" + ed
			mu.Lock()
			if !seenWindow[key] && sd != "" && ed != "" {
				seenWindow[key] = true
				s, _ := time.ParseInLocation(nmiint.QueryTimeFormat, sd, time.UTC)
				e, _ := time.ParseInLocation(nmiint.QueryTimeFormat, ed, time.UTC)
				spans = append(spans, queriedSpan{start: s, end: e.Add(time.Second), dur: e.Add(time.Second).Sub(s)})
			}
			mu.Unlock()
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		hotCutoff := now.Add(-reconcile.HotHistoryWindow)

		err := database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			// Run 1 (Phase 2a): crosses dense week -> shrinks to 84h -> recovers to 7d -> stops right at hotCutoff.
			wait, err := StepHistory(ctx, database, nil, client, mid.UUID(), pspID, now)
			require.NoError(t, err)
			require.Equal(t, time.Second, wait)

			cursor, started, err := reconcile.HistoryMark(ctx, database.Gen(ctx), mid.UUID(), pspID, reconcile.HistoryCursor)
			require.NoError(t, err)
			require.True(t, started)
			require.True(t, cursor.Equal(hotCutoff), "Phase 2a must stop at exact hotCutoff %s, got %s", hotCutoff, cursor)

			mu.Lock()
			require.GreaterOrEqual(t, len(spans), 3)
			require.Equal(t, 7*24*time.Hour, spans[0].dur, "first window starts at 7d")
			require.Equal(t, 84*time.Hour, spans[1].dur, "dense window must shrink next window to 84h")
			require.Equal(t, 7*24*time.Hour, spans[2].dur, "sparse 84h window recovers back to 7d in hot window")
			for _, sp := range spans {
				require.LessOrEqual(t, sp.dur, 7*24*time.Hour, "hot window must never exceed 7d")
				require.False(t, sp.start.Before(hotCutoff), "Phase 2a must not overshoot hotCutoff")
			}
			hotCount := len(spans)
			mu.Unlock()

			// Run 2 (Phase 2b): sparse cold history grows 7d -> 14d -> 28d -> 30d!
			_, err = StepHistory(ctx, database, nil, client, mid.UUID(), pspID, now)
			require.NoError(t, err)

			mu.Lock()
			coldSpans := spans[hotCount:]
			mu.Unlock()
			require.GreaterOrEqual(t, len(coldSpans), 4)
			require.Equal(t, 7*24*time.Hour, coldSpans[0].dur)
			require.Equal(t, 14*24*time.Hour, coldSpans[1].dur, "Phase 2b sparse history must grow 7d -> 14d")
			require.Equal(t, 28*24*time.Hour, coldSpans[2].dur, "Phase 2b sparse history must grow 14d -> 28d")
			require.Equal(t, 30*24*time.Hour, coldSpans[3].dur, "Phase 2b sparse history must cap at 30d")
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("xml_syntax_error_bisects_monotonically_and_credentials_refused_never_bisects", func(t *testing.T) {
		mid, pspID, _, _ := seedBase(t, "bisect")
		mctx := merchant.WithID(t.Context(), mid)

		// Put a deterministic corrupt XML record at now - 5d (inside the older half
		// [now - 7d, now - 3.5d) of the first 7-day window [now - 7d, now)).
		corruptAt := now.Add(-5 * 24 * time.Hour)
		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, _ := url.ParseQuery(string(body))
			s, errS := time.ParseInLocation(nmiint.QueryTimeFormat, form.Get("start_date"), time.UTC)
			e, errE := time.ParseInLocation(nmiint.QueryTimeFormat, form.Get("end_date"), time.UTC)
			if errS == nil && errE == nil && !corruptAt.Before(s) && !corruptAt.After(e) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/xml"}},
					Body:       io.NopCloser(strings.NewReader("<nm_response><transaction><transaction_id>bad</broken></nm_response>")),
					Request:    r,
				}, nil
			}
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		err := database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			_, err := StepHistory(ctx, database, nil, client, mid.UUID(), pspID, now)
			require.Error(t, err, "corrupt sub-window at min split granularity must fail loudly")
			require.True(t, isXMLSyntaxError(err), "must preserve *xml.SyntaxError, got %v", err)

			// HistoryCursor must have advanced monotonically past clean newer
			// sub-windows up to right after corruptAt, and MUST NOT pass corruptAt!
			cursor, started, markErr := reconcile.HistoryMark(ctx, database.Gen(ctx), mid.UUID(), pspID, reconcile.HistoryCursor)
			require.NoError(t, markErr)
			require.True(t, started)
			require.True(t, cursor.Before(now), "clean newer halves must advance HistoryCursor")
			require.True(t, cursor.After(corruptAt), "HistoryCursor must NEVER advance past the corrupt sub-window (%s vs %s)", cursor, corruptAt)
			return nil
		})
		require.NoError(t, err)

		// Now test credentials refused (401): must abort on request #1 with zero bisection.
		midAuth, pspAuth, _, _ := seedBase(t, "auth401")
		mctxAuth := merchant.WithID(t.Context(), midAuth)
		gatewayAuth := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var hits atomic.Int32
		gatewayAuth.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			hits.Add(1)
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": {"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("Authentication Failed")),
				Request:    r,
			}, nil
		})
		clientAuth := newMockNMIClient(t, gatewayAuth)
		err = database.RunInMerchantConn(mctxAuth, func(ctx context.Context) error {
			_, err := StepHistory(ctx, database, nil, clientAuth, midAuth.UUID(), pspAuth, now)
			require.Error(t, err)
			require.True(t, reconcile.IsCredentialsRefused(err), "401 must classify as IsCredentialsRefused")
			require.Equal(t, int32(1), hits.Load(), "credentials refusal must never bisect or retry")
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("sub_second_watermarks_truncate_cleanly_without_inverted_bounds", func(t *testing.T) {
		mid, pspID, _, _ := seedBase(t, "subsec")
		mctx := merchant.WithID(t.Context(), mid)

		// Seed sub-second HistoryCursor and HistoryRows marks (same second, 500ms apart)
		// and a sub-second clock so from/to truncation is exercised end to end.
		subNow := now.Add(750 * time.Millisecond)
		subMark := now.Add(-2 * time.Hour).Add(500 * time.Millisecond)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: mid.UUID(), PspID: pspID, EventDomain: string(reconcile.HistoryCursor), WatermarkAt: subMark,
			}); err != nil {
				return err
			}
			return q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: mid.UUID(), PspID: pspID, EventDomain: string(reconcile.HistoryRows), WatermarkAt: subMark.Add(250 * time.Millisecond),
			})
		}))

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		var inverted atomic.Bool
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, _ := url.ParseQuery(string(body))
			s, errS := time.ParseInLocation(nmiint.QueryTimeFormat, form.Get("start_date"), time.UTC)
			e, errE := time.ParseInLocation(nmiint.QueryTimeFormat, form.Get("end_date"), time.UTC)
			if errS == nil && errE == nil && e.Before(s) {
				inverted.Store(true)
			}
			return serve(), nil
		})

		client := newMockNMIClient(t, gateway)
		err := database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			_, err := StepHistory(ctx, database, nil, client, mid.UUID(), pspID, subNow)
			require.NoError(t, err)
			require.False(t, inverted.Load(), "StepHistory must never emit end_date < start_date on sub-second watermarks")
			return nil
		})
		require.NoError(t, err)
	})
}

func TestStepVaultHydrationStreamingFillMissingOnlyLinkingAndGuards(t *testing.T) {
	database, schema := testNMIPostgres(t, "nmi_vault_hydr")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	_, err := database.DataPool().Exec(t.Context(),
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "vault-hydr-"+uuid.NewString()[:8])
	require.NoError(t, err)

	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})

	// Seed 110 filler vaults first so GET /v5/customers spans 2 pages (100 + remainder),
	// proving bounded per-page streaming and multi-step cursor handoff!
	for range 110 {
		gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "0000", Exp: "1129"})
	}

	// Vault 1 (Customer 1): partial local card metadata matching last4="1111" ->
	// FillMissingOnly must preserve existing brand="visa" & last4="1111" (NOT
	// overwrite brand with mastercard) while filling missing exp=12/2030 and rail_method_ref!
	v1 := gateway.AddVault(nmimock.Card{Brand: "mastercard", Last4: "1111", Exp: "1230"})
	v1Billing := gateway.Vault(v1).BillingID

	// Vault 2 (Customer 2): unambiguous single vault via psp_customers only, with active,
	// canceled, pending, awaiting_method, and non-card unlinked subscriptions -> must create
	// payment_method and link ONLY the active card subscription!
	v2 := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "2222", Exp: "0831"})
	v2Billing := gateway.Vault(v2).BillingID

	// Vault 3a & 3b (Customer 3): customer holds TWO distinct vaults on the same PSP ->
	// must hydrate missing metadata on both payment_methods, and REFUSE to guess which
	// vault to link onto Customer 3's unlinked active subscription!
	v3a := gateway.AddVault(nmimock.Card{Brand: "amex", Last4: "3331", Exp: "0530"})
	v3b := gateway.AddVault(nmimock.Card{Brand: "discover", Last4: "3332", Exp: "0630"})

	// Vault 45 (Customer 4 & Customer 5): TWO customers share the SAME vault ->
	// must REFUSE to link onto either customer's unlinked active subscription!
	v45 := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4545", Exp: "0930"})

	// Vault 6 (Customer 6): contradicting local last4 ("1111" vs remote "9999") ->
	// must NOT stitch remote expiry or rail_method_ref onto pmContradict!
	vContradict := gateway.AddVault(nmimock.Card{Brand: "mastercard", Last4: "9999", Exp: "1230"})

	// Vault 7 & 8 (Customer 7): removed method and unreferenced closed method ->
	// neither must be hydrated!
	vRemoved := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "7771", Exp: "0430"})
	vClosed := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "7772", Exp: "0430"})

	cust1, cust2, cust3, cust4, cust5, cust6, cust7 := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	pm1, pm3a, pm3b, pmContradict, pmRemoved, pmClosedUnref := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sub2Active, sub2Canceled, sub2Pending, sub2Awaiting, sub2NonCard := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sub3Active, sub4Active, sub5Active := uuid.New(), uuid.New(), uuid.New()

	strPtr := func(s string) *string { return &s }

	mctx := merchant.WithID(t.Context(), mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-hydr", Rail: "nmi", Environment: "test", AccountID: "gw-hydr",
		}); err != nil {
			return err
		}
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID); err != nil {
			return err
		}
		for _, c := range []uuid.UUID{cust1, cust2, cust3, cust4, cust5, cust6, cust7} {
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c); err != nil {
				return err
			}
		}

		// Customer 1: payment method with existing brand="visa", last4="1111", missing exp and rail_method_ref.
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pm1, MerchantID: mid.UUID(), CustomerID: cust1, Rail: string(models.RailNMI),
			RailCustomerRef: v1, PspID: &pspID, CardBrand: strPtr("visa"), CardLast4: strPtr("1111"),
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}

		// Customer 2: psp_customers ref only (no payment_methods row yet).
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.psp_customers (merchant_id, customer_id, psp_id, remote_customer_ref, updated_at)
			 VALUES ($1, $2, $3, $4, $5)`,
			mid.UUID(), cust2, pspID, v2, now); err != nil {
			return err
		}

		// Customer 3: TWO distinct vaults (v3a & v3b), both missing exp/brand/last4.
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pm3a, MerchantID: mid.UUID(), CustomerID: cust3, Rail: string(models.RailNMI),
			RailCustomerRef: v3a, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pm3b, MerchantID: mid.UUID(), CustomerID: cust3, Rail: string(models.RailNMI),
			RailCustomerRef: v3b, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}

		// Customer 4 & Customer 5 share v45 via payment_methods.
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: cust4, Rail: string(models.RailNMI),
			RailCustomerRef: v45, RailMethodRef: "b_c4", PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: cust5, Rail: string(models.RailNMI),
			RailCustomerRef: v45, RailMethodRef: "b_c5", PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}

		// Customer 6: local last4="1111" contradicts remote last4="9999".
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmContradict, MerchantID: mid.UUID(), CustomerID: cust6, Rail: string(models.RailNMI),
			RailCustomerRef: vContradict, PspID: &pspID, CardBrand: strPtr("visa"), CardLast4: strPtr("1111"),
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}

		// Customer 7: removed method (even with rail_method_ref) and closed method without rail_method_ref.
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmRemoved, MerchantID: mid.UUID(), CustomerID: cust7, Rail: string(models.RailNMI),
			RailCustomerRef: vRemoved, RailMethodRef: gateway.Vault(vRemoved).BillingID, PspID: &pspID,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE `+schema+`.payment_methods SET status = $3 WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), pmRemoved, payments.CardStatusRemoved); err != nil {
			return err
		}
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmClosedUnref, MerchantID: mid.UUID(), CustomerID: cust7, Rail: string(models.RailNMI),
			RailCustomerRef: vClosed, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE `+schema+`.payment_methods SET status = $3 WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), pmClosedUnref, payments.CardStatusClosed); err != nil {
			return err
		}

		invSeq := int64(5000)
		insertSub := func(id, cid uuid.UUID, status string, dunningState, endReason *string, ref string, cardSub bool) error {
			var periodEnd *time.Time
			if status == "past_due" {
				t := now.Add(-24 * time.Hour)
				periodEnd = &t
			}
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, end_reason, current_period_ends_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'nmi', 'nmi_schedule', $9, $10, $11)`,
				mid.UUID(), id, cid, prodID, priceID, status, endReason, periodEnd, cardSub, ref, pspID)
			if err != nil {
				return err
			}
			if status == "past_due" && dunningState != nil && *dunningState == "awaiting_method" {
				invSeq++
				_, err = tx.Exec(ctx,
					`INSERT INTO `+schema+`.invoices (
						merchant_id, customer_id, subscription_id, number, origin, subscription_bill_kind,
						collection_owner, status, payment_status, collection_method, currency, subtotal, total,
						period_starts_at, period_ends_at, due_at, dunning_declines, dunning_transient_declines,
						dunning_wait, dunning_ends_at, finalized_at, created_at, updated_at
					) VALUES ($1, $2, $3, $4, 'subscription', 'renewal', 'nmi_schedule', 'open', 'requires_payment_method', 'charge_automatically', 'USD', 10000000, 10000000, $5, $6, $5, 1, 0, 'payment_method', $7, $8, $8, $8)`,
					mid.UUID(), cid, id, invSeq, *periodEnd, periodEnd.Add(30*24*time.Hour), now.Add(14*24*time.Hour), now)
			}
			return err
		}
		if err := insertSub(sub2Active, cust2, "active", nil, nil, "s_c2_active", true); err != nil {
			return err
		}
		if err := insertSub(sub2Canceled, cust2, "ended", nil, strPtr("merchant"), "s_c2_canceled", true); err != nil {
			return err
		}
		if err := insertSub(sub2Pending, cust2, "ended", nil, strPtr("abandoned"), "s_c2_pending", true); err != nil {
			return err
		}
		if err := insertSub(sub2Awaiting, cust2, "past_due", strPtr("awaiting_method"), nil, "s_c2_awaiting", true); err != nil {
			return err
		}
		if err := insertSub(sub2NonCard, cust2, "active", nil, nil, "s_c2_noncard", false); err != nil {
			return err
		}
		if err := insertSub(sub3Active, cust3, "active", nil, nil, "s_c3_active", true); err != nil {
			return err
		}
		if err := insertSub(sub4Active, cust4, "active", nil, nil, "s_c4_active", true); err != nil {
			return err
		}
		return insertSub(sub5Active, cust5, "active", nil, nil, "s_c5_active", true)
	}))

	client := newMockNMIClient(t, gateway)

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		// 1. Advisory mode: streams all pages, reports pending hydration/links, ZERO DB mutations!
		advRes, err := StepVaultHydration(ctx, database, client, mid.UUID(), pspID, "", true, now)
		require.NoError(t, err)
		require.Equal(t, 2, advRes.Pages)
		require.Equal(t, 118, advRes.VaultsSeen)
		require.Equal(t, 3, advRes.MethodsHydrated, "only pm1, pm3a, pm3b should be eligible (contradicting, removed, unref-closed skipped)")
		require.Equal(t, 1, advRes.SubscriptionsLinked, "advisory should count only unambiguous customer 2 active card sub")

		// Verify ZERO DB writes happened in advisory mode!
		pm1AfterAdv, err := database.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pm1})
		require.NoError(t, err)
		require.Nil(t, pm1AfterAdv.CardExpMonth, "advisory mode must not mutate payment_methods")
		require.Nil(t, pm1AfterAdv.RailMethodRef, "advisory mode must not mutate rail_method_ref")
		var sub2PMAdv *uuid.UUID
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), sub2Active).Scan(&sub2PMAdv))
		require.Nil(t, sub2PMAdv, "advisory mode must not link subscription payment_method_id")

		// 2. Enforce mode with bounded 1-page step cursor handoff:
		// Step 1 reads page 1 (100 filler vaults) and hands off NextCursor.
		step1, err := stepVaultHydrationPages(ctx, database, client, mid.UUID(), pspID, "", 1, false, now)
		require.NoError(t, err)
		require.Equal(t, 1, step1.Pages)
		require.Equal(t, 100, step1.VaultsSeen)
		require.True(t, step1.HasMore)
		require.NotEmpty(t, step1.NextCursor)

		// Step 2 resumes from step1.NextCursor and finishes page 2 (18 vaults).
		step2, err := stepVaultHydrationPages(ctx, database, client, mid.UUID(), pspID, step1.NextCursor, 1, false, now)
		require.NoError(t, err)
		require.Equal(t, 1, step2.Pages)
		require.Equal(t, 18, step2.VaultsSeen)
		require.False(t, step2.HasMore)
		require.Empty(t, step2.NextCursor)
		require.Equal(t, 3, step2.MethodsHydrated, "pm1, pm3a, pm3b hydrated")
		require.Equal(t, 1, step2.SubscriptionsLinked, "only customer 2 active card sub linked")

		// Verify Customer 1 FillMissingOnly non-overwrite invariant!
		pm1Got, err := database.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pm1})
		require.NoError(t, err)
		require.Equal(t, "visa", models.DerefStr(pm1Got.CardBrand), "FillMissingOnly must NEVER overwrite existing non-empty card_brand")
		require.Equal(t, "1111", models.DerefStr(pm1Got.CardLast4), "FillMissingOnly must NEVER overwrite existing non-empty card_last4")
		require.NotNil(t, pm1Got.CardExpMonth)
		require.Equal(t, int16(12), *pm1Got.CardExpMonth)
		require.NotNil(t, pm1Got.CardExpYear)
		require.Equal(t, int16(2030), *pm1Got.CardExpYear)
		require.Equal(t, v1Billing, models.DerefStr(pm1Got.RailMethodRef), "missing rail_method_ref must be filled")

		// Verify Customer 6 contradicting last4 was NEVER stitched ("no Frankencard").
		pmContradictGot, err := database.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pmContradict})
		require.NoError(t, err)
		require.Equal(t, "visa", models.DerefStr(pmContradictGot.CardBrand))
		require.Equal(t, "1111", models.DerefStr(pmContradictGot.CardLast4))
		require.Nil(t, pmContradictGot.CardExpMonth, "contradicting last4 must never stitch remote expiry")
		require.Nil(t, pmContradictGot.CardExpYear, "contradicting last4 must never stitch remote expiry")
		require.Nil(t, pmContradictGot.RailMethodRef, "contradicting last4 must never stitch remote rail_method_ref")

		// Verify Customer 7 removed & unreferenced closed methods were NEVER hydrated.
		pmRemovedGot, err := database.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pmRemoved})
		require.NoError(t, err)
		require.Nil(t, pmRemovedGot.CardLast4, "removed payment method must never be hydrated")
		pmClosedGot, err := database.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pmClosedUnref})
		require.NoError(t, err)
		require.Nil(t, pmClosedGot.CardLast4, "closed payment method without rail_method_ref must never be hydrated")
		require.Nil(t, pmClosedGot.RailMethodRef, "closed payment method must never receive rail_method_ref")

		// Verify Customer 2 unambiguous active card sub linked while canceled, pending,
		// awaiting_method, and non-card subs stay unlinked!
		var sub2ActivePM *uuid.UUID
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), sub2Active).Scan(&sub2ActivePM))
		require.NotNil(t, sub2ActivePM, "unambiguous single-vault active card subscription must be linked")
		pm2Got, err := database.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: *sub2ActivePM})
		require.NoError(t, err)
		require.Equal(t, v2, models.DerefStr(pm2Got.RailCustomerRef))
		require.Equal(t, v2Billing, models.DerefStr(pm2Got.RailMethodRef))
		require.Equal(t, "visa", models.DerefStr(pm2Got.CardBrand))
		require.Equal(t, "2222", models.DerefStr(pm2Got.CardLast4))

		for label, sid := range map[string]uuid.UUID{
			"canceled":        sub2Canceled,
			"pending":         sub2Pending,
			"awaiting_method": sub2Awaiting,
			"non-card":        sub2NonCard,
		} {
			var spm *uuid.UUID
			require.NoError(t, database.DataPool().QueryRow(ctx,
				`SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), sid).Scan(&spm))
			require.Nil(t, spm, "%s subscription must NOT be linked by vault hydration", label)
		}

		// Verify Customer 3 (multi-vault) hydrated both cards but REFUSED to link subscription!
		pm3aGot, err := database.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pm3a})
		require.NoError(t, err)
		require.Equal(t, "3331", models.DerefStr(pm3aGot.CardLast4))
		pm3bGot, err := database.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pm3b})
		require.NoError(t, err)
		require.Equal(t, "3332", models.DerefStr(pm3bGot.CardLast4))
		var sub3PM *uuid.UUID
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), sub3Active).Scan(&sub3PM))
		require.Nil(t, sub3PM, "customer with multiple distinct vaults must NOT guess payment_method_id")

		// Verify Customer 4 & 5 (shared vault) REFUSED to link subscriptions!
		for _, sid := range []uuid.UUID{sub4Active, sub5Active} {
			var spm *uuid.UUID
			require.NoError(t, database.DataPool().QueryRow(ctx,
				`SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), sid).Scan(&spm))
			require.Nil(t, spm, "vault shared across multiple customers must NOT link payment_method_id")
		}

		// 3. Re-running hydration is a strict no-op (idempotent).
		rerun, err := StepVaultHydration(ctx, database, client, mid.UUID(), pspID, "", false, now)
		require.NoError(t, err)
		require.Zero(t, rerun.MethodsHydrated)
		require.Zero(t, rerun.SubscriptionsLinked)

		// 4. Targeted single-customer GetCustomer fallback still works cleanly on nmiPSPReader!
		beforeBulk := gateway.Reads()["v5:customers"]
		beforeSingle := gateway.Reads()["v5:customers/{id}"]
		reader := NewPSPReader(client, database, &vaultRosters{}, mid.UUID(), pspID, false, func() time.Time { return now }).(*nmiPSPReader)
		var counts nmiReadCounts
		targetRead := &nmiRead{
			sub:   &models.Subscription{ID: uuid.New(), MerchantID: mid.UUID(), PspID: pspID, Status: models.StatusActive},
			vault: v2,
			out:   &reconcile.PSPRead{},
		}
		reader.readCards(ctx, []*nmiRead{targetRead}, &counts)
		require.NoError(t, targetRead.out.Err)
		require.NotNil(t, targetRead.out.Billed)
		require.Equal(t, "2222", targetRead.out.Billed.Card.Last4)
		require.Equal(t, beforeBulk, gateway.Reads()["v5:customers"], "targeted readCards must never call /v5/customers")
		require.Equal(t, beforeSingle+1, gateway.Reads()["v5:customers/{id}"], "targeted readCards must use single GetCustomer fallback")
		return nil
	})
	require.NoError(t, err)
}

func TestVaultHydrationUniqueCollisionAndClosedMethodGuards(t *testing.T) {
	database, schema := testNMIPostgres(t, "nmi_vault_race")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custRace, custLink, custClosed := uuid.New(), uuid.New(), uuid.New()
	pmRaceA, pmRaceB, pmClosed := uuid.New(), uuid.New(), uuid.New()
	subLink1, subLink2, subPendingDirect, subClosedTarget := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	_, err := database.DataPool().Exec(t.Context(),
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "vault-race-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(t.Context(), mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-race", Rail: "nmi", Environment: "test", AccountID: "gw-race",
		}); err != nil {
			return err
		}
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID); err != nil {
			return err
		}
		for _, c := range []uuid.UUID{custRace, custLink, custClosed} {
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c); err != nil {
				return err
			}
		}

		// Two sibling rows for AdoptPaymentMethod collision test:
		// pmRaceA holds rail_method_ref = NULL; pmRaceB already holds "b_dup" (tests
		// both fast-path conflict skip and concurrent TOCTOU savepoint recovery).
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmRaceA, MerchantID: mid.UUID(), CustomerID: custRace, Rail: string(models.RailNMI),
			RailCustomerRef: "v_race_adopt", PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmRaceB, MerchantID: mid.UUID(), CustomerID: custRace, Rail: string(models.RailNMI),
			RailCustomerRef: "v_race_adopt", RailMethodRef: "b_existing", PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}

		// Closed payment method for existingID status re-check inside linkUnambiguousVaultSubscriptions.
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmClosed, MerchantID: mid.UUID(), CustomerID: custClosed, Rail: string(models.RailNMI),
			RailCustomerRef: "v_closed_link", RailMethodRef: "b_closed", PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE `+schema+`.payment_methods SET status = $3 WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), pmClosed, payments.CardStatusClosed); err != nil {
			return err
		}

		insertSub := func(id, cid uuid.UUID, status string, endReason *string, ref string) error {
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, $8, $9)`,
				mid.UUID(), id, cid, prodID, priceID, status, endReason, ref, pspID)
			return err
		}
		abandoned := "abandoned"
		if err := insertSub(subLink1, custLink, "active", nil, "s_race_1"); err != nil {
			return err
		}
		if err := insertSub(subLink2, custLink, "active", nil, "s_race_2"); err != nil {
			return err
		}
		if err := insertSub(subPendingDirect, custLink, "ended", &abandoned, "s_race_pending"); err != nil {
			return err
		}
		return insertSub(subClosedTarget, custClosed, "active", nil, "s_closed_target")
	}))

	// 1. AdoptPaymentMethod with colliding RailMethodRef still fills card metadata cleanly.
	writer := &reconcile.PGLocalWriter{DB: database, Now: func() time.Time { return now }}
	changed, err := writer.AdoptPaymentMethod(mctx, reconcile.AdoptPaymentMethodAction{
		PaymentMethodID: pmRaceA,
		Card:            models.Card{Brand: "visa", Last4: "8888", ExpMonth: 7, ExpYear: 2031},
		RailMethodRef:   "b_existing",
		FillMissingOnly: true,
	})
	require.NoError(t, err)
	require.True(t, changed)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		got, err := database.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: mid.UUID(), ID: pmRaceA})
		require.NoError(t, err)
		require.Equal(t, "visa", models.DerefStr(got.CardBrand))
		require.Equal(t, "8888", models.DerefStr(got.CardLast4))
		require.Nil(t, got.RailMethodRef, "colliding rail_method_ref must be omitted while card fields still adopt")
		return nil
	}))

	// 2. Concurrent linkUnambiguousVaultSubscriptions racing to create the same
	// (vault, billingID) row must recover cleanly via savepoint without 23505,
	// link both active subscriptions to the single created method, and refuse the pending sub.
	primary := vaultCard{
		BillingID: "b_concurrent",
		Card:      models.Card{Brand: "mastercard", Last4: "5555", ExpMonth: 10, ExpYear: 2030},
		Complete:  true,
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	counts := make([]int, 2)
	subBatches := [][]uuid.UUID{{subLink1, subPendingDirect}, {subLink2}}
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			n, lerr := linkUnambiguousVaultSubscriptions(mctx, database, mid.UUID(), pspID, custLink, "v_concurrent", primary, uuid.Nil, subBatches[idx], now)
			counts[idx] = n
			errs[idx] = lerr
		}(i)
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, 2, counts[0]+counts[1], "both active subs must link across concurrent create/reload race; pending sub must not link")

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var pmA, pmB, pmPending *uuid.UUID
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subLink1).Scan(&pmA))
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subLink2).Scan(&pmB))
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subPendingDirect).Scan(&pmPending))
		require.NotNil(t, pmA)
		require.NotNil(t, pmB)
		require.Equal(t, *pmA, *pmB, "concurrent links must converge on the same payment_method_id")
		require.Nil(t, pmPending, "atomic UPDATE guard must refuse linking pending subscriptions")
		return nil
	}))

	// 3. linkUnambiguousVaultSubscriptions re-checks existingID status inside tx and refuses closed methods.
	linkedClosed, err := linkUnambiguousVaultSubscriptions(mctx, database, mid.UUID(), pspID, custClosed, "v_closed_link", vaultCard{
		BillingID: "b_closed",
		Card:      models.Card{Brand: "visa", Last4: "6666", ExpMonth: 6, ExpYear: 2030},
		Complete:  true,
	}, pmClosed, []uuid.UUID{subClosedTarget}, now)
	require.NoError(t, err)
	require.Zero(t, linkedClosed, "closed existing payment method must not be linked")
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var spm *uuid.UUID
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT payment_method_id FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subClosedTarget).Scan(&spm))
		require.Nil(t, spm)
		return nil
	}))
}
