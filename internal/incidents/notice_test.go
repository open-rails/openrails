package incidents

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

type noticeIncidentTx struct {
	pgx.Tx
	mu              sync.Mutex
	closedCircuits  int
	settledIncident gen.BillingIncident
	settledBefore   string
}

func (tx *noticeIncidentTx) Begin(context.Context) (pgx.Tx, error) { return tx, nil }
func (tx *noticeIncidentTx) Commit(context.Context) error          { return nil }
func (tx *noticeIncidentTx) Rollback(context.Context) error        { return nil }

func (tx *noticeIncidentTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if strings.Contains(sql, "-- name: CloseMerchantNoticeCircuits :execrows") {
		tx.closedCircuits++
		return pgconn.NewCommandTag("DELETE 1"), nil
	}
	return pgconn.CommandTag{}, nil
}

func (tx *noticeIncidentTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if strings.Contains(sql, "-- name: SettleIncidents :many") {
		return &settleRows{row: gen.SettleIncidentsRow{BillingIncident: tx.settledIncident, PreviousState: tx.settledBefore}}, nil
	}
	return &noopRows{}, nil
}

func (tx *noticeIncidentTx) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row {
	return noopRow{}
}

type noopRow struct{}

func (noopRow) Scan(...any) error { return nil }

type noopRows struct{ pgx.Rows }

func (*noopRows) Close()                        {}
func (*noopRows) Err() error                    { return nil }
func (*noopRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (*noopRows) Next() bool                    { return false }

type settleRows struct {
	pgx.Rows
	row  gen.SettleIncidentsRow
	done bool
}

func (*settleRows) Close()                        {}
func (*settleRows) Err() error                    { return nil }
func (*settleRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *settleRows) Next() bool {
	if r.done {
		return false
	}
	r.done = true
	return true
}
func (r *settleRows) Scan(dest ...any) error {
	f := r.row.BillingIncident
	*dest[0].(*uuid.UUID) = f.ID
	*dest[1].(**uuid.UUID) = f.MerchantID
	*dest[2].(*string) = f.Type
	*dest[3].(**string) = f.Rail
	*dest[4].(**uuid.UUID) = f.PspID
	*dest[5].(*string) = f.Subject
	*dest[6].(*string) = f.Severity
	*dest[7].(*string) = f.State
	*dest[8].(*bool) = f.NeedsPerson
	*dest[9].(*int32) = f.Episode
	*dest[10].(**string) = f.Action
	*dest[11].(*[]byte) = f.Evidence
	*dest[12].(*int64) = f.ItemsDropped
	*dest[13].(*time.Time) = f.OpenedAt
	*dest[14].(*time.Time) = f.LastSeenAt
	*dest[15].(**time.Time) = f.ResolvedAt
	*dest[16].(**string) = f.ResolvedBy
	*dest[17].(**string) = f.Reason
	*dest[18].(**time.Time) = f.ExpiresAt
	*dest[19].(**time.Time) = f.AcknowledgedAt
	*dest[20].(**string) = f.AcknowledgedBy
	*dest[21].(**time.Time) = f.SnoozedUntil
	*dest[22].(**uuid.UUID) = f.LastSeenRun
	*dest[23].(**uuid.UUID) = f.ImportID
	*dest[24].(*time.Time) = f.CreatedAt
	*dest[25].(*time.Time) = f.UpdatedAt
	*dest[26].(**string) = f.NoticeEndpoint
	*dest[27].(*[]string) = f.NoticeRecipients
	*dest[28].(*string) = r.row.PreviousState
	return nil
}

type noticeWakeInserter struct {
	mu        sync.Mutex
	listCalls int
}

func (*noticeWakeInserter) InsertTx(context.Context, pgx.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return &rivertype.JobInsertResult{}, nil
}

func (*noticeWakeInserter) InsertManyTx(context.Context, pgx.Tx, []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	return nil, nil
}

func (n *noticeWakeInserter) JobListTx(context.Context, pgx.Tx, *river.JobListParams) (*river.JobListResult, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.listCalls++
	return &river.JobListResult{}, nil
}

func (*noticeWakeInserter) JobRetryTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func (*noticeWakeInserter) JobDeleteTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

// Clearing the last open item of a notices.endpoint incident (e.g. when a
// single recovered endpoint clears its own item) must not close other
// endpoints' circuits or wake unrelated waiting notices, whereas closing the
// incident directly does.
func TestNoticesEndpointItemClearDoesNotResetUnrelatedCircuits(t *testing.T) {
	mid := uuid.New()
	incID := uuid.New()
	now := time.Now().UTC()
	resolved := gen.BillingIncident{
		ID:          incID,
		MerchantID:  &mid,
		Type:        NoticesEndpoint,
		Severity:    string(High),
		State:       StateResolved,
		NeedsPerson: true,
		Episode:     1,
		ResolvedAt:  &now,
		UpdatedAt:   now,
	}

	tx := &noticeIncidentTx{settledIncident: resolved, settledBefore: StateOpen}
	inserter := &noticeWakeInserter{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	base := db.NewWithPgxTx(logger, tx)
	base.SetRiverJobInserter(inserter)
	d := base.NewWithPgxTx(tx)
	q := d.Gen(context.Background())

	// 1. Auto-resolving via itemsCleared must not close merchant circuits or wake notices.
	if err := itemsCleared(context.Background(), q, []gen.BillingIncidentItem{{IncidentID: incID, Key: "issuer:https://one.example"}}); err != nil {
		t.Fatalf("itemsCleared: %v", err)
	}
	if tx.closedCircuits != 0 || inserter.listCalls != 0 {
		t.Fatalf("itemsCleared must not reset circuits or wake jobs: closedCircuits=%d listCalls=%d", tx.closedCircuits, inserter.listCalls)
	}

	// 2. Direct close via Closing closes merchant circuits and wakes notices.
	if err := Closing(context.Background(), q, []Closed{{Incident: resolved, Before: StateOpen}}); err != nil {
		t.Fatalf("Closing: %v", err)
	}
	if tx.closedCircuits != 1 || inserter.listCalls != 1 {
		t.Fatalf("Closing must reset merchant circuits and wake notices once: closedCircuits=%d listCalls=%d", tx.closedCircuits, inserter.listCalls)
	}
}
