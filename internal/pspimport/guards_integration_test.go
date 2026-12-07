//go:build integration

package pspimport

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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestImportStatusTransitionGuards(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "pspimport_grd_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "imp-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	var impID uuid.UUID
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "stripe", Rail: "stripe", Environment: "test", AccountID: "acct_imp"})
		require.NoError(t, err)
		created, err := q.CreatePSPImport(ctx, gen.CreatePSPImportParams{
			MerchantID: mid.UUID(), PspID: pspID, Rail: "stripe", Rules: []byte("[]"),
		})
		require.NoError(t, err)
		impID = created.ID

		// While pulling: SetPSPImportApplied and RequestPSPImportApply are refused;
		// FailPSPImport with from_status='applying' is refused.
		n, err := q.SetPSPImportApplied(ctx, gen.SetPSPImportAppliedParams{MerchantID: mid.UUID(), ID: impID, AppliedAt: now})
		require.NoError(t, err)
		require.Zero(t, n)

		_, err = q.RequestPSPImportApply(ctx, gen.RequestPSPImportApplyParams{MerchantID: mid.UUID(), ID: impID, RequestedBy: "op"})
		require.ErrorIs(t, err, pgx.ErrNoRows)

		msg := "wrong phase"
		_, err = q.FailPSPImport(ctx, gen.FailPSPImportParams{MerchantID: mid.UUID(), ID: impID, FromStatus: string(billing.PSPImportApplying), Error: &msg})
		require.ErrorIs(t, err, pgx.ErrNoRows)

		// pulling -> pulled succeeds once; second call is a 0-row no-op.
		since := now.Add(-24 * time.Hour)
		require.NoError(t, q.SetPSPImportRoster(ctx, gen.SetPSPImportRosterParams{MerchantID: mid.UUID(), ID: impID, PulledAt: now, HistorySince: &since}))
		require.NoError(t, q.SetPSPImportHistoryThrough(ctx, gen.SetPSPImportHistoryThroughParams{MerchantID: mid.UUID(), ID: impID, HistoryThrough: now}))
		n, err = q.MarkPSPImportPulled(ctx, gen.MarkPSPImportPulledParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		n, err = q.MarkPSPImportPulled(ctx, gen.MarkPSPImportPulledParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.Zero(t, n)

		// Once no longer pulling, stale SetPSPImportRoster / SetPSPImportHistoryThrough
		// writes must not overwrite as_of or history_through.
		staleTime := now.Add(-48 * time.Hour)
		require.NoError(t, q.SetPSPImportRoster(ctx, gen.SetPSPImportRosterParams{MerchantID: mid.UUID(), ID: impID, PulledAt: staleTime, HistorySince: &staleTime}))
		require.NoError(t, q.SetPSPImportHistoryThrough(ctx, gen.SetPSPImportHistoryThroughParams{MerchantID: mid.UUID(), ID: impID, HistoryThrough: staleTime}))
		gotPulled, err := q.GetPSPImport(ctx, gen.GetPSPImportParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.NotNil(t, gotPulled.AsOf)
		require.True(t, gotPulled.AsOf.Equal(now), "SetPSPImportRoster must not overwrite once status != pulling")
		require.NotNil(t, gotPulled.HistoryThrough)
		require.True(t, gotPulled.HistoryThrough.Equal(now), "SetPSPImportHistoryThrough must not overwrite once status != pulling")

		// pulled -> applying succeeds once; concurrent second apply request is refused.
		applying, err := q.RequestPSPImportApply(ctx, gen.RequestPSPImportApplyParams{MerchantID: mid.UUID(), ID: impID, RequestedBy: "op"})
		require.NoError(t, err)
		require.Equal(t, string(billing.PSPImportApplying), applying.Status)
		_, err = q.RequestPSPImportApply(ctx, gen.RequestPSPImportApplyParams{MerchantID: mid.UUID(), ID: impID, RequestedBy: "op2"})
		require.ErrorIs(t, err, pgx.ErrNoRows)

		// A rescued slow Pull finishing or failing while status is 'applying'
		// cannot overwrite 'applying'.
		n, err = q.MarkPSPImportPulled(ctx, gen.MarkPSPImportPulledParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.Zero(t, n)
		_, err = q.FailPSPImport(ctx, gen.FailPSPImportParams{MerchantID: mid.UUID(), ID: impID, FromStatus: string(billing.PSPImportPulling), Error: &msg})
		require.ErrorIs(t, err, pgx.ErrNoRows)

		// applying -> applied succeeds exactly once (so handOff cannot double-run).
		n, err = q.SetPSPImportApplied(ctx, gen.SetPSPImportAppliedParams{MerchantID: mid.UUID(), ID: impID, AppliedAt: now})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		n, err = q.SetPSPImportApplied(ctx, gen.SetPSPImportAppliedParams{MerchantID: mid.UUID(), ID: impID, AppliedAt: now})
		require.NoError(t, err)
		require.Zero(t, n)
		return nil
	})
	require.NoError(t, err)

	// Importer.Fail from a rescued Pull or Apply job after the import is already
	// 'applied' is a clean no-op and leaves the import 'applied'.
	im := &Importer{DB: database, Clock: clockwork.NewFakeClockAt(now), Log: logger}
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		require.NoError(t, im.Fail(ctx, billing.PSPImportID(impID), StepPull, errors.New("stale pull failure")))
		require.NoError(t, im.Fail(ctx, billing.PSPImportID(impID), StepApply, errors.New("stale apply failure")))
		row, err := database.Gen(ctx).GetPSPImport(ctx, gen.GetPSPImportParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.Equal(t, string(billing.PSPImportApplied), row.Status)
		require.Nil(t, row.Error)

		// Re-applying an 'applied' import transitions to 'applying', then
		// StepApply failure transitions 'applying' -> 'failed', after which
		// RequestPSPImportApply is refused.
		reapply, err := database.Gen(ctx).RequestPSPImportApply(ctx, gen.RequestPSPImportApplyParams{MerchantID: mid.UUID(), ID: impID, RequestedBy: "op"})
		require.NoError(t, err)
		require.Equal(t, string(billing.PSPImportApplying), reapply.Status)

		require.NoError(t, im.Fail(ctx, billing.PSPImportID(impID), StepApply, errors.New("apply failed")))
		row, err = database.Gen(ctx).GetPSPImport(ctx, gen.GetPSPImportParams{MerchantID: mid.UUID(), ID: impID})
		require.NoError(t, err)
		require.Equal(t, string(billing.PSPImportFailed), row.Status)
		require.NotNil(t, row.Error)
		require.Equal(t, "apply failed", *row.Error)

		_, err = database.Gen(ctx).RequestPSPImportApply(ctx, gen.RequestPSPImportApplyParams{MerchantID: mid.UUID(), ID: impID, RequestedBy: "op"})
		require.ErrorIs(t, err, pgx.ErrNoRows)
		return nil
	})
	require.NoError(t, err)
}
