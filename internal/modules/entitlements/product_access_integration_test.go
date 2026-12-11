//go:build integration

package entitlements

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
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestListProductAccessPage_ActiveFirstPagination(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "pa_page_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	custID := uuid.New()
	prodID := uuid.New()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "pa-"+uuid.NewString()[:8])
	require.NoError(t, err)

	// Deterministic strictly increasing UUIDs so expired/revoked rows have NEWER
	// (greater) IDs than active/scheduled rows, reproducing the bug where ORDER BY id DESC
	// pushed active grants onto Page 2+.
	mkID := func(n byte) uuid.UUID {
		return uuid.UUID{0x01, 0x9d, 0x00, 0x00, 0x00, 0x00, 0x70, 0x00, 0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, n}
	}
	idActiveOld := mkID(1)    // active (indefinite), oldest ID
	idActiveNew := mkID(2)    // active (bounded), newer ID
	idSchedOld := mkID(3)     // scheduled
	idSchedNew := mkID(4)     // scheduled
	idExpired1 := mkID(5)     // expired, newer ID than active & scheduled
	idExpired2 := mkID(6)     // expired
	idRevoked1 := mkID(7)     // revoked, even newer ID
	idExpired3 := mkID(8)     // expired, newest ID overall
	idDeleted := mkID(9)      // soft-deleted, must never appear

	tPtr := func(ts time.Time) *time.Time { return &ts }
	sPtr := func(s string) *string { return &s }

	type grantRow struct {
		id         uuid.UUID
		sourceID   string
		startsAt   time.Time
		endsAt     *time.Time
		revokedAt  *time.Time
		revokeWhy  *string
		deletedAt  *time.Time
	}
	rowsToSeed := []grantRow{
		{id: idActiveOld, sourceID: "grant-active-old", startsAt: now.Add(-48 * time.Hour), endsAt: nil},
		{id: idActiveNew, sourceID: "grant-active-new", startsAt: now.Add(-24 * time.Hour), endsAt: tPtr(now.Add(24 * time.Hour))},
		{id: idSchedOld, sourceID: "grant-sched-old", startsAt: now.Add(24 * time.Hour), endsAt: tPtr(now.Add(72 * time.Hour))},
		{id: idSchedNew, sourceID: "grant-sched-new", startsAt: now.Add(48 * time.Hour), endsAt: nil},
		{id: idExpired1, sourceID: "grant-exp-1", startsAt: now.Add(-96 * time.Hour), endsAt: tPtr(now.Add(-48 * time.Hour))},
		{id: idExpired2, sourceID: "grant-exp-2", startsAt: now.Add(-72 * time.Hour), endsAt: tPtr(now)},
		{id: idRevoked1, sourceID: "grant-rev-1", startsAt: now.Add(-24 * time.Hour), endsAt: tPtr(now.Add(48 * time.Hour)), revokedAt: tPtr(now.Add(-1 * time.Hour)), revokeWhy: sPtr("admin")},
		{id: idExpired3, sourceID: "grant-exp-3", startsAt: now.Add(-120 * time.Hour), endsAt: tPtr(now.Add(-96 * time.Hour))},
		{id: idDeleted, sourceID: "grant-del", startsAt: now.Add(-24 * time.Hour), endsAt: tPtr(now.Add(24 * time.Hour)), deletedAt: tPtr(now.Add(-1 * time.Hour))},
	}

	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived)
			VALUES ($1, $2, 'prod-1', 'Pro', 'core', 1, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		for _, r := range rowsToSeed {
			_, err := tx.Exec(ctx, `INSERT INTO billing.product_access (
				id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at, revoked_at, revoke_reason, deleted_at, actor, grant_reason
			) VALUES ($1, $2, $3, $4, 'grant', $5, $6, $7, $8, $9, $10, 'op', 'comp')`,
				r.id, mid.UUID(), custID, prodID, r.sourceID, r.startsAt, r.endsAt, r.revokedAt, r.revokeWhy, r.deletedAt)
			if err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)

	svc := NewEntitlementService(database, clockwork.NewFakeClockAt(now))

	// Expected full order:
	//   rank 0 (active):    idActiveNew, idActiveOld
	//   rank 1 (scheduled): idSchedNew, idSchedOld
	//   rank 2 (inactive):  idExpired3, idRevoked1, idExpired2, idExpired1
	wantOrder := []uuid.UUID{
		idActiveNew,
		idActiveOld,
		idSchedNew,
		idSchedOld,
		idExpired3,
		idRevoked1,
		idExpired2,
		idExpired1,
	}

	// Paginate with multiple page sizes (1, 2, 3, 5) to verify keyset transitions
	// across rank boundaries and within ranks produce zero duplicates and zero skips.
	for _, pageSize := range []int{1, 2, 3, 5} {
		var collected []uuid.UUID
		var after *uuid.UUID
		pages := 0
		for {
			pages++
			require.LessOrEqual(t, pages, 20, "pagination loop must terminate")
			rows, more, err := svc.ListProductAccessPage(mctx, ProductAccessFilter{Customers: []uuid.UUID{custID}}, after, pageSize)
			require.NoError(t, err)
			for _, r := range rows {
				collected = append(collected, r.ID)
			}
			if !more {
				break
			}
			require.NotEmpty(t, rows)
			last := rows[len(rows)-1].ID
			after = &last
		}
		require.Equal(t, wantOrder, collected, "pageSize=%d", pageSize)
	}

	// LiveOnly still returns active grants in descending ID order.
	liveRows, more, err := svc.ListProductAccessPage(mctx, ProductAccessFilter{Customers: []uuid.UUID{custID}, LiveOnly: true}, nil, 10)
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, liveRows, 2)
	require.Equal(t, []uuid.UUID{idActiveNew, idActiveOld}, []uuid.UUID{liveRows[0].ID, liveRows[1].ID})
}
