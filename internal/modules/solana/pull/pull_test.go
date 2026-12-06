package pull

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
)

type fakeFenceTx struct {
	pgx.Tx
	rowsAffected string
}

func (tx *fakeFenceTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "FenceSolanaPullSubmission") {
		return pgconn.NewCommandTag(tx.rowsAffected), nil
	}
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func TestFencePullSubmissionExpiredLeaseReturnsAmbiguousNotTerminal(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &Handler{}
	intent := gen.BillingAction{
		ID:         uuid.New(),
		MerchantID: uuid.New(),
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

	// Simulated expired lease / lost claim: FenceSolanaPullSubmission updates 0 rows.
	zeroTxDB := db.NewWithPgxTx(logger, &fakeFenceTx{rowsAffected: "UPDATE 0"})
	err := h.fencePullSubmissionTx(t.Context(), zeroTxDB, intent, exec.Signature, exec)
	require.ErrorIs(t, err, intents.ErrClaimLost)
	require.NotErrorIs(t, err, errPullEpisodeOver)

	// Handler classification of ErrClaimLost must return Ambiguous (never Terminal).
	out := h.classifyCrankError(err, "", "")
	require.Equal(t, intents.OutcomeAmbiguous, out.Class)

	// Ended episode (detected by pullEpisodeState) still returns Terminal.
	endedOut := h.classifyCrankError(errPullEpisodeOver, "", "")
	require.Equal(t, intents.OutcomeTerminal, endedOut.Class)

	// Active claim updating 1 row succeeds cleanly.
	oneTxDB := db.NewWithPgxTx(logger, &fakeFenceTx{rowsAffected: "UPDATE 1"})
	require.NoError(t, h.fencePullSubmissionTx(t.Context(), oneTxDB, intent, exec.Signature, exec))
}
