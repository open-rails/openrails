//go:build integration

package handlers

import (
	"context"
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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestLiveProviderReadProgressExcludesHistoricalEndedRows(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "handlers_reads_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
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
	pspCCBill := uuid.New()
	pspMobius := uuid.New()
	impID := uuid.New()
	now := time.Now().UTC()

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "reads-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspCCBill, MerchantID: mid.UUID(), Key: "ccbill", Rail: "ccbill", Environment: "test", AccountID: "900001",
		})
		require.NoError(t, err)
		_, err = q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspMobius, MerchantID: mid.UUID(), Key: "mobius", Rail: "nmi", Environment: "test", AccountID: "gw-mobius",
		})
		require.NoError(t, err)

		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.imports (merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked)
			 VALUES ($1, $2, 'book', 'landed', now() - interval '1 day', 0, 0, 0, 0)`,
			mid.UUID(), impID)
		require.NoError(t, err)

		type subSpec struct {
			psp        uuid.UUID
			rail       string
			policy     string
			status     string
			deleted    bool
			ref        *string
			impState   string
			impAge     string
			queuedWith []string
		}
		ref := func(s string) *string { return &s }
		specs := []subSpec{
			// CCBill: 2 active read (1 recent, 1 old), 1 active awaiting_read (queued),
			// 1 past_due awaiting_read (queued), 3 historical ended awaiting_read (NOT queued),
			// 1 soft-deleted active awaiting_read -> live counts: done=2, done_recently=1, waiting=2, queued=2.
			{pspCCBill, "ccbill", "provider", "active", false, ref("cc-read-rec"), "read", "15 minutes", nil},
			{pspCCBill, "ccbill", "provider", "active", false, ref("cc-read-old"), "read", "3 hours", nil},
			{pspCCBill, "ccbill", "provider", "active", false, ref("cc-wait-1"), "awaiting_read", "10 minutes", []string{"import"}},
			{pspCCBill, "ccbill", "provider", "past_due", false, ref("cc-wait-2"), "awaiting_read", "10 minutes", []string{"import"}},
			{pspCCBill, "ccbill", "provider", "ended", false, ref("cc-hist-1"), "awaiting_read", "10 minutes", nil},
			{pspCCBill, "ccbill", "provider", "ended", false, ref("cc-hist-2"), "awaiting_read", "10 minutes", nil},
			{pspCCBill, "ccbill", "provider", "ended", false, ref("cc-hist-3"), "read", "5 minutes", nil},
			{pspCCBill, "ccbill", "provider", "active", true, ref("cc-del"), "awaiting_read", "10 minutes", []string{"import"}},

			// Mobius: 1 active read (recent), 2 active awaiting_read (queued),
			// 3 historical ended awaiting_read/awaiting_schedule queued with {import}/{resolve_schedule} (bulk psp_history),
			// 1 historical ended explicitly requested by operator ({requested}) ->
			// live counts: done=1, done_recently=1, waiting=2, queued=3 (2 live + 1 requested).
			{pspMobius, "nmi", "nmi_schedule", "active", false, ref("mob-read-1"), "read", "10 minutes", nil},
			{pspMobius, "nmi", "nmi_schedule", "active", false, ref("mob-wait-1"), "awaiting_read", "10 minutes", []string{"import"}},
			{pspMobius, "nmi", "nmi_schedule", "active", false, ref("mob-wait-2"), "awaiting_schedule", "10 minutes", []string{"resolve_schedule"}},
			{pspMobius, "nmi", "nmi_schedule", "ended", false, ref("mob-hist-1"), "awaiting_read", "10 minutes", []string{"import"}},
			{pspMobius, "nmi", "nmi_schedule", "ended", false, nil, "awaiting_schedule", "10 minutes", []string{"resolve_schedule"}},
			{pspMobius, "nmi", "nmi_schedule", "ended", false, ref("mob-hist-3"), "read", "5 minutes", []string{"import"}},
			{pspMobius, "nmi", "nmi_schedule", "ended", false, ref("mob-req-1"), "landed", "10 minutes", []string{"requested"}},
		}

		for i, s := range specs {
			subID := uuid.New()
			var endedAt, deletedAt, periodEndsAt *time.Time
			var cancelType *string
			if s.status == "ended" {
				t0 := now.Add(-30 * 24 * time.Hour)
				endedAt = &t0
				ct := "user"
				cancelType = &ct
			}
			if s.status == "past_due" {
				t0 := now.Add(-24 * time.Hour)
				periodEndsAt = &t0
			}
			if s.deleted {
				t0 := now.Add(-time.Hour)
				deletedAt = &t0
			}
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, product_id, status, cancel_type, current_period_ends_at, ended_at, deleted_at, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, false, $11, $12, $13)`,
				mid.UUID(), subID, prodID, s.status, cancelType, periodEndsAt, endedAt, deletedAt, s.rail, s.policy, s.ref, custID, s.psp)
			require.NoError(t, err)

			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.import_records (merchant_id, import_id, kind, source_id, psp_id, customer_id, object_id, state, updated_at)
				 VALUES ($1, $2, 'subscription', $3, $4, $5, $6, $7, now() - $8::interval)`,
				mid.UUID(), impID, fmt.Sprintf("src-%d", i), s.psp, custID, subID, s.impState, s.impAge)
			require.NoError(t, err)

			if len(s.queuedWith) > 0 {
				_, err = tx.Exec(ctx,
					`INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
					 VALUES ($1, $2, $3, $4, now())`,
					mid.UUID(), subID, s.psp, s.queuedWith)
				require.NoError(t, err)
			}
		}

		progressRows, err := q.LiveProviderReadProgress(ctx, gen.LiveProviderReadProgressParams{
			MerchantID: mid.UUID(),
			PspIds:     []uuid.UUID{pspCCBill, pspMobius},
		})
		require.NoError(t, err)
		byPSP := map[uuid.UUID]gen.LiveProviderReadProgressRow{}
		for _, r := range progressRows {
			byPSP[r.PspID] = r
		}
		require.Equal(t, gen.LiveProviderReadProgressRow{
			PspID:        pspCCBill,
			Waiting:      2,
			Done:         2,
			DoneRecently: 1,
			Queued:       2,
		}, byPSP[pspCCBill], "CCBill must count only live/active subscriptions, never historical ended rows")
		require.Equal(t, gen.LiveProviderReadProgressRow{
			PspID:        pspMobius,
			Waiting:      2,
			Done:         1,
			DoneRecently: 1,
			Queued:       3,
		}, byPSP[pspMobius], "Mobius must exclude historical ended {import}/{resolve_schedule} rows while keeping live + requested reads")

		connRows, err := q.ListPSPConnections(ctx, gen.ListPSPConnectionsParams{
			MerchantID:  mid.UUID(),
			ErrorsSince: now.Add(-24 * time.Hour),
		})
		require.NoError(t, err)
		queuedByPSP := map[uuid.UUID]int64{}
		for _, r := range connRows {
			queuedByPSP[r.PspID] = r.QueuedReads
		}
		require.Equal(t, int64(2), queuedByPSP[pspCCBill], "ListPSPConnections queued_reads must align with LiveProviderReadProgress")
		require.Equal(t, int64(3), queuedByPSP[pspMobius], "ListPSPConnections queued_reads must align with LiveProviderReadProgress")
		return nil
	})
	require.NoError(t, err)
}
