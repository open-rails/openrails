package riverjobs

import (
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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

type overdueStubRow struct {
	scanFn func(dest ...any) error
}

func (r overdueStubRow) Scan(dest ...any) error { return r.scanFn(dest...) }

type overdueStubRows struct {
	pgx.Rows
	rows []gen.ListOverdueRenewalsRow
	idx  int
}

func (r *overdueStubRows) Close()                                       {}
func (r *overdueStubRows) Err() error                                   { return nil }
func (r *overdueStubRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("SELECT") }
func (r *overdueStubRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *overdueStubRows) Values() ([]any, error)                       { return nil, nil }
func (r *overdueStubRows) RawValues() [][]byte                          { return nil }
func (r *overdueStubRows) Conn() *pgx.Conn                              { return nil }
func (r *overdueStubRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}
func (r *overdueStubRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	*dest[0].(*uuid.UUID) = row.ID
	*dest[1].(*uuid.UUID) = row.PspID
	*dest[2].(*string) = row.Rail
	*dest[3].(*string) = row.Status
	*dest[4].(**time.Time) = row.CurrentPeriodEndsAt
	return nil
}

var errOverdueVerifyReached = errors.New("reached AskProviderOverdueRenewal")

type overdueReadOnlyStubTx struct {
	pgx.Tx
	merchantID       uuid.UUID
	rows             []gen.ListOverdueRenewalsRow
	controlsCalls    atomic.Int32
	listOverdueCalls atomic.Int32
	lockSubCalls     atomic.Int32
	lockedSubID      uuid.UUID
}

func (t *overdueReadOnlyStubTx) Begin(context.Context) (pgx.Tx, error) { return t, nil }
func (t *overdueReadOnlyStubTx) Commit(context.Context) error          { return nil }
func (t *overdueReadOnlyStubTx) Rollback(context.Context) error        { return nil }

func (t *overdueReadOnlyStubTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "current_setting("), strings.Contains(sql, "set_config("):
		return overdueStubRow{scanFn: func(dest ...any) error {
			*dest[0].(*string) = t.merchantID.String()
			return nil
		}}
	case strings.Contains(sql, "-- name: GetMerchantControls"):
		t.controlsCalls.Add(1)
		return overdueStubRow{scanFn: func(dest ...any) error {
			// Report readonly posture if anything ever checks merchant controls.
			*dest[0].(*string) = "readonly"
			return nil
		}}
	case strings.Contains(sql, "-- name: GetSubscriptionByIDForUpdate"):
		t.lockSubCalls.Add(1)
		if len(args) >= 1 {
			if id, ok := args[0].(uuid.UUID); ok {
				t.lockedSubID = id
			}
		}
		return overdueStubRow{scanFn: func(_ ...any) error { return errOverdueVerifyReached }}
	default:
		return overdueStubRow{scanFn: func(_ ...any) error { return pgx.ErrNoRows }}
	}
}

func (t *overdueReadOnlyStubTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "-- name: ListOverdueRenewals") {
		t.listOverdueCalls.Add(1)
		return &overdueStubRows{rows: t.rows}, nil
	}
	return &overdueStubRows{}, nil
}

func TestOverdueRenewalsRunsForReadOnlyMerchant(t *testing.T) {
	now := time.Date(2026, time.December, 9, 12, 0, 0, 0, time.UTC)
	periodEnd := now.Add(-48 * time.Hour)
	mid := uuid.New()
	subID := uuid.New()
	pspID := uuid.New()

	stub := &overdueReadOnlyStubTx{
		merchantID: mid,
		rows: []gen.ListOverdueRenewalsRow{
			{
				ID:                  subID,
				PspID:               pspID,
				Rail:                string(models.RailNMI),
				Status:              string(models.StatusActive),
				CurrentPeriodEndsAt: &periodEnd,
			},
		},
	}
	txdb := db.NewWithPgxTx(slog.New(slog.DiscardHandler), stub)
	clk := clockwork.NewFakeClockAt(now)
	w := &DunningWorker{
		DB:        txdb,
		Clock:     clk,
		Lifecycle: subscriptions.NewSubscriptionLifecycleService(txdb, nil, nil, nil, nil, clk),
		Log:       slog.New(slog.DiscardHandler),
	}

	err := w.overdueRenewalsForMerchant(t.Context(), mid, overdueCutoffs{
		nmi:   now.Add(-24 * time.Hour),
		other: now.Add(-24 * time.Hour),
	})
	require.ErrorIs(t, err, errOverdueVerifyReached, "overdue renewals must proceed to AskProviderOverdueRenewal without skipping readonly merchants")
	require.Equal(t, int32(0), stub.controlsCalls.Load(), "overdue renewals only queues read-only verification and must not gate on readonly posture")
	require.Equal(t, int32(1), stub.listOverdueCalls.Load())
	require.Equal(t, int32(1), stub.lockSubCalls.Load())
	require.Equal(t, subID, stub.lockedSubID)
}
