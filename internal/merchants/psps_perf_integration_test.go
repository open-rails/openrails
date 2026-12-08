//go:build integration

package merchants

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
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
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/rails"
)

type queryCounterTracer struct {
	listPSPs       atomic.Int64
	listCustodians atomic.Int64
}

func (t *queryCounterTracer) recordSQL(sql string) {
	if strings.Contains(sql, "credentials_validated_at") && strings.Contains(sql, "ORDER BY created_at, id") {
		t.listPSPs.Add(1)
	}
	if strings.Contains(sql, "card_vaults") && strings.Contains(sql, "ORDER BY kind, key, id") {
		t.listCustodians.Add(1)
	}
}

func (t *queryCounterTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	t.recordSQL(data.SQL)
	return ctx
}

func (t *queryCounterTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *queryCounterTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (t *queryCounterTracer) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	t.recordSQL(data.SQL)
}

func (t *queryCounterTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (t *queryCounterTracer) reset() {
	t.listPSPs.Store(0)
	t.listCustodians.Store(0)
}

func TestListPSPsAndGetPSPLoadOnce(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "merchants_perf_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	tracer := &queryCounterTracer{}
	cfg.ConnConfig.Tracer = tracer

	rawPool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	pool := database.DataPool()

	src := newMemWritableSource()
	cache := merchantdocs.NewCache(logger, src)
	t.Cleanup(cache.Close)

	admissions := destructive.NewAdmissions(database, clockwork.NewRealClock(), destructive.ProviderOperations{})
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	require.NoError(t, cache.SetDestructiveAdmissions(admissions, key))

	svc, err := NewService(logger, pool, cache, &billing.Config{})
	require.NoError(t, err)
	svc.WithRails(rails.DefaultStatic())
	cache.SetRecord(svc.RecordConfigWrite)
	cache.SetSync(svc.SyncConfig)

	alpha := billing.MerchantID(uuid.New())
	_, err = pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, environment, status) VALUES ($1, $2, 'test', 'active')`, alpha.UUID(), "perf-"+uuid.NewString()[:8])
	require.NoError(t, err)
	_, err = src.PutMerchant(ctx, alpha, merchantdocs.Merchant{DisplayName: "perf"}, 0)
	require.NoError(t, err)

	_, err = src.PutPSP(ctx, alpha, "stripe-a", merchantdocs.PSP{Rail: "stripe", Environment: "test", AccountID: "acct_perf_a"}, 0)
	require.NoError(t, err)
	_, err = src.PutPSP(ctx, alpha, "stripe-b", merchantdocs.PSP{Rail: "stripe", Environment: "test", AccountID: "acct_perf_b"}, 0)
	require.NoError(t, err)
	_ = mustGetSet(t, ctx, cache, alpha)

	tracer.reset()
	page, err := svc.ListPSPs(ctx, alpha, billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	require.EqualValues(t, 1, tracer.listPSPs.Load(), "ListPSPs must call s.load once")
	require.EqualValues(t, 1, tracer.listCustodians.Load(), "ListPSPs must load custodians once")

	tracer.reset()
	byIDs, err := svc.ListPSPs(ctx, alpha, billing.PSPListParams{IDs: []billing.PSPID{page.Items[0].ID}})
	require.NoError(t, err)
	require.Len(t, byIDs.Items, 1)
	require.Equal(t, page.Items[0].ID, byIDs.Items[0].ID)
	require.EqualValues(t, 1, tracer.listPSPs.Load(), "ListPSPs(IDs) must call s.load once")
	require.EqualValues(t, 1, tracer.listCustodians.Load(), "ListPSPs(IDs) must load custodians once")

	tracer.reset()
	got, err := svc.GetPSP(ctx, alpha, page.Items[0].ID)
	require.NoError(t, err)
	require.Equal(t, page.Items[0].ID, got.ID)
	require.EqualValues(t, 1, tracer.listPSPs.Load(), "GetPSP must call s.load once")
	require.EqualValues(t, 1, tracer.listCustodians.Load(), "GetPSP must load custodians once")
}

func mustGetSet(t *testing.T, ctx context.Context, cache *merchantdocs.Cache, id billing.MerchantID) merchantdocs.Set {
	t.Helper()
	set, err := cache.Get(ctx, id)
	require.NoError(t, err)
	return set
}

func TestSetPSPCredentialsValidatedClearsStaleCredentialFailure(t *testing.T) {
	_, database, _, alpha, _ := testSolanaPostgres(t)
	ctx := merchant.WithID(t.Context(), alpha)

	staleAt := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	earlierRead := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	failedAt := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	validatedAt := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	pspNotConfigured := uuid.New()
	pspRefused := uuid.New()
	pspUnreachable := uuid.New()
	pspSuperseded := uuid.New()
	pspNilValidated := uuid.New()

	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		for _, spec := range []struct {
			id      uuid.UUID
			key     string
			account string
			failure string
			readAt  *time.Time
		}{
			{pspNotConfigured, "nmi-missing", "gw-missing", "not_configured", nil},
			{pspRefused, "nmi-refused", "gw-refused", "credentials_refused", &earlierRead},
			{pspUnreachable, "nmi-down", "gw-down", "unreachable", &earlierRead},
			{pspSuperseded, "nmi-old", "gw-old", "not_configured", nil},
			{pspNilValidated, "nmi-nil", "gw-nil", "not_configured", nil},
		} {
			_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
				ID: spec.id, MerchantID: alpha.UUID(), Key: spec.key, Rail: "nmi", Environment: "test", AccountID: spec.account,
			})
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO billing.psp_sync_state (merchant_id, psp_id, read_at, failing_since, failed_at, failure, stale_since)
				 VALUES ($1, $2, $3, $4, $4, $5, $6)`,
				alpha.UUID(), spec.id, spec.readAt, failedAt, spec.failure, staleAt)
			require.NoError(t, err)
		}
		n, err := q.SupersedePSP(ctx, gen.SupersedePSPParams{MerchantID: alpha.UUID(), ID: pspSuperseded})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		// Seed pspNilValidated with a non-NULL credentials_validated_at first so the
		// ValidatedAt == nil call proves credentials_validated_at clears while failure stays intact.
		_, err = tx.Exec(ctx,
			`UPDATE billing.psps SET credentials_validated_at = $3 WHERE merchant_id = $1 AND id = $2`,
			alpha.UUID(), pspNilValidated, earlierRead)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		for _, id := range []uuid.UUID{pspNotConfigured, pspRefused, pspUnreachable, pspSuperseded} {
			require.NoError(t, q.SetPSPCredentialsValidated(ctx, gen.SetPSPCredentialsValidatedParams{
				MerchantID: alpha.UUID(), ID: id, ValidatedAt: &validatedAt,
			}))
		}
		require.NoError(t, q.SetPSPCredentialsValidated(ctx, gen.SetPSPCredentialsValidatedParams{
			MerchantID: alpha.UUID(), ID: pspNilValidated, ValidatedAt: nil,
		}))

		rows, err := q.ListPSPFreshness(ctx, gen.ListPSPFreshnessParams{MerchantID: alpha.UUID()})
		require.NoError(t, err)
		byPSP := make(map[uuid.UUID]gen.ListPSPFreshnessRow, len(rows))
		for _, row := range rows {
			byPSP[row.PspID] = row
		}

		// not_configured cleared; stale_since, read_at, caught_up_at preserved.
		nc := byPSP[pspNotConfigured]
		require.Nil(t, nc.Failure)
		require.Nil(t, nc.FailingSince)
		require.Nil(t, nc.FailedAt)
		require.NotNil(t, nc.StaleSince)
		require.True(t, nc.StaleSince.Equal(staleAt))
		require.Nil(t, nc.ReadAt)
		require.Nil(t, nc.CaughtUpAt)

		// credentials_refused cleared; prior read_at & stale_since preserved.
		ref := byPSP[pspRefused]
		require.Nil(t, ref.Failure)
		require.Nil(t, ref.FailingSince)
		require.Nil(t, ref.FailedAt)
		require.NotNil(t, ref.StaleSince)
		require.True(t, ref.StaleSince.Equal(staleAt))
		require.NotNil(t, ref.ReadAt)
		require.True(t, ref.ReadAt.Equal(earlierRead))
		require.Nil(t, ref.CaughtUpAt)

		// unreachable is not a credential failure and stays untouched, while credentials_validated_at updates.
		unr := byPSP[pspUnreachable]
		require.NotNil(t, unr.Failure)
		require.Equal(t, "unreachable", *unr.Failure)
		require.NotNil(t, unr.FailingSince)
		pspUnrRow, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: pspUnreachable})
		require.NoError(t, err)
		require.NotNil(t, pspUnrRow.CredentialsValidatedAt)
		require.True(t, pspUnrRow.CredentialsValidatedAt.Equal(validatedAt))

		// Superseded PSP is ignored for both credentials_validated_at and psp_sync_state.
		sup := byPSP[pspSuperseded]
		require.NotNil(t, sup.Failure)
		require.Equal(t, "not_configured", *sup.Failure)
		pspSupRow, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: pspSuperseded})
		require.NoError(t, err)
		require.Nil(t, pspSupRow.CredentialsValidatedAt)

		// Clearing validated_at (nil) clears credentials_validated_at but does not clear a not_configured failure.
		nilRow := byPSP[pspNilValidated]
		require.NotNil(t, nilRow.Failure)
		require.Equal(t, "not_configured", *nilRow.Failure)
		pspNilRow, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: pspNilValidated})
		require.NoError(t, err)
		require.Nil(t, pspNilRow.CredentialsValidatedAt)
		return nil
	})
	require.NoError(t, err)
}
