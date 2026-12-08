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

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/integrations/tax/taxhttp"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/tax"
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

func TestApplyPullTaxPreservesInclusiveTotal(t *testing.T) {
	providerKey := "anrok-prod"
	behavior := billing.TaxBehaviorInclusive
	calcID := "calc_sol_pull_1"
	pos := 0
	calc := &tax.Calculation{
		Provider:           billing.TaxProviderExternal,
		ProviderKey:        &providerKey,
		Behavior:           &behavior,
		CalculationID:      &calcID,
		Address:            &billing.TaxAddress{Country: "GB", PostalCode: "SW1A 1AA"},
		TaxExempt:          billing.TaxExemptNone,
		TaxAmount:          0,
		TaxInclusiveAmount: 16_670_000,
		LineTaxAmounts:     map[int]int64{0: 0},
		LineInclusiveTax:   map[int]int64{0: 16_670_000},
		Lines: []tax.CalculatedTaxLine{{
			Position:         0,
			LinePosition:     &pos,
			DisplayName:      "UK VAT 20%",
			TaxType:          billing.TaxTypeVAT,
			RatePPM:          200_000,
			Inclusive:        true,
			TaxableAmount:    83_330_000,
			TaxAmount:        16_670_000,
			TaxabilityReason: billing.TaxabilityStandard,
		}},
	}

	bill := &observed.Bill{
		Currency: "USD",
		Total:    100_000_000,
		Lines:    []observed.Line{{Amount: 100_000_000}},
	}
	applyPullTaxToBill(bill, calc)
	require.Equal(t, int64(100_000_000), bill.Total, "inclusive tax must never alter fixed on-chain pull total")
	require.Equal(t, int64(0), bill.TaxAmount)
	require.Equal(t, int64(16_670_000), bill.TaxInclusiveAmount)
	require.Equal(t, billing.TaxProviderExternal, bill.TaxProvider)
	require.Equal(t, &providerKey, bill.TaxProviderKey)
	require.Equal(t, &behavior, bill.TaxBehavior)
	require.Equal(t, int64(16_670_000), bill.Lines[0].TaxInclusiveAmount)
	require.Len(t, bill.TaxLines, 1)

	renewal := &invoices.Renewal{Amount: 100_000_000, Currency: "USD"}
	applyPullTaxToRenewal(renewal, calc)
	require.Equal(t, int64(100_000_000), renewal.Amount)
	require.Equal(t, int64(0), renewal.TaxAmount)
	require.Equal(t, int64(16_670_000), renewal.TaxInclusiveAmount)
	require.Equal(t, billing.TaxProviderExternal, renewal.TaxProvider)
	require.Equal(t, &providerKey, renewal.TaxProviderKey)
	require.Len(t, renewal.TaxLines, 1)
}

func TestResolvePullTaxFallbackAndIncoherentInclusiveGuard(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	subID := uuid.New()

	// H3: Incoherent inclusive tax exceeding pull total degrades to zero tax (never deadlocks settled pull).
	got, err := resolvePullTaxWithFallback(t.Context(), logger, subID, 10_000_000, func() (*tax.Calculation, error) {
		return &tax.Calculation{TaxInclusiveAmount: 12_000_000}, nil
	})
	require.NoError(t, err)
	require.Nil(t, got)

	// H3: Permanent non-retryable taxhttp error degrades to zero tax so settled pull finishes cleanly.
	got, err = resolvePullTaxWithFallback(t.Context(), logger, subID, 10_000_000, func() (*tax.Calculation, error) {
		return nil, &taxhttp.Error{Provider: "http", Operation: "calculate", StatusCode: 400, Message: "bad address", Retryable: false}
	})
	require.NoError(t, err)
	require.Nil(t, got)

	// Retryable transient error still propagates so the worker retries.
	_, err = resolvePullTaxWithFallback(t.Context(), logger, subID, 10_000_000, func() (*tax.Calculation, error) {
		return nil, &taxhttp.Error{Provider: "http", Operation: "calculate", StatusCode: 503, Message: "upstream unavailable", Retryable: true}
	})
	require.Error(t, err)
}

func TestApplyPullTaxSupportsExclusiveTax(t *testing.T) {
	providerKey := "avalara-prod"
	behavior := billing.TaxBehaviorExclusive
	calcID := "calc_sol_excl_1"
	pos := 0
	calc := &tax.Calculation{
		Provider:           billing.TaxProviderExternal,
		ProviderKey:        &providerKey,
		Behavior:           &behavior,
		CalculationID:      &calcID,
		Address:            &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94107"},
		TaxExempt:          billing.TaxExemptNone,
		TaxAmount:          880_000,
		TaxInclusiveAmount: 0,
		LineTaxAmounts:     map[int]int64{0: 880_000},
		LineInclusiveTax:   map[int]int64{0: 0},
		Lines: []tax.CalculatedTaxLine{{
			Position:         0,
			LinePosition:     &pos,
			DisplayName:      "CA Sales Tax 8.8%",
			TaxType:          billing.TaxTypeSalesTax,
			RatePPM:          88_000,
			Inclusive:        false,
			TaxableAmount:    10_000_000,
			TaxAmount:        880_000,
			TaxabilityReason: billing.TaxabilityStandard,
		}},
	}

	bill := &observed.Bill{
		Currency: "USD",
		Total:    10_880_000,
		Lines:    []observed.Line{{Amount: 10_000_000}},
	}
	applyPullTaxToBill(bill, calc)
	require.Equal(t, int64(10_880_000), bill.Total)
	require.Equal(t, int64(10_000_000), bill.Lines[0].Amount)
	require.Equal(t, int64(880_000), bill.TaxAmount)
	require.Equal(t, int64(880_000), bill.Lines[0].TaxAmount)
	require.Equal(t, int64(0), bill.TaxInclusiveAmount)
	require.Equal(t, &behavior, bill.TaxBehavior)
	require.Len(t, bill.TaxLines, 1)

	renewal := &invoices.Renewal{Subtotal: 10_000_000, Amount: 10_880_000, Currency: "USD"}
	applyPullTaxToRenewal(renewal, calc)
	require.Equal(t, int64(10_000_000), renewal.Subtotal)
	require.Equal(t, int64(10_880_000), renewal.Amount)
	require.Equal(t, int64(880_000), renewal.TaxAmount)
	require.Len(t, renewal.TaxLines, 1)
}
