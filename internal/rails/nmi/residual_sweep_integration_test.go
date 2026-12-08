//go:build integration

package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

func TestNMIResidualSweepEndToEnd(t *testing.T) {
	database, schema := testNMIPostgres(t, "nmi_residual_sweep")
	ctx := t.Context()
	now := time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC)
	started := now.Add(-365 * 24 * time.Hour)
	endedPast := now.Add(-180 * 24 * time.Hour)
	readAt := now.Add(-time.Hour)

	type probeBehavior func(w http.ResponseWriter, railSubID string)

	setupEnv := func(t *testing.T, key string, archived bool, handler probeBehavior) (
		mid billing.MerchantID,
		pspID uuid.UUID,
		prodID uuid.UUID,
		priceID uuid.UUID,
		importID uuid.UUID,
		verifier *reconcile.Verifier,
		httpCalls *atomic.Int32,
		probedIDs *sync.Map,
	) {
		t.Helper()
		httpCalls = &atomic.Int32{}
		probedIDs = &sync.Map{}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpCalls.Add(1)
			var id string
			switch {
			case strings.HasPrefix(r.URL.Path, "/api/v5/subscriptions/"):
				id = strings.TrimPrefix(r.URL.Path, "/api/v5/subscriptions/")
			case strings.HasPrefix(r.URL.Path, "/subscriptions/"):
				id = strings.TrimPrefix(r.URL.Path, "/subscriptions/")
			default:
				http.NotFound(w, r)
				return
			}
			probedIDs.Store(id, true)
			w.Header().Set("Content-Type", "application/json")
			handler(w, id)
		}))
		t.Cleanup(srv.Close)

		mid = billing.MerchantID(uuid.New())
		prodID = uuid.New()
		priceID = uuid.New()
		importID = uuid.New()
		accID := "gw-res-" + key + "-" + uuid.NewString()[:6]
		pspID = merchants.PspID("nmi", "test", accID)

		_, err := database.DataPool().Exec(ctx,
			`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
			mid.UUID(), "nmi-res-"+key+"-"+uuid.NewString()[:6])
		require.NoError(t, err)

		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		src := merchantdocs.NewFileSource()
		src.Put(mid, merchantdocs.Set{
			HasMerchant: true,
			Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Res " + key}},
			PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
				"nmi-" + key: {
					Revision: 1,
					Value: merchantdocs.PSP{
						Rail:        "nmi",
						Environment: "test",
						AccountID:   accID,
						Archived:    archived,
						Secrets:     map[string]string{"security_key": "test_sec_key_" + key},
					},
				},
			},
		})
		cache := merchantdocs.NewCache(logger, src)
		t.Cleanup(cache.Close)
		merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
		require.NoError(t, err)
		merchSvc.WithRails(rails.DefaultStatic())
		database.SetMerchantConfig(merchSvc)
		cache.SetSync(merchSvc.SyncConfig)
		_, err = cache.Reload(ctx, mid)
		require.NoError(t, err)

		mctx := merchant.WithID(ctx, mid)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_months, provider_access_default, created_at, updated_at)
				 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $4::uuid, jsonb_build_object('psp_id', ($4::uuid)::text), 15000000, 'USD', 1, true, $5, $5)`,
				mid.UUID(), priceID, prodID, pspID, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.imports (id, merchant_id, kind, status, as_of, imported, updated, skipped, blocked)
				 VALUES ($1, $2, 'book', 'landed', $3, 1, 0, 0, 0)`,
				importID, mid.UUID(), now.Add(-48*time.Hour)); err != nil {
				return err
			}
			if err := q.UpsertPSPRosterMark(ctx, gen.UpsertPSPRosterMarkParams{
				MerchantID: mid.UUID(), PspID: pspID, WatermarkAt: now,
			}); err != nil {
				return err
			}
			if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: mid.UUID(), PspID: pspID, EventDomain: reconcile.HistoryCursor, WatermarkAt: reconcile.HistoryFloor,
			}); err != nil {
				return err
			}
			return q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
				MerchantID: mid.UUID(), PspID: pspID, EventDomain: reconcile.HistoryRows, WatermarkAt: reconcile.HistoryFloor.Add(10 * 24 * time.Hour),
			})
		}))

		nmiFactory := &NMIFactory{
			Gateway:   srv.URL,
			Transport: srv.Client().Transport,
			Log:       logger,
		}
		nmiRail := New(Deps{
			DB:          database,
			MerchantsFn: func() *merchants.Service { return merchSvc },
			NMIClients:  nmiFactory,
			Log:         logger,
		})
		verifier = &reconcile.Verifier{
			DB:    database,
			Clock: clockwork.NewFakeClockAt(now),
			Log:   logger,
			Builder: reconcile.MerchantFetcherBuilder{
				Rails:     rails.NewRegistry(nmiRail),
				Merchants: merchSvc,
				DB:        database,
				Log:       logger,
			},
		}
		return mid, pspID, prodID, priceID, importID, verifier, httpCalls, probedIDs
	}

	seedImportedSubWithID := func(t *testing.T, subID uuid.UUID, mid billing.MerchantID, pspID, prodID, priceID, importID uuid.UUID, railSubID, status string, prAt *time.Time, withMRR bool) (uuid.UUID, uuid.UUID) {
		t.Helper()
		if subID == uuid.Nil {
			subID = uuid.New()
		}
		custID := uuid.New()
		mctx := merchant.WithID(ctx, mid)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			txq := database.NewWithPgxTx(tx).Gen(ctx)
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			var ended *time.Time
			var cancelType *string
			var subStatus *string
			if status == "ended" {
				ended = &endedPast
				ct := "unknown"
				cancelType = &ct
				ss := "legacy_unknown"
				subStatus = &ss
			}
			if _, err := subscriptionlog.Write(mrrhistory.ForRestate(ctx), txq, mid.UUID(), nil, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
				var row gen.BillingSubscription
				err := tx.QueryRow(ctx, `
					INSERT INTO `+schema+`.subscriptions (
						id, merchant_id, customer_id, product_id, price_id, psp_id, rail,
						collection_policy, card_subscription, rail_subscription_id, status, sub_status,
						started_at, ended_at, cancel_type, provider_read_at, created_at, updated_at
					) VALUES ($1,$2,$3,$4,$5,$6,'nmi','nmi_schedule',true,$7,$8,$9,$10,$11,$12,$13,$14,$14)
					RETURNING *`,
					subID, mid.UUID(), custID, prodID, priceID, pspID, railSubID,
					status, subStatus, &started, ended, cancelType, prAt, now.Add(-48*time.Hour),
				).Scan(
					&row.ID, &row.PriceID, &row.ProductID, &row.Status, &row.Rail, &row.CollectionPolicy,
					&row.CardSubscription, &row.RailSubscriptionID, &row.PaymentMethodID,
					&row.CurrentPeriodStartsAt, &row.CurrentPeriodEndsAt, &row.StartedAt, &row.EndedAt,
					&row.CanceledAt, &row.CancelType, &row.ProviderOrderRef, &row.CreatedAt, &row.UpdatedAt,
					&row.TierGroup, &row.DeletionScheduledAt, &row.MerchantID, &row.CustomerID, &row.PspID,
					&row.DeletedAt, &row.RowVersion, &row.AccessDurationHoursSnapshot, &row.Quantity,
					&row.ProviderAccessDefaultSnapshot, &row.RailSubscriptionKey, &row.CheckoutSessionID,
					&row.ProviderEndedAt, &row.ProviderReadAt, &row.TermsSource,
					&row.TermsPriceID, &row.TermsAmount, &row.TermsCurrency, &row.TermsCadenceHours,
					&row.TermsCadenceMonths, &row.TermsAnchorAt, &row.TermsDueAt, &row.RailState,
					&row.PendingFromPriceID, &row.PendingPriceID, &row.PendingQuantity,
					&row.PendingEffectiveAt, &row.PendingAt, &row.TierChangeReceipt, &row.CalendarAnchorAt,
					&row.CancelAtPeriodEnd, &row.SubStatus, &row.SyncStatus,
				)
				if err != nil {
					return nil, err
				}
				return []gen.BillingSubscription{row}, nil
			}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.import_records (merchant_id, import_id, kind, source_id, psp_id, provider_ref, customer_id, object_id, state)
				 VALUES ($1, $2, 'subscription', $3, $4, $5, $6, $7, 'landed')`,
				mid.UUID(), importID, "src-"+subID.String(), pspID, railSubID, custID, subID); err != nil {
				return err
			}
			if withMRR {
				return mrrhistory.Restate(ctx, txq, mid.UUID(), []uuid.UUID{subID}, now)
			}
			return nil
		}))
		return subID, custID
	}
	seedImportedSub := func(t *testing.T, mid billing.MerchantID, pspID, prodID, priceID, importID uuid.UUID, railSubID, status string, prAt *time.Time, withMRR bool) (uuid.UUID, uuid.UUID) {
		return seedImportedSubWithID(t, uuid.Nil, mid, pspID, prodID, priceID, importID, railSubID, status, prAt, withMRR)
	}

	t.Run("happy_path_soft_deletes_404_hydrates_live_and_tombstone_and_is_idempotent", func(t *testing.T) {
		mid, pspID, prodID, priceID, importID, verifier, httpCalls, _ := setupEnv(t, "happy", false, func(w http.ResponseWriter, id string) {
			switch id {
			case "bogus-404":
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"error_code": "E_RESOURCE_NOT_FOUND", "message": "not found"})
			case "real-tombstone":
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"object": "subscription", "id": "real-tombstone", "delayed_condition": "inactive", "start_date": "20240101",
				})
			case "actually-live":
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"object": "subscription", "id": "actually-live", "delayed_condition": "active", "start_date": "20240201", "next_billing_date": "20270101",
				})
			default:
				http.NotFound(w, &http.Request{})
			}
		})

		// Seed 1 already-matched live sub + 3 unread canceled candidates ordered
		// so actually-live sorts BEFORE bogus-404, proving queueing a requested
		// read on a discovered live schedule never blocks later soft-deletes.
		seedImportedSub(t, mid, pspID, prodID, priceID, importID, "matched-live", "active", &readAt, false)
		liveID, _ := seedImportedSubWithID(t, uuid.MustParse("01910000-0000-7000-8000-000000000001"), mid, pspID, prodID, priceID, importID, "actually-live", "ended", nil, false)
		tombID, _ := seedImportedSubWithID(t, uuid.MustParse("01910000-0000-7000-8000-000000000002"), mid, pspID, prodID, priceID, importID, "real-tombstone", "ended", nil, false)
		bogusID, bogusCust := seedImportedSubWithID(t, uuid.MustParse("01910000-0000-7000-8000-000000000003"), mid, pspID, prodID, priceID, importID, "bogus-404", "ended", nil, true)

		// Advisory pass first: probes all 3, reports counts, performs ZERO DB mutations!
		advRes, advWait, err := verifier.StepResidualSweep(ctx, mid, pspID, uuid.Nil, true)
		require.NoError(t, err)
		require.Zero(t, advWait)
		require.Equal(t, 3, advRes.Probed)
		require.Equal(t, 1, advRes.NotFound)
		require.Equal(t, 1, advRes.WouldSoftDelete)
		require.Equal(t, 0, advRes.SoftDeleted)
		require.Equal(t, 1, advRes.FoundTombstone)
		require.Equal(t, 1, advRes.FoundLive)

		// Verify ZERO DB writes happened in advisory mode!
		var bogusDel *time.Time
		var tombRead, liveRead *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT deleted_at FROM `+schema+`.subscriptions WHERE id = $1`, bogusID).Scan(&bogusDel))
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT provider_read_at FROM `+schema+`.subscriptions WHERE id = $1`, tombID).Scan(&tombRead))
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT provider_read_at FROM `+schema+`.subscriptions WHERE id = $1`, liveID).Scan(&liveRead))
		require.Nil(t, bogusDel, "advisory mode must not soft-delete")
		require.Nil(t, tombRead, "advisory mode must not stamp provider_read_at on tombstone")
		require.Nil(t, liveRead, "advisory mode must not stamp provider_read_at on live schedule")

		// Clear any prior recompute queue entries from seeding so we prove
		// soft-delete itself enqueues Layer 2/3 recomputation!
		_, err = database.DataPool().Exec(ctx,
			`DELETE FROM `+schema+`.mrr_recompute_queue WHERE merchant_id = $1 AND customer_id = $2`,
			mid.UUID(), bogusCust)
		require.NoError(t, err)

		// Enforcing pass: soft-deletes bogus-404, stamps tombstone, stamps & queues live!
		res, wait, err := verifier.StepResidualSweep(ctx, mid, pspID, uuid.Nil, false)
		require.NoError(t, err)
		require.Zero(t, wait)
		require.Equal(t, 3, res.Probed)
		require.Equal(t, 1, res.SoftDeleted)
		require.Equal(t, []uuid.UUID{bogusID}, res.SoftDeletedIDs)
		require.Equal(t, 1, res.FoundTombstone)
		require.Equal(t, 1, res.FoundLive)
		require.Zero(t, res.ProbeErrors)

		// Verify bogus stub soft-deleted & MRR cleared & customer enqueued for recompute!
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT deleted_at FROM `+schema+`.subscriptions WHERE id = $1`, bogusID).Scan(&bogusDel))
		require.NotNil(t, bogusDel)
		var bogusMRRLevels int
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.mrr_log WHERE subscription_id = $1 AND kind = 'level'`, bogusID).Scan(&bogusMRRLevels))
		require.Zero(t, bogusMRRLevels)
		var recomputeQueued int
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.mrr_recompute_queue WHERE merchant_id = $1 AND customer_id = $2`, mid.UUID(), bogusCust).Scan(&recomputeQueued))
		require.Equal(t, 1, recomputeQueued)

		// Verify tombstone preserved with provider_read_at stamped and import_records marked read!
		var tombDel *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT deleted_at, provider_read_at FROM `+schema+`.subscriptions WHERE id = $1`, tombID).Scan(&tombDel, &tombRead))
		require.Nil(t, tombDel)
		require.NotNil(t, tombRead)
		var tombImportState string
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT state FROM `+schema+`.import_records WHERE object_id = $1`, tombID).Scan(&tombImportState))
		require.Equal(t, "read", tombImportState)

		// Verify live schedule preserved with provider_read_at stamped and psp_reads queued!
		var liveDel *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT deleted_at, provider_read_at FROM `+schema+`.subscriptions WHERE id = $1`, liveID).Scan(&liveDel, &liveRead))
		require.Nil(t, liveDel)
		require.NotNil(t, liveRead)
		var queuedReads int
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.psp_reads WHERE subscription_id = $1 AND 'requested' = ANY(reasons)`, liveID).Scan(&queuedReads))
		require.Equal(t, 1, queuedReads)

		// Verify durable ResidualSweepDone stamped!
		var sweepState *string
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT residual_sweep_state FROM `+schema+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`,
			mid.UUID(), pspID).Scan(&sweepState))
		require.NotNil(t, sweepState)
		require.Equal(t, jobargs.ResidualSweepDone, *sweepState)

		// Idempotency: re-running is a clean 0-probe, 0-HTTP-call no-op!
		callsBefore := httpCalls.Load()
		res2, wait2, err := verifier.StepResidualSweep(ctx, mid, pspID, uuid.Nil, false)
		require.NoError(t, err)
		require.Zero(t, wait2)
		require.Zero(t, res2.Probed)
		require.Zero(t, res2.SoftDeleted)
		require.Equal(t, callsBefore, httpCalls.Load(), "re-running Phase 3 must make zero HTTP calls")
	})

	t.Run("wrong_key_circuit_breaker_blocks_all_soft_deletes_on_zero_match_rate", func(t *testing.T) {
		mid, pspID, prodID, priceID, importID, verifier, httpCalls, _ := setupEnv(t, "wrongkey", false, func(w http.ResponseWriter, _ string) {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error_code": "E_RESOURCE_NOT_FOUND"})
		})

		// Seed 10 legacy-imported canceled subs with ZERO matches (simulates wrong API key!).
		for i := 0; i < 10; i++ {
			_, _ = seedImportedSub(t, mid, pspID, prodID, priceID, importID, "wk-"+uuid.NewString()[:8], "ended", nil, false)
		}

		res, wait, err := verifier.StepResidualSweep(ctx, mid, pspID, uuid.Nil, false)
		require.NoError(t, err)
		require.Zero(t, wait)
		require.True(t, res.CircuitBreakerTripped, "0% match across 10 imported subs MUST trip circuit breaker")
		require.Zero(t, res.SoftDeleted)
		require.Zero(t, httpCalls.Load(), "circuit breaker must abort BEFORE probing NMI")

		// Verify ALL 10 rows remain untouched!
		var deletedCount int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND deleted_at IS NOT NULL`,
			mid.UUID()).Scan(&deletedCount))
		require.Zero(t, deletedCount)

		// Verify operator incident raised!
		var incCount int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.incidents WHERE merchant_id = $1 AND subject = $2`,
			mid.UUID(), reconcile.PSPWrongKeySuspected).Scan(&incCount))
		require.Equal(t, 1, incCount, "wrong-key circuit breaker must raise operator incident")
	})

	t.Run("wrong_key_circuit_breaker_blocks_on_high_unmatched_live_ratio", func(t *testing.T) {
		mid, pspID, prodID, priceID, importID, verifier, httpCalls, _ := setupEnv(t, "wronglive", false, func(w http.ResponseWriter, _ string) {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error_code": "E_RESOURCE_NOT_FOUND"})
		})

		// 3 matched live + 3 unmatched live (= 50% unmatched across 6 live subs) + 2 bogus canceled!
		for i := 0; i < 3; i++ {
			seedImportedSub(t, mid, pspID, prodID, priceID, importID, "live-ok-"+uuid.NewString()[:6], "active", &readAt, false)
			seedImportedSub(t, mid, pspID, prodID, priceID, importID, "live-miss-"+uuid.NewString()[:6], "active", nil, false)
		}
		seedImportedSub(t, mid, pspID, prodID, priceID, importID, "bogus-live-test", "ended", nil, false)

		res, _, err := verifier.StepResidualSweep(ctx, mid, pspID, uuid.Nil, false)
		require.NoError(t, err)
		require.True(t, res.CircuitBreakerTripped, "50% unmatched live imported subs MUST trip circuit breaker")
		require.Zero(t, res.SoftDeleted)
		require.Zero(t, httpCalls.Load())
	})

	t.Run("archived_psp_makes_zero_http_calls_and_zero_db_writes", func(t *testing.T) {
		mid, pspID, prodID, priceID, importID, verifier, httpCalls, _ := setupEnv(t, "arch", true, func(w http.ResponseWriter, _ string) {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error_code": "E_RESOURCE_NOT_FOUND"})
		})
		seedImportedSub(t, mid, pspID, prodID, priceID, importID, "arch-matched", "active", &readAt, false)
		bogusID, _ := seedImportedSub(t, mid, pspID, prodID, priceID, importID, "arch-bogus", "ended", nil, false)

		res, wait, err := verifier.StepResidualSweep(ctx, mid, pspID, uuid.Nil, false)
		require.NoError(t, err)
		require.Zero(t, wait)
		require.Zero(t, res)
		require.Zero(t, httpCalls.Load(), "archived PSP must make ZERO NMI HTTP calls")

		var del *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT deleted_at FROM `+schema+`.subscriptions WHERE id = $1`, bogusID).Scan(&del))
		require.Nil(t, del, "archived PSP must make ZERO DB writes")
	})

	t.Run("malformed_200_route_404_and_credentials_refused_never_soft_delete", func(t *testing.T) {
		mid, pspID, prodID, priceID, importID, verifier, _, _ := setupEnv(t, "errs", false, func(w http.ResponseWriter, id string) {
			switch id {
			case "err-200-empty":
				w.WriteHeader(http.StatusOK)
			case "err-200-empty-json":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			case "err-200-missing-id":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"delayed_condition":"inactive"}`))
			case "err-route-404":
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error_code":"E_ROUTE_NOT_FOUND"}`))
			}
		})
		seedImportedSub(t, mid, pspID, prodID, priceID, importID, "err-matched", "active", &readAt, false)
		id200Empty, _ := seedImportedSub(t, mid, pspID, prodID, priceID, importID, "err-200-empty", "ended", nil, false)
		id200Obj, _ := seedImportedSub(t, mid, pspID, prodID, priceID, importID, "err-200-empty-json", "ended", nil, false)
		id200NoID, _ := seedImportedSub(t, mid, pspID, prodID, priceID, importID, "err-200-missing-id", "ended", nil, false)
		idRoute, _ := seedImportedSub(t, mid, pspID, prodID, priceID, importID, "err-route-404", "ended", nil, false)

		res, wait, err := verifier.StepResidualSweep(ctx, mid, pspID, uuid.Nil, false)
		require.NoError(t, err)
		require.Zero(t, wait)
		require.Equal(t, 4, res.Probed)
		require.Equal(t, 4, res.ProbeErrors)
		require.Zero(t, res.SoftDeleted)
		require.Zero(t, res.NotFound)

		for _, id := range []uuid.UUID{id200Empty, id200Obj, id200NoID, idRoute} {
			var del *time.Time
			require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT deleted_at FROM `+schema+`.subscriptions WHERE id = $1`, id).Scan(&del))
			require.Nil(t, del, "malformed 200 or route-404 must NEVER soft-delete")
		}
		// Must NOT mark ResidualSweepDone when ProbeErrors > 0!
		var sweepState *string
		qErr := database.DataPool().QueryRow(ctx,
			`SELECT residual_sweep_state FROM `+schema+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`,
			mid.UUID(), pspID).Scan(&sweepState)
		if !errors.Is(qErr, pgx.ErrNoRows) {
			require.NoError(t, qErr)
			require.Nil(t, sweepState)
		}

		// Now test 401 credentials refusal on a fresh PSP.
		mid401, psp401, prod401, price401, imp401, ver401, _, _ := setupEnv(t, "cred401", false, func(w http.ResponseWriter, _ string) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error_code":"E_UNAUTHORIZED"}`))
		})
		seedImportedSub(t, mid401, psp401, prod401, price401, imp401, "c401-matched", "active", &readAt, false)
		id401, _ := seedImportedSub(t, mid401, psp401, prod401, price401, imp401, "c401-bogus", "ended", nil, false)

		_, _, err = ver401.StepResidualSweep(ctx, mid401, psp401, uuid.Nil, false)
		require.Error(t, err)
		require.True(t, reconcile.IsCredentialsRefused(err))
		var del401 *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT deleted_at FROM `+schema+`.subscriptions WHERE id = $1`, id401).Scan(&del401))
		require.Nil(t, del401, "401 credentials refused must NEVER soft-delete")
		var syncFailure string
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT failure FROM `+schema+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`,
			mid401.UUID(), psp401).Scan(&syncFailure))
		require.Equal(t, "credentials_refused", syncFailure)
	})

	t.Run("5xx_outage_aborts_wave_without_advancing_cursor_and_recovers_on_retry", func(t *testing.T) {
		var outageActive atomic.Bool
		outageActive.Store(true)

		mid, pspID, prodID, priceID, importID, verifier, _, _ := setupEnv(t, "outage5xx", false, func(w http.ResponseWriter, id string) {
			if strings.HasPrefix(id, "o2-") && outageActive.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error_code":"E_INTERNAL"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error_code": "E_RESOURCE_NOT_FOUND"})
		})
		seedImportedSub(t, mid, pspID, prodID, priceID, importID, "o-matched", "active", &readAt, false)

		// 10 ordered stubs: wave 1 (8 items) succeeds, wave 2 (2 items) hits 500!
		var subIDs []uuid.UUID
		for i := 0; i < 10; i++ {
			id := uuid.UUID{0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x70, 0x00, 0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, byte(i + 1)}
			railID := fmt.Sprintf("o1-%02d", i)
			if i >= 8 {
				railID = fmt.Sprintf("o2-%02d", i)
			}
			subID, _ := seedImportedSubWithID(t, id, mid, pspID, prodID, priceID, importID, railID, "ended", nil, false)
			subIDs = append(subIDs, subID)
		}

		res1, _, err := verifier.StepResidualSweep(ctx, mid, pspID, uuid.Nil, false)
		require.Error(t, err, "5xx wave outage must return error instead of plowing through")
		require.Equal(t, 8, res1.SoftDeleted)
		require.Equal(t, subIDs[7], res1.LastID, "LastID must NOT advance past the failed 5xx wave")
		require.True(t, res1.HasMore)

		// Verify wave 2 rows were untouched and ResidualSweepDone was NOT stamped.
		for _, id := range subIDs[8:] {
			var del *time.Time
			require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT deleted_at FROM `+schema+`.subscriptions WHERE id = $1`, id).Scan(&del))
			require.Nil(t, del)
		}

		// Outage clears -> resume from res1.LastID finishes wave 2 cleanly!
		outageActive.Store(false)
		res2, wait2, err := verifier.StepResidualSweep(ctx, mid, pspID, res1.LastID, false)
		require.NoError(t, err)
		require.Zero(t, wait2)
		require.Equal(t, 2, res2.SoftDeleted)
		require.False(t, res2.HasMore)
	})

	t.Run("disarmed_or_limited_merchant_aborts_before_burning_nmi_probes", func(t *testing.T) {
		mid, pspID, prodID, priceID, importID, verifier, httpCalls, _ := setupEnv(t, "upfrontg6", false, func(w http.ResponseWriter, _ string) {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error_code": "E_RESOURCE_NOT_FOUND"})
		})
		seedImportedSub(t, mid, pspID, prodID, priceID, importID, "ug6-matched", "active", &readAt, false)
		bogusID, _ := seedImportedSub(t, mid, pspID, prodID, priceID, importID, "ug6-bogus", "ended", nil, false)

		_, err := database.DataPool().Exec(ctx, `UPDATE billing.merchants SET writes = 'limited', destructive_armed = true WHERE id = $1`, mid.UUID())
		require.NoError(t, err)

		res, wait, err := verifier.StepResidualSweep(ctx, mid, pspID, uuid.Nil, false)
		require.NoError(t, err)
		require.Zero(t, wait)
		require.True(t, res.NotReady)
		require.Equal(t, 1, res.SkippedGuard6)
		require.Zero(t, httpCalls.Load(), "disarmed/limited merchant must NOT burn NMI probes in enforcing mode")

		var del *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT deleted_at FROM `+schema+`.subscriptions WHERE id = $1`, bogusID).Scan(&del))
		require.Nil(t, del)
	})

	t.Run("429_rate_limit_mid_batch_preserves_cursor_and_resumes_cleanly", func(t *testing.T) {
		var rateLimitActive atomic.Bool
		rateLimitActive.Store(true)

		mid, pspID, prodID, priceID, importID, verifier, _, _ := setupEnv(t, "rl429", false, func(w http.ResponseWriter, id string) {
			if strings.HasPrefix(id, "wave2-") && rateLimitActive.Load() {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error_code":"E_RATE_LIMITED"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error_code": "E_RESOURCE_NOT_FOUND"})
		})
		seedImportedSub(t, mid, pspID, prodID, priceID, importID, "rl-matched", "active", &readAt, false)

		// Create 10 candidates with ordered UUIDs so wave 1 (8 items) succeeds
		// and wave 2 (2 items) hits 429!
		var subIDs []uuid.UUID
		for i := 0; i < 10; i++ {
			id := uuid.UUID{0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x70, 0x00, 0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, byte(i + 1)}
			custID := uuid.New()
			railID := fmt.Sprintf("wave1-%02d", i)
			if i >= 8 {
				railID = fmt.Sprintf("wave2-%02d", i)
			}
			mctx := merchant.WithID(ctx, mid)
			require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO `+schema+`.subscriptions (
						id, merchant_id, customer_id, product_id, price_id, psp_id, rail,
						collection_policy, card_subscription, rail_subscription_id, status,
						started_at, ended_at, cancel_type, created_at, updated_at
					) VALUES ($1,$2,$3,$4,$5,$6,'nmi','nmi_schedule',true,$7,'canceled',$8,$9,'unknown',$10,$10)`,
					id, mid.UUID(), custID, prodID, priceID, pspID, railID, started, endedPast, now.Add(-48*time.Hour)); err != nil {
					return err
				}
				_, err := tx.Exec(ctx,
					`INSERT INTO `+schema+`.import_records (merchant_id, import_id, kind, source_id, psp_id, provider_ref, customer_id, object_id, state)
					 VALUES ($1, $2, 'subscription', $3, $4, $5, $6, $7, 'landed')`,
					mid.UUID(), importID, "src-rl-"+id.String(), pspID, railID, custID, id)
				return err
			}))
			subIDs = append(subIDs, id)
		}

		// First step: wave 1 (8 stubs) soft-deletes cleanly; wave 2 hits 429 -> returns wait > 0 with LastID = subIDs[7]!
		res1, wait1, err := verifier.StepResidualSweep(ctx, mid, pspID, uuid.Nil, false)
		require.NoError(t, err)
		require.Greater(t, wait1, time.Duration(0), "429 must return backoff wait")
		require.Equal(t, 8, res1.SoftDeleted)
		require.Equal(t, subIDs[7], res1.LastID, "LastID must advance past completed wave 1 only")
		require.True(t, res1.HasMore)

		// Lift rate limit & let the 1s account pacer backoff elapse before resuming from res1.LastID!
		rateLimitActive.Store(false)
		time.Sleep(1100 * time.Millisecond)
		res2, wait2, err := verifier.StepResidualSweep(ctx, mid, pspID, res1.LastID, false)
		require.NoError(t, err)
		require.Zero(t, wait2)
		require.Equal(t, 2, res2.SoftDeleted)
		require.False(t, res2.HasMore)
	})
}
