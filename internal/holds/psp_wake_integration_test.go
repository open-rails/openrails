//go:build integration

package holds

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
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/jobargs"
)

func TestWakePSPHeldPreservesUniquenessAndNeverClonesRunningJobs(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "holds_wake_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	_, err = rawPool.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	migrator, err := rivermigrate.New(riverpgxv5.New(rawPool), &rivermigrate.Config{Schema: schema, Logger: logger})
	require.NoError(t, err)
	_, err = migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
	require.NoError(t, err)

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, schema))

	mid := uuid.New()
	pspRunning := uuid.New()
	pspScheduled := uuid.New()
	pspUntouched := uuid.New()
	future := time.Now().UTC().Add(12 * time.Hour)

	var runningID, scheduledID, untouchedID int64
	require.NoError(t, database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)

		res, err := txdb.InsertRiverJobTx(ctx, tx, jobargs.PSPHistoryArgs{MerchantID: mid, PSPID: pspRunning}, nil)
		if err != nil {
			return err
		}
		runningID = res.Job.ID

		schedArgs := jobargs.PSPHistoryArgs{MerchantID: mid, PSPID: pspScheduled}
		schedOpts := schedArgs.InsertOpts()
		schedOpts.ScheduledAt = future
		res, err = txdb.InsertRiverJobTx(ctx, tx, schedArgs, &schedOpts)
		if err != nil {
			return err
		}
		scheduledID = res.Job.ID

		untouchedArgs := jobargs.PSPHistoryArgs{MerchantID: mid, PSPID: pspUntouched}
		untouchedOpts := untouchedArgs.InsertOpts()
		untouchedOpts.ScheduledAt = future
		res, err = txdb.InsertRiverJobTx(ctx, tx, untouchedArgs, &untouchedOpts)
		if err != nil {
			return err
		}
		untouchedID = res.Job.ID
		return nil
	}))

	// Simulate pspRunning currently executing on a worker.
	_, err = rawPool.Exec(ctx,
		fmt.Sprintf(`UPDATE %s.river_job SET state = 'running', attempt = 1, attempted_at = now() WHERE id = $1`, pgx.Identifier{schema}.Sanitize()),
		runningID)
	require.NoError(t, err)

	// Calling WakePSPHeld repeatedly (e.g., on config reloads or replica startups)
	// must wake scheduled jobs for target PSPs in place, leave other PSPs untouched,
	// and NEVER clone running jobs (which previously created unique_key=NULL duplicates).
	for range 3 {
		require.NoError(t, database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return WakePSPHeld(ctx, database.NewWithPgxTx(tx).Gen(ctx), mid, []uuid.UUID{pspRunning, pspScheduled}, jobargs.KindPSPHistory)
		}))
	}

	var totalCount, nullUniqueCount int
	require.NoError(t, rawPool.QueryRow(ctx,
		fmt.Sprintf(`SELECT count(*), count(*) FILTER (WHERE unique_key IS NULL OR unique_states IS NULL) FROM %s.river_job WHERE kind = $1`, pgx.Identifier{schema}.Sanitize()),
		jobargs.KindPSPHistory).Scan(&totalCount, &nullUniqueCount))
	require.Equal(t, 3, totalCount, "WakePSPHeld must not insert duplicate jobs alongside running jobs")
	require.Zero(t, nullUniqueCount, "every openrails.psp_history job must retain non-NULL unique_key and unique_states")

	stateOf := func(id int64) string {
		t.Helper()
		var state string
		require.NoError(t, rawPool.QueryRow(ctx,
			fmt.Sprintf(`SELECT state::text FROM %s.river_job WHERE id = $1`, pgx.Identifier{schema}.Sanitize()),
			id).Scan(&state))
		return state
	}
	require.Equal(t, "running", stateOf(runningID), "running job stays running without cloning")
	require.Equal(t, "available", stateOf(scheduledID), "scheduled job for target PSP wakes in place")
	require.Equal(t, "scheduled", stateOf(untouchedID), "scheduled job for another PSP stays scheduled")

	// Inserting PSPHistoryArgs for pspRunning must still deduplicate via River uniqueness.
	require.NoError(t, database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		res, err := database.NewWithPgxTx(tx).InsertRiverJobTx(ctx, tx, jobargs.PSPHistoryArgs{MerchantID: mid, PSPID: pspRunning}, (*river.InsertOpts)(nil))
		require.NoError(t, err)
		require.True(t, res.UniqueSkippedAsDuplicate)
		require.Equal(t, runningID, res.Job.ID)
		return nil
	}))
}
