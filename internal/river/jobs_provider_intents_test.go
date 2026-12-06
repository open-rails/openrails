package riverjobs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/jobargs"
)

type pspCapTx struct {
	pgx.Tx
	action        gen.BillingAction
	inFlightCount int64
	countCalls    atomic.Int32
	claimCalls    atomic.Int32
}

func (t *pspCapTx) Begin(context.Context) (pgx.Tx, error) { return t, nil }
func (t *pspCapTx) Commit(context.Context) error          { return nil }
func (t *pspCapTx) Rollback(context.Context) error        { return nil }

func (t *pspCapTx) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("UPDATE 0"), nil
}

type pspCapRow struct {
	scanFn func(dest ...any) error
}

func (r pspCapRow) Scan(dest ...any) error { return r.scanFn(dest...) }

func (t *pspCapTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "set_config("):
		return pspCapRow{scanFn: func(dest ...any) error {
			if len(dest) > 0 {
				if s, ok := dest[0].(*string); ok {
					*s = t.action.MerchantID.String()
				}
			}
			return nil
		}}
	case strings.Contains(sql, "current_setting("):
		return pspCapRow{scanFn: func(dest ...any) error {
			if len(dest) > 0 {
				if s, ok := dest[0].(*string); ok {
					*s = t.action.MerchantID.String()
				}
			}
			return nil
		}}
	case strings.Contains(sql, "-- name: GetProviderIntent :one"):
		return pspCapRow{scanFn: func(dest ...any) error {
			a := t.action
			*dest[0].(*uuid.UUID) = a.ID
			*dest[1].(*uuid.UUID) = a.MerchantID
			*dest[2].(*string) = a.Rail
			*dest[3].(*string) = a.IntentType
			*dest[4].(**uuid.UUID) = a.SubscriptionID
			*dest[5].(**uuid.UUID) = a.PaymentID
			*dest[6].(**uuid.UUID) = a.PriceID
			*dest[7].(**uuid.UUID) = a.PaymentMethodID
			*dest[8].(**uuid.UUID) = a.CustomerID
			*dest[9].(**uuid.UUID) = a.InvoiceID
			*dest[10].(**int64) = a.Amount
			*dest[11].(**string) = a.Currency
			*dest[12].(*[]byte) = a.Payload
			*dest[13].(*string) = a.IdempotencyKey
			*dest[14].(*string) = a.Status
			*dest[15].(*int32) = a.Attempts
			*dest[16].(*time.Time) = a.NextAttemptAt
			*dest[17].(**time.Time) = a.LeaseExpiresAt
			*dest[18].(*string) = a.Origin
			*dest[19].(**string) = a.OriginReason
			*dest[20].(**string) = a.Actor
			*dest[21].(**string) = a.LastFailureReason
			*dest[22].(**time.Time) = a.ExpiresAt
			*dest[23].(*[]byte) = a.ResultEvidence
			*dest[24].(*time.Time) = a.CreatedAt
			*dest[25].(**time.Time) = a.ExecutedAt
			*dest[26].(*time.Time) = a.UpdatedAt
			*dest[27].(**uuid.UUID) = a.PspID
			*dest[28].(**uuid.UUID) = a.CustodianID
			*dest[29].(**string) = a.Subject
			*dest[30].(**string) = a.Credential
			*dest[31].(**uuid.UUID) = a.DestructiveActionID
			*dest[32].(**int32) = a.SentAttempt
			*dest[33].(**time.Time) = a.ApprovedAt
			*dest[34].(**string) = a.ApprovedBy
			*dest[35].(**string) = a.ApprovalReason
			*dest[36].(**time.Time) = a.CanceledAt
			*dest[37].(**string) = a.CanceledBy
			*dest[38].(**string) = a.CancelReason
			*dest[39].(**time.Time) = a.AdmittedAt
			*dest[40].(**uuid.UUID) = a.BlockedBy
			*dest[41].(*int32) = a.ClaimToken
			*dest[42].(*bool) = a.Irreversible
			*dest[43].(*string) = a.Category
			return nil
		}}
	case strings.Contains(sql, "-- name: CountInFlightActionsByPSP"):
		t.countCalls.Add(1)
		return pspCapRow{scanFn: func(dest ...any) error {
			*dest[0].(*int64) = t.inFlightCount
			return nil
		}}
	case strings.Contains(sql, "-- name: ClaimProviderIntentByID"):
		t.claimCalls.Add(1)
		return pspCapRow{scanFn: func(_ ...any) error { return pgx.ErrNoRows }}
	default:
		return pspCapRow{scanFn: func(_ ...any) error { return pgx.ErrNoRows }}
	}
}

func TestProviderOperationWorkerPerPSPInFlightCapSnoozes(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()
	psp := uuid.New()
	actionID := uuid.New()
	baseAction := gen.BillingAction{
		ID:             actionID,
		MerchantID:     mid,
		Rail:           "nmi",
		IntentType:     intents.TypeProviderCancel,
		IdempotencyKey: "cap-test-1",
		Status:         intents.StatusPending,
		Attempts:       0,
		NextAttemptAt:  now.Add(-time.Second),
		Origin:         string(intents.OriginSystem),
		PspID:          &psp,
		CreatedAt:      now.Add(-time.Minute),
		UpdatedAt:      now.Add(-time.Minute),
		Category:       "provider_write",
	}

	runWorker := func(action gen.BillingAction, inFlight int64, maxCap int) (*pspCapTx, string, error) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		tx := &pspCapTx{action: action, inFlightCount: inFlight}
		d := db.NewWithPgxTx(logger, tx)
		worker := ProviderOperationWorker{
			DB:                d,
			Clock:             clockwork.NewFakeClockAt(now),
			Runner:            &intents.Runner{Store: intents.NewStore(d), Registry: intents.NewRegistry()},
			MaxInFlightPerPSP: maxCap,
			Log:               logger,
		}
		err := worker.Work(context.Background(), &river.Job[jobargs.ProviderOperationArgs]{
			Args: jobargs.ProviderOperationArgs{MerchantID: mid, IntentID: action.ID},
		})
		return tx, logs.String(), err
	}

	// 1. At default cap (3 in_flight on the PSP): snoozes by 2s+jitter without calling ExecuteDueByID.
	tx1, logs1, err := runWorker(baseAction, DefaultMaxInFlightPerPSP, 0)
	var snooze *river.JobSnoozeError
	require.True(t, errors.As(err, &snooze), "expected River JobSnoozeError, got %v", err)
	require.GreaterOrEqual(t, snooze.Duration, pspCapBaseSnooze)
	require.Less(t, snooze.Duration, pspCapBaseSnooze+pspCapJitterMax)
	require.Equal(t, int32(1), tx1.countCalls.Load())
	require.Equal(t, int32(0), tx1.claimCalls.Load(), "capped PSP must not claim or increment attempts")
	require.Empty(t, logs1, "capped PSP snoozes cleanly before ExecuteDueByID")

	// 2. Below cap (2 < 3): passes cap check and enters Runner.ExecuteDueByID.
	tx2, logs2, _ := runWorker(baseAction, DefaultMaxInFlightPerPSP-1, 0)
	require.Equal(t, int32(1), tx2.countCalls.Load())
	require.Contains(t, logs2, "outside any transaction", "below cap must pass PSP cap check into ExecuteDueByID")

	// 3. Local action (psp_id == nil): bypasses CountInFlightActionsByPSP entirely.
	localAction := baseAction
	localAction.ID = uuid.New()
	localAction.Rail = intents.RailLocal
	localAction.PspID = nil
	tx3, logs3, _ := runWorker(localAction, 99, 0)
	require.Equal(t, int32(0), tx3.countCalls.Load(), "local actions (psp_id IS NULL) must not query per-PSP cap")
	require.Contains(t, logs3, "outside any transaction", "local actions must proceed directly into ExecuteDueByID")

	// 4. Custom configurable cap (MaxInFlightPerPSP = 5).
	customAction := baseAction
	customAction.ID = uuid.New()
	tx4a, logs4a, _ := runWorker(customAction, 4, 5)
	require.Equal(t, int32(1), tx4a.countCalls.Load())
	require.Contains(t, logs4a, "outside any transaction")

	tx4b, logs4b, err4b := runWorker(customAction, 5, 5)
	var snooze4b *river.JobSnoozeError
	require.True(t, errors.As(err4b, &snooze4b))
	require.GreaterOrEqual(t, snooze4b.Duration, pspCapBaseSnooze)
	require.Less(t, snooze4b.Duration, pspCapBaseSnooze+pspCapJitterMax)
	require.Equal(t, int32(1), tx4b.countCalls.Load())
	require.Empty(t, logs4b)
}
