//go:build integration

package pull

import (
	"context"
	"encoding/json"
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

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
)

func TestFencePullSubmissionExpiredLeaseReturnsAmbiguousNotTerminal(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "solana_pull_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := uuid.New()
	pspID := uuid.New()
	intentID := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid, "solpull-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id)
		 VALUES ($1, $2, 'solana', 'solana', 'devnet', 'So11111111111111111111111111111111111111112')`,
		pspID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.actions (
			id, merchant_id, rail, intent_type, psp_id, idempotency_key,
			status, attempts, next_attempt_at, lease_expires_at, origin, claim_token
		) VALUES ($1, $2, 'solana', 'solana_pull', $3, $4, 'in_flight', 1, now(), now() + interval '5 minutes', 'system', 2)
	`, intentID, mid, pspID, "pull-"+intentID.String())
	require.NoError(t, err)

	h := &Handler{}
	intent := gen.BillingAction{
		ID:         intentID,
		MerchantID: mid,
		Status:     intents.StatusInFlight,
		Attempts:   1,
		ClaimToken: 2,
	}
	exec := &observed.Execution{
		IntentID:             intent.ID,
		ClaimAttempt:         intent.Attempts,
		Signature:            "5sigTestPull",
		SubmittedAt:          time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC),
		LastValidBlockHeight: 100,
	}

	// 1. Active claim with live lease succeeds cleanly and persists execution evidence.
	require.NoError(t, h.fencePullSubmissionTx(ctx, database, intent, exec.Signature, exec))
	var rawEvidence []byte
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT result_evidence FROM billing.actions WHERE merchant_id = $1 AND id = $2`,
		mid, intentID).Scan(&rawEvidence))
	var evidence map[string]any
	require.NoError(t, json.Unmarshal(rawEvidence, &evidence))
	require.Equal(t, exec.Signature, evidence["transaction_id"])

	// 2. Expired lease causes FenceSolanaPullSubmission to update 0 rows -> ErrClaimLost (Ambiguous, never Terminal).
	_, err = database.DataPool().Exec(ctx,
		`UPDATE billing.actions SET lease_expires_at = now() - interval '1 minute' WHERE merchant_id = $1 AND id = $2`,
		mid, intentID)
	require.NoError(t, err)

	err = h.fencePullSubmissionTx(ctx, database, intent, "5sigExpiredLease", exec)
	require.ErrorIs(t, err, intents.ErrClaimLost)
	require.NotErrorIs(t, err, errPullEpisodeOver)

	out := h.classifyCrankError(err, "", "")
	require.Equal(t, intents.OutcomeAmbiguous, out.Class)

	// Ended episode still classifies as Terminal.
	endedOut := h.classifyCrankError(errPullEpisodeOver, "", "")
	require.Equal(t, intents.OutcomeTerminal, endedOut.Class)

	// 3. Stale claim_token with live lease also fails the fence with ErrClaimLost.
	_, err = database.DataPool().Exec(ctx,
		`UPDATE billing.actions SET lease_expires_at = now() + interval '5 minutes', claim_token = 3 WHERE merchant_id = $1 AND id = $2`,
		mid, intentID)
	require.NoError(t, err)

	err = h.fencePullSubmissionTx(ctx, database, intent, "5sigStaleToken", exec)
	require.ErrorIs(t, err, intents.ErrClaimLost)
}
