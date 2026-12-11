//go:build integration

package riverjobs

import (
	"context"
	"errors"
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
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/migrate"
)

type probeIntentHandler struct {
	intentType string
	executed   atomic.Int32
}

func (h *probeIntentHandler) Type() string { return h.intentType }

func (h *probeIntentHandler) CheckRelevance(context.Context, gen.BillingAction) (intents.Relevance, error) {
	return intents.StillRelevant(), nil
}

func (h *probeIntentHandler) Execute(context.Context, gen.BillingAction) intents.Outcome {
	h.executed.Add(1)
	return intents.Succeeded(nil)
}

func (h *probeIntentHandler) Verify(context.Context, gen.BillingAction) intents.Outcome {
	return intents.Succeeded(nil)
}

func (h *probeIntentHandler) Backoff(int32) time.Duration { return time.Minute }

func TestProviderOperationWorkerPerPSPInFlightCapSnoozes(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_pspcap_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()
	psp := uuid.New()
	vault := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid, "pspcap-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		psp, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.card_vaults (id, merchant_id, key, kind, environment, account_id) VALUES ($1, $2, 'hs-main', 'hyperswitch', 'test', 'hs-acct-1')`,
		vault, mid)
	require.NoError(t, err)

	resetInFlight := func(count int) {
		t.Helper()
		_, err := database.DataPool().Exec(ctx,
			`DELETE FROM billing.actions WHERE merchant_id = $1 AND status = 'in_flight'`, mid)
		require.NoError(t, err)
		for i := range count {
			_, err := database.DataPool().Exec(ctx, `
				INSERT INTO billing.actions (
					merchant_id, rail, intent_type, psp_id, idempotency_key,
					status, attempts, next_attempt_at, lease_expires_at, origin, claim_token
				) VALUES ($1, 'nmi', $2, $3, $4, 'in_flight', 1, $5, now() + interval '5 minutes', 'system', 1)
			`, mid, intents.TypeProviderCancel, psp, fmt.Sprintf("inflight-%d-%s", i, uuid.NewString()[:8]), now.Add(-time.Minute))
			require.NoError(t, err)
		}
	}

	insertPending := func(rail, intentType string, pspID, vaultID *uuid.UUID) uuid.UUID {
		t.Helper()
		id := uuid.New()
		_, err := database.DataPool().Exec(ctx, `
			INSERT INTO billing.actions (
				id, merchant_id, rail, intent_type, psp_id, card_vault_id, idempotency_key,
				status, attempts, next_attempt_at, origin
			) VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', 0, $8, 'system')
		`, id, mid, rail, intentType, pspID, vaultID, "pending-"+id.String(), now.Add(-time.Second))
		require.NoError(t, err)
		return id
	}

	actionState := func(id uuid.UUID) (status string, attempts int32) {
		t.Helper()
		err := database.DataPool().QueryRow(ctx,
			`SELECT status, attempts FROM billing.actions WHERE merchant_id = $1 AND id = $2`, mid, id).
			Scan(&status, &attempts)
		require.NoError(t, err)
		return status, attempts
	}

	runWorker := func(actionID uuid.UUID, maxCap int, handler *probeIntentHandler) error {
		clk := clockwork.NewFakeClockAt(now)
		runner := &intents.Runner{
			Admissions: destructive.NewAdmissions(database, clk, destructive.ProviderOperations{}),
			Store:      intents.NewStore(database),
			Registry:   intents.NewRegistry(handler),
			Controls:   controls.View{DB: database},
			Clock:      clk,
			Log:        logger,
		}
		worker := ProviderOperationWorker{
			DB:                database,
			Clock:             clk,
			Runner:            runner,
			MaxInFlightPerPSP: maxCap,
			Log:               logger,
		}
		return worker.Work(ctx, &river.Job[jobargs.ProviderOperationArgs]{
			Args: jobargs.ProviderOperationArgs{MerchantID: mid, IntentID: actionID},
		})
	}

	// 1. At default cap (3 in_flight on the PSP): snoozes by 2s+jitter without claiming or incrementing attempts.
	resetInFlight(DefaultMaxInFlightPerPSP)
	cappedID := insertPending("nmi", intents.TypeProviderCancel, &psp, nil)
	h1 := &probeIntentHandler{intentType: intents.TypeProviderCancel}
	err = runWorker(cappedID, 0, h1)
	var snooze *river.JobSnoozeError
	require.True(t, errors.As(err, &snooze), "expected River JobSnoozeError, got %v", err)
	require.GreaterOrEqual(t, snooze.Duration, pspCapBaseSnooze)
	require.Less(t, snooze.Duration, pspCapBaseSnooze+pspCapJitterMax)
	require.Equal(t, int32(0), h1.executed.Load(), "capped PSP must not enter ExecuteDueByID")
	st1, att1 := actionState(cappedID)
	require.Equal(t, intents.StatusPending, st1, "capped PSP must not claim action")
	require.Equal(t, int32(0), att1, "capped PSP must not increment attempts")

	// 2. Below cap (2 < 3): passes cap check and enters Runner.ExecuteDueByID.
	resetInFlight(DefaultMaxInFlightPerPSP - 1)
	belowID := insertPending("nmi", intents.TypeProviderCancel, &psp, nil)
	h2 := &probeIntentHandler{intentType: intents.TypeProviderCancel}
	require.NoError(t, runWorker(belowID, 0, h2))
	require.Equal(t, int32(1), h2.executed.Load(), "below cap must pass PSP cap check into ExecuteDueByID")
	st2, att2 := actionState(belowID)
	require.Equal(t, intents.StatusSucceeded, st2)
	require.Equal(t, int32(1), att2)

	// 3. Custodian-addressed action (psp_id IS NULL, card_vault_id IS NOT NULL):
	// bypasses per-PSP cap even when PSP has >=3 in-flight actions.
	resetInFlight(DefaultMaxInFlightPerPSP + 2)
	custodianID := insertPending("hyperswitch", TypeAccountUpdater, nil, &vault)
	h3 := &probeIntentHandler{intentType: TypeAccountUpdater}
	require.NoError(t, runWorker(custodianID, 0, h3))
	require.Equal(t, int32(1), h3.executed.Load(), "custodian actions (psp_id IS NULL) must proceed directly into ExecuteDueByID")
	st3, _ := actionState(custodianID)
	require.Equal(t, intents.StatusSucceeded, st3)

	// 4. Custom configurable cap (MaxInFlightPerPSP = 5): 4 executes, 5 snoozes.
	resetInFlight(4)
	customPassID := insertPending("nmi", intents.TypeProviderCancel, &psp, nil)
	h4a := &probeIntentHandler{intentType: intents.TypeProviderCancel}
	require.NoError(t, runWorker(customPassID, 5, h4a))
	require.Equal(t, int32(1), h4a.executed.Load())

	resetInFlight(5)
	customCapID := insertPending("nmi", intents.TypeProviderCancel, &psp, nil)
	h4b := &probeIntentHandler{intentType: intents.TypeProviderCancel}
	err4b := runWorker(customCapID, 5, h4b)
	var snooze4b *river.JobSnoozeError
	require.True(t, errors.As(err4b, &snooze4b))
	require.GreaterOrEqual(t, snooze4b.Duration, pspCapBaseSnooze)
	require.Less(t, snooze4b.Duration, pspCapBaseSnooze+pspCapJitterMax)
	require.Equal(t, int32(0), h4b.executed.Load())
	st4b, att4b := actionState(customCapID)
	require.Equal(t, intents.StatusPending, st4b)
	require.Equal(t, int32(0), att4b)
}
