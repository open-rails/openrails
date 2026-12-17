//go:build integration

package reconcile

import (
	"context"
	"encoding/xml"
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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/retry"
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
		objAAlreadyRead := uuid.New()
		objAEndedUnlinked := uuid.New()
		objAEndedQueued := uuid.New()
		objB1, objB2 := uuid.New(), uuid.New()
		objExcluded := uuid.New()

		// Active subscriptions backing import_records counted by LiveProviderReadProgress.
		for _, spec := range []struct {
			id     uuid.UUID
			psp    uuid.UUID
			ref    string
			readAt bool
		}{
			{objA1, pspA, "live_a1", false},
			{objA2, pspA, "live_a2", false},
			{objA3, pspA, "live_a3", true},
			{objA4, pspA, "live_a4", false},
			{objA5, pspA, "live_a5", false},
			{objAAlreadyRead, pspA, "live_a_already_read", true},
			{objB1, pspB, "live_b1", false},
			{objB2, pspB, "live_b2", true},
		} {
			var readAt *time.Time
			if spec.readAt {
				tNow := time.Now().UTC()
				readAt = &tNow
			}
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id, started_at, provider_read_at)
				 VALUES ($1, $2, $3, 'active', 'nmi', 'nmi_schedule', true, $4, $5, $6, now() - interval '30 days', $7)`,
				mid.UUID(), spec.id, prodID, spec.ref, custID, spec.psp, readAt)
			require.NoError(t, err)
		}

		// Ended subscriptions (both without and with non-requested psp_reads) must be
		// excluded from LiveProviderReadProgress waiting and queued counts.
		for _, spec := range []struct {
			id     uuid.UUID
			queued bool
		}{
			{objAEndedUnlinked, false},
			{objAEndedQueued, true},
		} {
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, end_reason, ended_at, rail, collection_policy, card_subscription, customer_id, psp_id)
				 VALUES ($1, $2, $3, 'ended', 'unknown', now() - interval '30 days', 'nmi', 'nmi_schedule', false, $4, $5)`,
				mid.UUID(), spec.id, prodID, custID, pspA)
			require.NoError(t, err)
			if spec.queued {
				_, err = tx.Exec(ctx,
					`INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
					 VALUES ($1, $2, $3, '{resolve_schedule}', now())`,
					mid.UUID(), spec.id, pspA)
				require.NoError(t, err)
			}
		}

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
			// pspA waiting: objA1 (duplicated across awaiting_schedule and awaiting_read -> 1 distinct), objA2 (awaiting_read) => 2 waiting;
			// objAAlreadyRead (provider_read_at set, no queued psp_reads) and ended rows are excluded.
			{import1, pspA, "subscription", "a1-sched", &objA1, &custID, "awaiting_schedule", nil, "30 minutes"},
			{import2, pspA, "subscription", "a1-read", &objA1, &custID, "awaiting_read", nil, "20 minutes"},
			{import1, pspA, "subscription", "a2-wait", &objA2, &custID, "awaiting_read", nil, "10 minutes"},
			{import1, pspA, "subscription", "a-already-read", &objAAlreadyRead, &custID, "awaiting_read", nil, "10 minutes"},
			{import1, pspA, "subscription", "a-ended-unlinked-sched", &objAEndedUnlinked, &custID, "awaiting_schedule", nil, "10 minutes"},
			{import1, pspA, "subscription", "a-ended-queued-sched", &objAEndedQueued, &custID, "awaiting_schedule", nil, "10 minutes"},
			// pspA done: objA3 (read recent + read old -> 1 done, 1 done_recently); objA4 & objA5 (unresolved -> NOT counted as read!) => 1 done, 1 recent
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
		got, err := q.LiveProviderReadProgress(ctx, gen.LiveProviderReadProgressParams{MerchantID: mid.UUID(), PspIds: pspIDs})
		require.NoError(t, err)
		require.Len(t, got, 3)

		// Compare directly against the correlated-subquery reference SQL to verify 100% parity.
		refRows, err := tx.Query(ctx, `
			SELECT p.id AS psp_id,
			    (SELECT count(DISTINCT r.object_id) FROM `+schema+`.import_records r
			        JOIN `+schema+`.subscriptions s ON s.merchant_id = r.merchant_id AND s.id = r.object_id
			        WHERE r.merchant_id = p.merchant_id AND r.psp_id = p.id
			        AND r.kind = 'subscription' AND r.state IN ('awaiting_schedule', 'awaiting_read')
			        AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due')
			        AND NOT (r.state = 'awaiting_read' AND s.provider_read_at IS NOT NULL AND NOT EXISTS (SELECT 1 FROM `+schema+`.psp_reads pr WHERE pr.merchant_id = r.merchant_id AND pr.subscription_id = r.object_id)))::bigint AS waiting,
			    (SELECT count(DISTINCT r.object_id) FROM `+schema+`.import_records r
			        JOIN `+schema+`.subscriptions s ON s.merchant_id = r.merchant_id AND s.id = r.object_id
			        WHERE r.merchant_id = p.merchant_id AND r.psp_id = p.id
			        AND r.kind = 'subscription' AND r.state = 'read'
			        AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due'))::bigint AS done,
			    (SELECT count(DISTINCT r.object_id) FROM `+schema+`.import_records r
			        JOIN `+schema+`.subscriptions s ON s.merchant_id = r.merchant_id AND s.id = r.object_id
			        WHERE r.merchant_id = p.merchant_id AND r.psp_id = p.id
			        AND r.kind = 'subscription' AND r.state = 'read' AND r.updated_at >= now() - interval '1 hour'
			        AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due'))::bigint AS done_recently,
			    (SELECT count(*) FROM `+schema+`.psp_reads q
			        JOIN `+schema+`.subscriptions s ON s.merchant_id = q.merchant_id AND s.id = q.subscription_id
			        WHERE q.merchant_id = p.merchant_id AND q.psp_id = p.id
			        AND s.deleted_at IS NULL AND (s.status IN ('active', 'past_due') OR 'requested' = ANY(q.reasons)))::bigint AS queued
			FROM `+schema+`.psps p
			WHERE p.merchant_id = $1 AND p.id = ANY($2::uuid[])
			ORDER BY p.id`, mid.UUID(), pspIDs)
		require.NoError(t, err)
		defer refRows.Close()
		var wantRef []gen.LiveProviderReadProgressRow
		for refRows.Next() {
			var row gen.LiveProviderReadProgressRow
			require.NoError(t, refRows.Scan(&row.PspID, &row.Waiting, &row.Done, &row.DoneRecently, &row.Queued))
			wantRef = append(wantRef, row)
		}
		require.NoError(t, refRows.Err())
		require.Equal(t, wantRef, got, "single-pass CTE must match reference baseline identically")

		byPSP := map[uuid.UUID]gen.LiveProviderReadProgressRow{}
		for _, row := range got {
			byPSP[row.PspID] = row
		}
		require.Equal(t, gen.LiveProviderReadProgressRow{PspID: pspA, Waiting: 2, Done: 1, DoneRecently: 1, Queued: 3}, byPSP[pspA])
		require.Equal(t, gen.LiveProviderReadProgressRow{PspID: pspB, Waiting: 1, Done: 2, DoneRecently: 1, Queued: 1}, byPSP[pspB])
		require.Equal(t, gen.LiveProviderReadProgressRow{PspID: pspEmpty, Waiting: 0, Done: 0, DoneRecently: 0, Queued: 0}, byPSP[pspEmpty])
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
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, end_reason, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
				 VALUES ($1, $2, $3, 'ended', 'merchant', 'stripe', 'provider', true, $4, $5, $6)`,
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

func TestPSPReadsAbandonsPermanentAndExhaustedRowsWithDedupedIncident(t *testing.T) {
	database, schema := testReconcilePostgres(t, "reconcile_abandon")
	ctx := t.Context()

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	prodID := uuid.New()
	pspID := uuid.New()
	subPermanent := uuid.New()
	subExhausted := uuid.New()
	subTransient := uuid.New()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "aband-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "acct-main",
		})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)

		for _, s := range []struct {
			id       uuid.UUID
			status   string
			ref      string
			reasons  []string
			attempts int32
		}{
			{subPermanent, "active", "sched-perm", []string{"import"}, 0},
			{subExhausted, "active", "sched-exh", []string{"import", "unverified"}, maxPSPReadAttempts - 1},
			{subTransient, "active", "sched-trans", []string{"import"}, 15},
		} {
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
				 VALUES ($1, $2, $3, $4, 'nmi', 'nmi_schedule', true, $5, $6, $7)`,
				mid.UUID(), s.id, prodID, s.status, s.ref, custID, pspID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at, attempts)
				 VALUES ($1, $2, $3, $4, $5, $6)`,
				mid.UUID(), s.id, pspID, s.reasons, now, s.attempts)
			require.NoError(t, err)
		}
		return nil
	})
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	v := &Verifier{DB: database, Clock: clockwork.NewFakeClockAt(now), Log: logger}
	v.init()
	lc := v.lifecycle()

	reader := fakeFullPSPReader{fn: func(subs []*models.Subscription) map[uuid.UUID]*PSPRead {
		out := make(map[uuid.UUID]*PSPRead, len(subs))
		for _, s := range subs {
			switch s.ID {
			case subPermanent:
				out[s.ID] = &PSPRead{Err: fmt.Errorf("nmi transaction search: %w", &xml.SyntaxError{Msg: "unexpected EOF", Line: 4})}
			case subExhausted:
				out[s.ID] = &PSPRead{Err: errors.New("unclassified deterministic read failure")}
			case subTransient:
				out[s.ID] = &PSPRead{Err: fmt.Errorf("503: %w", retry.ErrUnavailable)}
			}
		}
		return out
	}}

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		due, err := database.Gen(ctx).ListDuePSPReads(ctx, gen.ListDuePSPReadsParams{
			MerchantID: mid.UUID(), PspID: pspID, Now: now, RowLimit: 10,
		})
		require.NoError(t, err)
		require.Len(t, due, 3)

		_, err = v.readBatch(ctx, lc, reader, ProviderNMI, pspID, due, now, readFull)
		require.NoError(t, err)

		// Only subTransient remains in billing.psp_reads (with incremented attempts).
		var remaining []uuid.UUID
		var transAttempts int32
		rows, err := database.DataPool().Query(ctx, `SELECT subscription_id, attempts FROM `+schema+`.psp_reads WHERE merchant_id = $1`, mid.UUID())
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			var att int32
			require.NoError(t, rows.Scan(&id, &att))
			remaining = append(remaining, id)
			if id == subTransient {
				transAttempts = att
			}
		}
		require.NoError(t, rows.Err())
		require.Equal(t, []uuid.UUID{subTransient}, remaining, "permanent and exhausted rows (even unverified) must be cleared from psp_reads; transient stays")
		require.Equal(t, int32(16), transAttempts, "transient errors must never be capped")

		// Abandoned subscriptions keep their original status (never falsely ended).
		var permStatus, exhStatus string
		var exhReadAt *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT status FROM `+schema+`.subscriptions WHERE id = $1`, subPermanent).Scan(&permStatus))
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT status, provider_read_at FROM `+schema+`.subscriptions WHERE id = $1`, subExhausted).Scan(&exhStatus, &exhReadAt))
		require.Equal(t, "active", permStatus)
		require.Equal(t, "active", exhStatus)
		require.Nil(t, exhReadAt)

		// One deduped provider.unapplied incident opened on the PSP with two items,
		// promoted to high severity because live subscriptions were removed from automatic retry.
		var incidentCount, itemCount int
		var incidentSeverity string
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*), COALESCE(max(severity), '') FROM `+schema+`.incidents WHERE merchant_id = $1 AND psp_id = $2 AND type = $3 AND subject = $4 AND state = 'open'`,
			mid.UUID(), pspID, incidents.ProviderUnapplied, pspReadUnreadableSubject).Scan(&incidentCount, &incidentSeverity))
		require.Equal(t, 1, incidentCount)
		require.Equal(t, string(incidents.High), incidentSeverity, "abandoning live subscriptions from psp_reads must raise high severity")
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.incident_items WHERE merchant_id = $1 AND type = $2 AND cleared_at IS NULL`,
			mid.UUID(), incidents.ProviderUnapplied).Scan(&itemCount))
		require.Equal(t, 2, itemCount)
		return nil
	})
	require.NoError(t, err)
}

func TestListDuePSPReadsDrainsLiveThenNewestEndedCanceled(t *testing.T) {
	database, schema := testReconcilePostgres(t, "reconcile_order")
	ctx := t.Context()

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	prodID := uuid.New()
	pspID := uuid.New()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "order-"+uuid.NewString()[:8])
	require.NoError(t, err)

	// Deterministic UUIDs for undated canceled tie-breaker check.
	subLiveUnverifiedFresh := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	subLiveOlderDue := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	subLiveNewerDue := uuid.MustParse("00000000-0000-0000-0000-000000000003")
	subCanceled2026Ended := uuid.MustParse("00000000-0000-0000-0000-000000000004")
	subCanceled2026CanceledOnly := uuid.MustParse("00000000-0000-0000-0000-000000000005")
	subCanceled2021 := uuid.MustParse("00000000-0000-0000-0000-000000000006")
	subCanceledUndatedLow := uuid.MustParse("00000000-0000-0000-0000-000000000007")
	subCanceledUndatedHigh := uuid.MustParse("00000000-0000-0000-0000-000000000008")

	t2026Dec := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	t2026Jun := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	t2021Mar := time.Date(2021, 3, 15, 0, 0, 0, 0, time.UTC)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-order", Rail: "nmi", Environment: "test", AccountID: "acct-order",
		})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)

		type rowSpec struct {
			id         uuid.UUID
			status     string
			endReason  *string
			endedAt    *time.Time
			canceledAt *time.Time
			reasons    []string
			dueAt      time.Time
		}
		merchantCancel := "merchant"
		specs := []rowSpec{
			// Insert in scrambled order to ensure SQL ORDER BY drives output.
			{subCanceledUndatedLow, "ended", &merchantCancel, nil, nil, []string{"import"}, now.Add(-10 * time.Minute)},
			{subCanceled2021, "ended", &merchantCancel, &t2021Mar, nil, []string{"import"}, now.Add(-20 * time.Minute)},
			{subLiveNewerDue, "active", nil, nil, nil, []string{"import"}, now.Add(-5 * time.Minute)},
			{subCanceled2026CanceledOnly, "ended", &merchantCancel, nil, &t2026Jun, []string{"import"}, now.Add(-1 * time.Minute)},
			{subCanceledUndatedHigh, "ended", &merchantCancel, nil, nil, []string{"import"}, now.Add(-10 * time.Minute)},
			{subLiveOlderDue, "active", nil, nil, nil, []string{"import"}, now.Add(-15 * time.Minute)},
			{subCanceled2026Ended, "ended", &merchantCancel, &t2026Dec, &t2021Mar, []string{"import"}, now.Add(-1 * time.Minute)},
			{subLiveUnverifiedFresh, "active", nil, nil, nil, []string{"unverified"}, now.Add(-1 * time.Minute)},
		}
		for i, s := range specs {
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, end_reason, ended_at, canceled_at, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, $8, $9, $10)`,
				mid.UUID(), s.id, prodID, s.status, s.endReason, s.endedAt, s.canceledAt, fmt.Sprintf("sched-%d", i), custID, pspID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
				 VALUES ($1, $2, $3, $4, $5)`,
				mid.UUID(), s.id, pspID, s.reasons, s.dueAt)
			require.NoError(t, err)
		}

		due, err := q.ListDuePSPReads(ctx, gen.ListDuePSPReadsParams{
			MerchantID: mid.UUID(), PspID: pspID, Now: now, RowLimit: 20,
		})
		require.NoError(t, err)
		got := make([]uuid.UUID, len(due))
		for i, r := range due {
			got[i] = r.SubscriptionID
		}
		want := []uuid.UUID{
			subLiveUnverifiedFresh,
			subLiveOlderDue,
			subLiveNewerDue,
			subCanceled2026Ended,
			subCanceled2026CanceledOnly,
			subCanceled2021,
			subCanceledUndatedHigh,
			subCanceledUndatedLow,
		}
		require.Equal(t, want, got)
		return nil
	})
	require.NoError(t, err)
}

func TestPSPFreshnessMarksUnreadAwaitingReadImportsCatchingUp(t *testing.T) {
	database, schema := testReconcilePostgres(t, "reconcile_unread_fresh")
	ctx := t.Context()

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	prodID := uuid.New()
	pspID := uuid.New()
	impID := uuid.New()
	subID := uuid.New()
	subEndedID := uuid.New()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	lastPull := now.Add(-30 * time.Minute)
	endedAt := now.Add(-30 * 24 * time.Hour)

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "unread-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "ccbill-main", Rail: "ccbill", Environment: "test", AccountID: "900001",
		})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
			 VALUES ($1, $2, $3, 'active', 'ccbill', 'provider', false, 'cc-sub-1', $4, $5)`,
			mid.UUID(), subID, prodID, custID, pspID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, end_reason, started_at, ended_at, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
			 VALUES ($1, $2, $3, 'ended', 'user', $6, $7, 'ccbill', 'provider', false, 'cc-sub-ended', $4, $5)`,
			mid.UUID(), subEndedID, prodID, custID, pspID, endedAt.Add(-30*24*time.Hour), endedAt)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, last_pull_at) VALUES ($1, $2, $3)`,
			mid.UUID(), pspID, lastPull)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.imports (merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked)
			 VALUES ($1, $2, 'book', 'landed', $3, 0, 0, 0, 0)`,
			mid.UUID(), impID, lastPull)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.import_records (merchant_id, import_id, psp_id, kind, source_id, object_id, customer_id, state)
			 VALUES ($1, $2, $3, 'subscription', 'cc-sub-1', $4, $5, 'awaiting_read'),
			        ($1, $2, $3, 'subscription', 'cc-sub-ended', $6, $5, 'awaiting_read')`,
			mid.UUID(), impID, pspID, subID, custID, subEndedID)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		fresh, _, err := PSPFreshness(ctx, database.Gen(ctx), mid.UUID(), &pspID, now)
		require.NoError(t, err)
		f := fresh[pspID]
		require.False(t, f.Current, "PSP with live awaiting_read import records must not report Current=true")
		require.Equal(t, billing.PSPCatchingUp, f.Cause)
		require.Equal(t, billing.PSPSeverityInfo, f.Severity)
		require.Equal(t, billing.KnownThroughRead, f.Source)
		require.NotNil(t, f.KnownThrough)
		require.True(t, f.KnownThrough.Equal(lastPull))
		return nil
	})
	require.NoError(t, err)

	// Mark ONLY the live subscription read; leave the historical ended row in awaiting_read.
	_, err = database.DataPool().Exec(ctx,
		`UPDATE `+schema+`.import_records SET state = 'read', updated_at = $2 WHERE merchant_id = $1 AND import_id = $3 AND object_id = $4`,
		mid.UUID(), now, impID, subID)
	require.NoError(t, err)

	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		fresh, _, err := PSPFreshness(ctx, database.Gen(ctx), mid.UUID(), &pspID, now)
		require.NoError(t, err)
		f := fresh[pspID]
		require.True(t, f.Current, "PSP must become Current=true once live awaiting_read import records settle, even when historical ended rows remain awaiting_read")
		require.Empty(t, f.Cause)
		require.Equal(t, billing.KnownThroughNow, f.Source)
		return nil
	})
	require.NoError(t, err)
}
