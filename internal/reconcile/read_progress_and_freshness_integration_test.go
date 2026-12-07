//go:build integration

package reconcile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func testReconcilePostgres(t *testing.T, prefix string) (*db.DB, string) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	return database, schema
}

func TestProviderReadProgressSinglePassParity(t *testing.T) {
	database, schema := testReconcilePostgres(t, "reconcile_prog")
	ctx := t.Context()

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	prodID := uuid.New()
	pspA := uuid.New()
	pspB := uuid.New()
	pspEmpty := uuid.New()
	import1 := uuid.New()
	import2 := uuid.New()

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "prog-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		for _, spec := range []struct {
			id  uuid.UUID
			key string
			acc string
		}{
			{pspA, "nmi-a", "gw-a"},
			{pspB, "nmi-b", "gw-b"},
			{pspEmpty, "nmi-empty", "gw-empty"},
		} {
			_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
				ID: spec.id, MerchantID: mid.UUID(), Key: spec.key, Rail: "nmi", Environment: "test", AccountID: spec.acc,
			})
			require.NoError(t, err)
		}

		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)

		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.imports (merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked)
			 VALUES ($1, $2, 'book', 'landed', now() - interval '1 day', 0, 0, 0, 0)`,
			mid.UUID(), import1)
		require.NoError(t, err)
		import2 = import1

		objA1, objA2, objA3, objA4, objA5 := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
		objB1, objB2 := uuid.New(), uuid.New()
		objExcluded := uuid.New()

		type rec struct {
			impID    uuid.UUID
			pspID    uuid.UUID
			kind     string
			sourceID string
			objID    *uuid.UUID
			custID   *uuid.UUID
			state    string
			reason   *string
			age      string
		}
		reasonText := "unmapped plan"
		records := []rec{
			// pspA waiting: objA1 (duplicated across awaiting_schedule and awaiting_read -> 1 distinct), objA2 (awaiting_read) => 2 waiting
			{import1, pspA, "subscription", "a1-sched", &objA1, &custID, "awaiting_schedule", nil, "30 minutes"},
			{import2, pspA, "subscription", "a1-read", &objA1, &custID, "awaiting_read", nil, "20 minutes"},
			{import1, pspA, "subscription", "a2-wait", &objA2, &custID, "awaiting_read", nil, "10 minutes"},
			// pspA done: objA3 (read recent + read old -> 1 done, 1 done_recently), objA4 (unresolved old -> 1 done, 0 recent), objA5 (unresolved recent -> 1 done, 1 recent) => 3 done, 2 recent
			{import1, pspA, "subscription", "a3-recent", &objA3, &custID, "read", nil, "15 minutes"},
			{import2, pspA, "subscription", "a3-old", &objA3, &custID, "read", nil, "3 hours"},
			{import1, pspA, "subscription", "a4-old-unres", &objA4, &custID, "unresolved", &reasonText, "2 hours"},
			{import1, pspA, "subscription", "a5-rec-unres", &objA5, &custID, "unresolved", &reasonText, "5 minutes"},
			// pspA excluded rows (different kind or non-progress state)
			{import1, pspA, "transaction", "a-txn", &objExcluded, &custID, "landed", nil, "5 minutes"},
			{import1, pspA, "subscription", "a-landed", &objExcluded, &custID, "landed", nil, "5 minutes"},
			{import1, pspA, "grant", "a-ended", &objExcluded, &custID, "ended", nil, "5 minutes"},
			{import1, pspA, "subscription", "a-blocked", nil, &custID, "blocked", &reasonText, "5 minutes"},
			// pspB: objB1 appears as both awaiting_read AND read (old) => 1 waiting, 1 done, 0 recent; objB2 read recent => +1 done, +1 recent => total 1 waiting, 2 done, 1 recent
			{import1, pspB, "subscription", "b1-wait", &objB1, &custID, "awaiting_read", nil, "10 minutes"},
			{import2, pspB, "subscription", "b1-done-old", &objB1, &custID, "read", nil, "4 hours"},
			{import1, pspB, "subscription", "b2-done-rec", &objB2, &custID, "read", nil, "10 minutes"},
		}
		for _, r := range records {
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.import_records (merchant_id, import_id, kind, source_id, psp_id, customer_id, object_id, state, reason, updated_at)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now() - $10::interval)`,
				mid.UUID(), r.impID, r.kind, r.sourceID, r.pspID, r.custID, r.objID, r.state, r.reason, r.age)
			require.NoError(t, err)
		}

		// Queue psp_reads for pspA (2 non-unverified-only, 1 unverified-only) and pspB (1 unverified-only).
		for _, subSpec := range []struct {
			id      uuid.UUID
			psp     uuid.UUID
			ref     string
			reasons []string
		}{
			{uuid.New(), pspA, "sub_a_imp", []string{"import"}},
			{uuid.New(), pspA, "sub_a_both", []string{"import", "unverified"}},
			{uuid.New(), pspA, "sub_a_ver", []string{"unverified"}},
			{uuid.New(), pspB, "sub_b_ver", []string{"unverified"}},
		} {
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
				 VALUES ($1, $2, $3, 'active', 'nmi', 'nmi_schedule', true, $4, $5, $6)`,
				mid.UUID(), subSpec.id, prodID, subSpec.ref, custID, subSpec.psp)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
				 VALUES ($1, $2, $3, $4, now())`,
				mid.UUID(), subSpec.id, subSpec.psp, subSpec.reasons)
			require.NoError(t, err)
		}

		pspIDs := []uuid.UUID{pspA, pspB, pspEmpty}
		got, err := q.ProviderReadProgress(ctx, gen.ProviderReadProgressParams{MerchantID: mid.UUID(), PspIds: pspIDs})
		require.NoError(t, err)
		require.Len(t, got, 3)

		// Compare directly against the original 3-correlated-subquery SQL to verify 100% parity.
		refRows, err := tx.Query(ctx, `
			SELECT p.id AS psp_id,
			    (SELECT count(DISTINCT r.object_id) FROM `+schema+`.import_records r WHERE r.merchant_id = p.merchant_id AND r.psp_id = p.id
			        AND r.kind = 'subscription' AND r.state IN ('awaiting_schedule', 'awaiting_read'))::bigint AS waiting,
			    (SELECT count(DISTINCT r.object_id) FROM `+schema+`.import_records r WHERE r.merchant_id = p.merchant_id AND r.psp_id = p.id
			        AND r.kind = 'subscription' AND r.state IN ('read', 'unresolved'))::bigint AS done,
			    (SELECT count(DISTINCT r.object_id) FROM `+schema+`.import_records r WHERE r.merchant_id = p.merchant_id AND r.psp_id = p.id
			        AND r.kind = 'subscription' AND r.state IN ('read', 'unresolved') AND r.updated_at >= now() - interval '1 hour')::bigint AS done_recently,
			    (SELECT count(*) FROM `+schema+`.psp_reads q WHERE q.merchant_id = p.merchant_id AND q.psp_id = p.id
			        AND q.reasons <> '{unverified}')::bigint AS queued
			FROM `+schema+`.psps p
			WHERE p.merchant_id = $1 AND p.id = ANY($2::uuid[])
			ORDER BY p.id`, mid.UUID(), pspIDs)
		require.NoError(t, err)
		defer refRows.Close()
		var wantRef []gen.ProviderReadProgressRow
		for refRows.Next() {
			var row gen.ProviderReadProgressRow
			require.NoError(t, refRows.Scan(&row.PspID, &row.Waiting, &row.Done, &row.DoneRecently, &row.Queued))
			wantRef = append(wantRef, row)
		}
		require.NoError(t, refRows.Err())
		require.Equal(t, wantRef, got, "single-pass CTE must match 3-subquery baseline identically")

		byPSP := map[uuid.UUID]gen.ProviderReadProgressRow{}
		for _, row := range got {
			byPSP[row.PspID] = row
		}
		require.Equal(t, gen.ProviderReadProgressRow{PspID: pspA, Waiting: 2, Done: 3, DoneRecently: 2, Queued: 2}, byPSP[pspA])
		require.Equal(t, gen.ProviderReadProgressRow{PspID: pspB, Waiting: 1, Done: 2, DoneRecently: 1, Queued: 0}, byPSP[pspB])
		require.Equal(t, gen.ProviderReadProgressRow{PspID: pspEmpty, Waiting: 0, Done: 0, DoneRecently: 0, Queued: 0}, byPSP[pspEmpty])
		return nil
	})
	require.NoError(t, err)
}

type fakeFullPSPReader struct {
	fn func(subs []*models.Subscription) map[uuid.UUID]*PSPRead
}

func (f fakeFullPSPReader) Batch() int { return 50 }
func (f fakeFullPSPReader) Read(_ context.Context, subs []*models.Subscription, _ time.Time) map[uuid.UUID]*PSPRead {
	return f.fn(subs)
}
func (f fakeFullPSPReader) Verify(context.Context, []*models.Subscription, time.Time) (map[uuid.UUID]*PSPRead, error) {
	return nil, errors.New("unexpected Verify call")
}
func (f fakeFullPSPReader) ChargeSchedules(context.Context, []string) (map[string]string, error) {
	return nil, nil
}

func TestPSPReadsFullModeUpdatesSyncStateWithoutAdvancingCaughtUpAt(t *testing.T) {
	database, schema := testReconcilePostgres(t, "reconcile_sync")
	ctx := t.Context()

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	prodID := uuid.New()
	pspCurrent := uuid.New()
	pspStale := uuid.New()
	pspFailing := uuid.New()
	pspPartialUnread := uuid.New()

	subCurrent := uuid.New()
	subStale := uuid.New()
	subFailing := uuid.New()
	subPartialOK := uuid.New()
	subPartialUnread := uuid.New()

	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	bookAsOf := now.Add(-6 * time.Hour)
	failedAt := now.Add(-2 * time.Hour)

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "sync-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		for _, spec := range []struct {
			id  uuid.UUID
			key string
			acc string
		}{
			{pspCurrent, "stripe-current", "acct_cur"},
			{pspStale, "stripe-stale", "acct_stale"},
			{pspFailing, "stripe-fail", "acct_fail"},
			{pspPartialUnread, "stripe-partial", "acct_partial"},
		} {
			_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
				ID: spec.id, MerchantID: mid.UUID(), Key: spec.key, Rail: "stripe", Environment: "test", AccountID: spec.acc,
			})
			require.NoError(t, err)
		}

		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)

		for _, subSpec := range []struct {
			id  uuid.UUID
			psp uuid.UUID
			ref string
		}{
			{subCurrent, pspCurrent, "sub_cur_1"},
			{subStale, pspStale, "sub_stale_1"},
			{subFailing, pspFailing, "sub_fail_1"},
			{subPartialOK, pspPartialUnread, "sub_partial_ok"},
			{subPartialUnread, pspPartialUnread, "sub_partial_unread"},
		} {
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, cancel_type, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
				 VALUES ($1, $2, $3, 'canceled', 'merchant', 'stripe', 'provider', true, $4, $5, $6)`,
				mid.UUID(), subSpec.id, prodID, subSpec.ref, custID, subSpec.psp)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
				 VALUES ($1, $2, $3, ARRAY['import'], $4)`,
				mid.UUID(), subSpec.id, subSpec.psp, now)
			require.NoError(t, err)
		}

		// Seed stale episode with not_configured failure on pspStale, and unreachable failure on pspFailing.
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, read_at, failing_since, failed_at, failure, stale_since)
			 VALUES ($1, $2, NULL, $3, $3, 'not_configured', $4),
			        ($1, $5, NULL, $3, $3, 'unreachable', $4)`,
			mid.UUID(), pspStale, failedAt, bookAsOf, pspFailing)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	v := &Verifier{DB: database, Clock: clockwork.NewFakeClockAt(now), Log: logger}
	v.init()
	lc := v.lifecycle()

	okReader := fakeFullPSPReader{fn: func(subs []*models.Subscription) map[uuid.UUID]*PSPRead {
		out := make(map[uuid.UUID]*PSPRead, len(subs))
		for _, s := range subs {
			out[s.ID] = &PSPRead{Snapshot: &RemoteSnapshot{Provider: ProviderStripe, FetchedAt: now}}
		}
		return out
	}}
	failReader := fakeFullPSPReader{fn: func(subs []*models.Subscription) map[uuid.UUID]*PSPRead {
		out := make(map[uuid.UUID]*PSPRead, len(subs))
		for _, s := range subs {
			out[s.ID] = &PSPRead{Err: errors.New("provider read error")}
		}
		return out
	}}
	partialUnreadReader := fakeFullPSPReader{fn: func(subs []*models.Subscription) map[uuid.UUID]*PSPRead {
		out := make(map[uuid.UUID]*PSPRead, len(subs))
		for _, s := range subs {
			if s.ID == subPartialOK {
				out[s.ID] = &PSPRead{Snapshot: &RemoteSnapshot{Provider: ProviderStripe, FetchedAt: now}}
			} else {
				out[s.ID] = &PSPRead{Err: fmt.Errorf("%w: gateway timeout", ErrProviderUnread)}
			}
		}
		return out
	}}

	// 1. Non-stale PSP: readFull settling >= 1 row records read_at = now without setting caught_up_at.
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		_, err := v.readBatch(ctx, lc, okReader, ProviderStripe, pspCurrent, []gen.ListDuePSPReadsRow{{SubscriptionID: subCurrent}}, now, readFull)
		return err
	})
	require.NoError(t, err)

	// 2. Stale PSP with failure='not_configured': readFull settling >= 1 row clears failure
	//    (so Connections transitions to catching_up) while preserving stale_since, read_at=NULL, and caught_up_at=NULL.
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		_, err := v.readBatch(ctx, lc, okReader, ProviderStripe, pspStale, []gen.ListDuePSPReadsRow{{SubscriptionID: subStale}}, now, readFull)
		return err
	})
	require.NoError(t, err)

	// 3. Stale PSP where all rows fail in readFull: failure stays intact, no read_at recorded.
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		_, err := v.readBatch(ctx, lc, failReader, ProviderStripe, pspFailing, []gen.ListDuePSPReadsRow{{SubscriptionID: subFailing}}, now, readFull)
		return err
	})
	require.NoError(t, err)

	// 4. Partial readFull batch with ErrProviderUnread: failure is recorded and recordPSPReadProgress is NOT called.
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		_, err := v.readBatch(ctx, lc, partialUnreadReader, ProviderStripe, pspPartialUnread, []gen.ListDuePSPReadsRow{
			{SubscriptionID: subPartialOK},
			{SubscriptionID: subPartialUnread},
		}, now, readFull)
		return err
	})
	require.ErrorIs(t, err, ErrProviderUnread)

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		freshMap, rows, err := PSPFreshness(ctx, database.Gen(ctx), mid.UUID(), nil, now)
		require.NoError(t, err)
		byPSP := map[uuid.UUID]gen.ListPSPFreshnessRow{}
		for _, row := range rows {
			byPSP[row.PspID] = row
		}

		cur := byPSP[pspCurrent]
		require.NotNil(t, cur.ReadAt, "non-stale readFull must record read_at")
		require.True(t, cur.ReadAt.Equal(now))
		require.Nil(t, cur.Failure)
		require.Nil(t, cur.StaleSince)
		require.Nil(t, cur.CaughtUpAt, "readFull must never fabricate transaction caught_up_at")
		require.Nil(t, cur.CatchUp)
		require.True(t, freshMap[pspCurrent].Current)

		st := byPSP[pspStale]
		require.Nil(t, st.Failure, "successful readFull must clear stale not_configured failure")
		require.Nil(t, st.FailingSince)
		require.Nil(t, st.FailedAt)
		require.NotNil(t, st.StaleSince)
		require.True(t, st.StaleSince.Equal(bookAsOf), "stale_since must stay open until CatchUp finishes")
		require.Nil(t, st.ReadAt, "read_at must not advance known_through while stale_since is open")
		require.Nil(t, st.CaughtUpAt, "readFull must not set caught_up_at")
		require.False(t, freshMap[pspStale].Current)
		require.Equal(t, billing.PSPCatchingUp, freshMap[pspStale].Cause)
		require.Nil(t, freshMap[pspStale].KnownThrough)

		fl := byPSP[pspFailing]
		require.NotNil(t, fl.Failure, "all-failed readFull must leave failure recorded")
		require.Equal(t, "unreachable", *fl.Failure)
		require.Nil(t, fl.ReadAt)
		require.Nil(t, fl.CaughtUpAt)

		pu := byPSP[pspPartialUnread]
		require.NotNil(t, pu.Failure, "partial ErrProviderUnread readFull must record failure, never clear it")
		require.Equal(t, "unreachable", *pu.Failure)
		require.NotNil(t, pu.StaleSince)
		require.Nil(t, pu.ReadAt, "partial ErrProviderUnread readFull must not call recordPSPReadProgress")
		require.Nil(t, pu.CaughtUpAt)
		return nil
	})
	require.NoError(t, err)
}
