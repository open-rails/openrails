//go:build integration

package reconcile

import (
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
)

func TestWave2HotWindowBackoffWrongAccountZombieGuardAndCCBillPeriod(t *testing.T) {
	require.Equal(t, 35*24*time.Hour, HotHistoryWindow, "HotHistoryWindow must be 35 days")

	t.Run("park_inconclusive_psp_reads_exponential_backoff_and_weekly_cap", func(t *testing.T) {
		ctx, database, pool, schema, mid := setupMirrorTestDB(t)
		pspID := seedMirrorPSP(t, ctx, pool, schema, mid, "cc-backoff", "ccbill", "live", "945280")
		tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

		prodID, custID, subID := uuid.New(), uuid.New(), uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status)
			VALUES ($1, $2, $3, $4, $5, 'ccbill', 'provider', false, '099001', 'active')`,
			mid.UUID(), subID, custID, prodID, pspID)
		require.NoError(t, err)

		now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		wantWaits := []time.Duration{
			1 * time.Hour,
			2 * time.Hour,
			4 * time.Hour,
			8 * time.Hour,
			16 * time.Hour,
			24 * time.Hour,
			24 * time.Hour,
			24 * time.Hour,
			24 * time.Hour,
			7 * 24 * time.Hour,
			7 * 24 * time.Hour,
		}
		q := database.Gen(ctx)
		for i, wantWait := range wantWaits {
			readAt := now.Add(time.Duration(i) * time.Minute)
			require.NoError(t, q.ParkInconclusivePSPReads(ctx, gen.ParkInconclusivePSPReadsParams{
				MerchantID: mid.UUID(),
				Ids:        []uuid.UUID{subID},
				ReadAt:     readAt,
				FullRead:   false,
			}))
			var attempts int32
			var dueAt time.Time
			var reasons []string
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT attempts, due_at, reasons FROM `+tbl("psp_reads")+` WHERE merchant_id = $1 AND subscription_id = $2`,
				mid.UUID(), subID).Scan(&attempts, &dueAt, &reasons))
			require.Equal(t, int32(i+1), attempts)
			require.Equal(t, []string{"unverified"}, reasons)
			require.Equal(t, wantWait, dueAt.Sub(readAt), "attempt %d backoff mismatch", i+1)
		}
	})

	t.Run("wrong_account_marks_import_unresolved_and_clears_live_progress", func(t *testing.T) {
		ctx, database, pool, schema, mid := setupMirrorTestDB(t)
		pspID := seedMirrorPSP(t, ctx, pool, schema, mid, "cc-wrong", "ccbill", "live", "945281")
		tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

		now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		prodID, cust1, cust2, cust3 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		subWrong, subPreIsolated, subUnread := uuid.New(), uuid.New(), uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`, mid.UUID(), prodID)
		require.NoError(t, err)
		for _, cid := range []uuid.UUID{cust1, cust2, cust3} {
			_, err = pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid)
			require.NoError(t, err)
		}
		_, err = pool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at)
			VALUES ($1, $2, $3, $4, $5, 'ccbill', 'provider', false, '088001', 'active', NULL, NULL),
			       ($1, $6, $7, $4, $5, 'ccbill', 'provider', false, '088002', 'active', $8, $8),
			       ($1, $9, $10, $4, $5, 'ccbill', 'provider', false, '088003', 'active', NULL, NULL)`,
			mid.UUID(), subWrong, cust1, prodID, pspID, subPreIsolated, cust2, now.Add(-time.Hour), subUnread, cust3)
		require.NoError(t, err)

		imp, err := database.Gen(ctx).EnsureBookImport(ctx, gen.EnsureBookImportParams{MerchantID: mid.UUID(), AsOf: now})
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO `+tbl("import_records")+` (merchant_id, import_id, kind, source_id, psp_id, provider_ref, customer_id, object_id, state)
			VALUES ($1, $2, 'subscription', 'cc:wrong', $3, '088001', $4, $5, 'awaiting_read'),
			       ($1, $2, 'subscription', 'cc:preiso', $3, '088002', $6, $7, 'awaiting_read'),
			       ($1, $2, 'subscription', 'cc:unread', $3, '088003', $8, $9, 'awaiting_read')`,
			mid.UUID(), imp.ID, pspID, cust1, subWrong, cust2, subPreIsolated, cust3, subUnread)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO `+tbl("psp_reads")+` (merchant_id, subscription_id, psp_id, reasons, due_at)
			VALUES ($1, $2, $3, '{import}', $4)`, mid.UUID(), subWrong, pspID, now)
		require.NoError(t, err)

		// Before running wrongAccount read: subWrong + subUnread are waiting (2); subPreIsolated (provider_read_at IS NOT NULL and no psp_reads row) is already excluded!
		prog, err := database.Gen(ctx).LiveProviderReadProgress(ctx, gen.LiveProviderReadProgressParams{MerchantID: mid.UUID(), PspIds: []uuid.UUID{pspID}})
		require.NoError(t, err)
		require.Len(t, prog, 1)
		require.Equal(t, int64(2), prog[0].Waiting)

		// Run readBatch against a prober returning ErrWrongProviderAccount for subWrong.
		v := &Verifier{
			DB:    database,
			Clock: clockwork.NewFakeClockAt(now),
			Log:   slog.New(slog.DiscardHandler),
			Builder: MerchantFetcherBuilder{
				Rails: rails.DefaultStatic(),
			},
		}
		v.init()
		reader := probePSPReader{
			provider: ProviderCCBill,
			psp:      pspID,
			prober: &seqProber{fn: func(_ int, _ ProbeSubject) (*RemoteSnapshot, error) {
				return nil, fmt.Errorf("ccbill viewSubscriptionStatus: %w", ErrWrongProviderAccount)
			}},
		}
		mctx := merchant.WithID(ctx, mid)
		due := []gen.ListDuePSPReadsRow{{SubscriptionID: subWrong, Imported: true, Preparatory: true}}
		_, err = v.readBatch(mctx, v.lifecycle(), reader, ProviderCCBill, pspID, due, now, readFull)
		require.NoError(t, err)

		// Verify import_record transitioned to unresolved (wrong_account), psp_reads deleted, incident raised.
		var state string
		var reason *string
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT state, reason FROM `+tbl("import_records")+` WHERE merchant_id = $1 AND object_id = $2`,
			mid.UUID(), subWrong).Scan(&state, &reason))
		require.Equal(t, "unresolved", state)
		require.NotNil(t, reason)
		require.Equal(t, "wrong_account", *reason)

		var queuedReads int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM `+tbl("psp_reads")+` WHERE merchant_id = $1 AND subscription_id = $2`, mid.UUID(), subWrong).Scan(&queuedReads))
		require.Zero(t, queuedReads)

		var wrongIncidents int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM `+tbl("incidents")+` WHERE merchant_id = $1 AND type = $2 AND state = 'open'`, mid.UUID(), incidents.DriftWrongAccount).Scan(&wrongIncidents))
		require.Equal(t, 1, wrongIncidents)

		// Now only subUnread remains waiting (1).
		prog, err = database.Gen(ctx).LiveProviderReadProgress(ctx, gen.LiveProviderReadProgressParams{MerchantID: mid.UUID(), PspIds: []uuid.UUID{pspID}})
		require.NoError(t, err)
		require.Equal(t, int64(1), prog[0].Waiting)
	})

	t.Run("list_drift_active_sub_missing_access_skips_2022_and_overdue_zombies", func(t *testing.T) {
		ctx, database, pool, schema, mid := setupMirrorTestDB(t)
		pspID := seedMirrorPSP(t, ctx, pool, schema, mid, "cc-zombie", "ccbill", "live", "945282")
		tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

		now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		prodID := uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`, mid.UUID(), prodID)
		require.NoError(t, err)

		seedSub := func(ref string, nextBill time.Time) uuid.UUID {
			cid, sid := uuid.New(), uuid.New()
			_, err := pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid)
			require.NoError(t, err)
			_, err = pool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status)
				VALUES ($1, $2, $3, $4, $5, 'ccbill', 'provider', false, $6, 'active')`,
				mid.UUID(), sid, cid, prodID, pspID, ref)
			require.NoError(t, err)
			_, err = pool.Exec(ctx, `INSERT INTO `+tbl("provider_schedules")+` (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, next_billing_at, observed_at, observation_source)
				VALUES ($1, $2, 'ccbill', $3, 'active', '2', $4, $5, 'probe')`,
				mid.UUID(), pspID, ref, nextBill, now)
			require.NoError(t, err)
			return sid
		}

		_ = seedSub("010001", time.Date(2022, 9, 15, 0, 0, 0, 0, time.UTC)) // 2022 zombie
		_ = seedSub("010002", now.Add(-time.Hour))                            // past due
		liveFutureSub := seedSub("010003", now.Add(15*24*time.Hour))          // genuine future paid schedule

		rows, err := database.Gen(ctx).ListDriftActiveSubMissingAccess(ctx, gen.ListDriftActiveSubMissingAccessParams{
			MerchantID: mid.UUID(),
			Now:        now,
			RowLimit:   50,
		})
		require.NoError(t, err)
		require.Len(t, rows, 1, "only future-billed active schedule must trigger access.missing")
		require.Equal(t, liveFutureSub, rows[0].ID)
	})

	t.Run("ccbill_unpriced_probe_and_hot_window_settle_bound_current_period_ends_at", func(t *testing.T) {
		ctx, database, pool, schema, mid := setupMirrorTestDB(t)
		pspID := seedMirrorPSP(t, ctx, pool, schema, mid, "cc-period", "ccbill", "live", "945283")
		tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

		now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		futureProbe := now.Add(18 * 24 * time.Hour)
		futureHot := now.Add(22 * 24 * time.Hour)
		prodID, cust1, cust2 := uuid.New(), uuid.New(), uuid.New()
		subProbe, subHot := uuid.New(), uuid.New()

		_, err := pool.Exec(ctx, `INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`, mid.UUID(), prodID)
		require.NoError(t, err)
		for _, cid := range []uuid.UUID{cust1, cust2} {
			_, err = pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid)
			require.NoError(t, err)
		}
		// Unpriced active CCBill sub to be probed.
		_, err = pool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', false, '077001', 'active', true)`,
			mid.UUID(), subProbe, cust1, prodID, pspID)
		require.NoError(t, err)
		// Unpriced active CCBill sub already probed with future provider_schedules.next_billing_at, settled in hot window.
		_, err = pool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', false, '077002', 'active', $6, $6, true)`,
			mid.UUID(), subHot, cust2, prodID, pspID, now.Add(-time.Hour))
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO `+tbl("provider_schedules")+` (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, next_billing_at, observed_at, observation_source)
			VALUES ($1, $2, 'ccbill', '077002', 'active', '2', $3, $4, 'probe')`,
			mid.UUID(), pspID, futureHot, now.Add(-time.Hour))
		require.NoError(t, err)

		v := &Verifier{
			DB:    database,
			Clock: clockwork.NewFakeClockAt(now),
			Log:   slog.New(slog.DiscardHandler),
			Builder: MerchantFetcherBuilder{
				Rails: rails.DefaultStatic(),
			},
		}
		v.init()
		mctx := merchant.WithID(ctx, mid)

		// 1. Live probe bounds subProbe's current_period_ends_at even while price_id IS NULL.
		reader := probePSPReader{
			provider: ProviderCCBill,
			psp:      pspID,
			prober: &seqProber{fn: func(_ int, subj ProbeSubject) (*RemoteSnapshot, error) {
				return &RemoteSnapshot{
					Provider:  ProviderCCBill,
					FetchedAt: now,
					Subscriptions: []RemoteSubscription{{
						RailSubscriptionID: subj.RailSubscriptionID,
						Status:             SubscriptionStatusActive,
						RawStatus:          "2",
						NextBillingAt:      &futureProbe,
					}},
				}, nil
			}},
		}
		_, err = v.readBatch(mctx, v.lifecycle(), reader, ProviderCCBill, pspID, []gen.ListDuePSPReadsRow{{SubscriptionID: subProbe, Imported: true, Preparatory: true}}, now, readFull)
		require.NoError(t, err)

		// 2. settleHotWindowSubscriptions bounds subHot from provider_schedules.next_billing_at.
		settledCount, _, err := v.settleHotWindowSubscriptions(mctx, mid, pspID, now)
		require.NoError(t, err)
		require.Equal(t, 1, settledCount)

		for _, tc := range []struct {
			id      uuid.UUID
			wantEnd time.Time
		}{{subProbe, futureProbe}, {subHot, futureHot}} {
			got, err := database.Gen(ctx).GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: tc.id})
			require.NoError(t, err)
			require.Nil(t, got.PriceID, "must not fabricate a price_id")
			require.NotNil(t, got.CurrentPeriodEndsAt)
			require.True(t, got.CurrentPeriodEndsAt.UTC().Equal(tc.wantEnd), "expected period end %s, got %s", tc.wantEnd, got.CurrentPeriodEndsAt.UTC())
		}
	})
}
