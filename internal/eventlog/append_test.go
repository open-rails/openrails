package eventlog

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
)

type fakeEventLogExec struct {
	missingStreams map[uuid.UUID]bool
	calls          []string
	lockOrder      []uuid.UUID
	ensured        []uuid.UUID
	notified       []string
	appends        []capturedAppend
}

type capturedAppend struct {
	MerchantID   uuid.UUID
	IDs          []string
	Sources      []string
	EventTypes   []string
	Versions     []int32
	OccurredAts  []time.Time
	SubjectTypes []string
	SubjectIDs   []string
	Datas        [][]byte
}

func (f *fakeEventLogExec) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(sql, "-- name: TryLockEventLogStream"):
		mid := args[0].(uuid.UUID)
		f.calls = append(f.calls, "try_lock:"+mid.String())
		f.lockOrder = append(f.lockOrder, mid)
		if f.missingStreams[mid] {
			return pgconn.NewCommandTag("SELECT 0"), nil
		}
		return pgconn.NewCommandTag("SELECT 1"), nil
	case strings.Contains(sql, "-- name: EnsureEventLogStream"):
		mid := args[0].(uuid.UUID)
		f.calls = append(f.calls, "ensure:"+mid.String())
		f.ensured = append(f.ensured, mid)
		delete(f.missingStreams, mid)
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	case strings.Contains(sql, "-- name: LockEventLogStream"):
		mid := args[0].(uuid.UUID)
		f.calls = append(f.calls, "lock:"+mid.String())
		return pgconn.NewCommandTag("SELECT 1"), nil
	case strings.Contains(sql, "pg_notify"):
		f.calls = append(f.calls, "notify")
		f.notified = append(f.notified, args[1].(string))
		return pgconn.NewCommandTag("SELECT 1"), nil
	case strings.Contains(sql, "-- name: AppendEventLogEvents"):
		mid := args[0].(uuid.UUID)
		f.calls = append(f.calls, "append:"+mid.String())
		f.appends = append(f.appends, capturedAppend{
			MerchantID:   mid,
			IDs:          append([]string(nil), args[1].([]string)...),
			Sources:      append([]string(nil), args[2].([]string)...),
			EventTypes:   append([]string(nil), args[3].([]string)...),
			Versions:     append([]int32(nil), args[4].([]int32)...),
			OccurredAts:  append([]time.Time(nil), args[5].([]time.Time)...),
			SubjectTypes: append([]string(nil), args[6].([]string)...),
			SubjectIDs:   append([]string(nil), args[7].([]string)...),
			Datas:        append([][]byte(nil), args[8].([][]byte)...),
		})
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	default:
		return pgconn.NewCommandTag(""), nil
	}
}

func (f *fakeEventLogExec) Query(context.Context, string, ...any) (pgx.Rows, error) {
	panic("unexpected Query call")
}

func (f *fakeEventLogExec) QueryRow(context.Context, string, ...any) pgx.Row {
	panic("unexpected QueryRow call")
}

func TestWrite_BatchesPerMerchantAndSkipsEnsureOnHotPath(t *testing.T) {
	mid := uuid.MustParse("01960000-0000-7000-8000-000000000001")
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	fake := &fakeEventLogExec{}
	q := gen.New(fake)

	events := []Event{
		{MerchantID: mid, ID: "evt_1", Source: "host", Type: "invoice.created", OccurredAt: t0, SubjectType: "invoice", SubjectID: "in_1", Data: []byte(`{"step":1}`)},
		{MerchantID: mid, ID: "ntf_1", Source: "notification", Type: "invoice_paid", OccurredAt: t0.Add(time.Second), SubjectType: "customer", SubjectID: "cus_1", Data: []byte(`{"step":2}`)},
		{MerchantID: mid, ID: "evt_2", Source: "host", Type: "payment.settled", OccurredAt: t0.Add(2 * time.Second), SubjectType: "payment", SubjectID: "pay_1", Data: []byte(`{"step":3}`)},
		// Intra-batch duplicate id must be dropped while keeping the first occurrence.
		{MerchantID: mid, ID: "evt_1", Source: "host", Type: "invoice.paid", OccurredAt: t0.Add(3 * time.Second), SubjectType: "invoice", SubjectID: "in_1", Data: []byte(`{"step":4}`)},
	}

	require.NoError(t, write(context.Background(), q, events))

	require.Empty(t, fake.ensured, "existing stream must not invoke EnsureEventLogStream on hot path")
	require.Equal(t, []uuid.UUID{mid}, fake.lockOrder)
	require.Equal(t, []string{"openrails " + mid.String()}, fake.notified)
	require.Len(t, fake.appends, 1, "all staged events for one merchant must batch into one AppendEventLogEvents call")

	got := fake.appends[0]
	require.Equal(t, mid, got.MerchantID)
	require.Equal(t, []string{"evt_1", "ntf_1", "evt_2"}, got.IDs)
	require.Equal(t, []string{"host", "notification", "host"}, got.Sources)
	require.Equal(t, []string{"invoice.created", "invoice_paid", "payment.settled"}, got.EventTypes)
	require.Equal(t, []int32{1, 1, 1}, got.Versions)
	require.Equal(t, []string{"invoice", "customer", "payment"}, got.SubjectTypes)
	require.Equal(t, []string{"in_1", "cus_1", "pay_1"}, got.SubjectIDs)
	require.Equal(t, [][]byte{[]byte(`{"step":1}`), []byte(`{"step":2}`), []byte(`{"step":3}`)}, got.Datas)
}

func TestWrite_LocksMerchantsInSortedOrderAndFallsBackToEnsureOnMiss(t *testing.T) {
	mLow := uuid.MustParse("01960000-0000-7000-8000-000000000001")
	mHigh := uuid.MustParse("01960000-0000-7000-8000-000000000002")
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	fake := &fakeEventLogExec{
		missingStreams: map[uuid.UUID]bool{mHigh: true},
	}
	q := gen.New(fake)

	events := []Event{
		{MerchantID: mHigh, ID: "ntf_high_1", Source: "notification", Type: "balance_low", OccurredAt: t0, SubjectType: "customer", SubjectID: "c1", Data: []byte(`{}`)},
		{MerchantID: mLow, ID: "evt_low_1", Source: "host", Type: "payment.settled", OccurredAt: t0, SubjectType: "payment", SubjectID: "p1", Data: []byte(`{}`)},
		{MerchantID: mHigh, ID: "ntf_high_2", Source: "notification", Type: "balance_depleted", OccurredAt: t0, SubjectType: "customer", SubjectID: "c1", Data: []byte(`{}`)},
		{MerchantID: mLow, ID: "evt_low_2", Source: "host", Type: "invoice.paid", OccurredAt: t0, SubjectType: "invoice", SubjectID: "i1", Data: []byte(`{}`)},
	}

	require.NoError(t, write(context.Background(), q, events))

	require.Equal(t, []uuid.UUID{mLow, mHigh}, fake.lockOrder)
	require.Equal(t, []uuid.UUID{mHigh}, fake.ensured, "only missing stream should trigger EnsureEventLogStream fallback")
	require.Equal(t, []string{"openrails " + mLow.String()}, fake.notified, "notification-only merchant must not trigger pg_notify")
	require.Len(t, fake.appends, 2)
	require.Equal(t, mLow, fake.appends[0].MerchantID)
	require.Equal(t, []string{"evt_low_1", "evt_low_2"}, fake.appends[0].IDs)
	require.Equal(t, mHigh, fake.appends[1].MerchantID)
	require.Equal(t, []string{"ntf_high_1", "ntf_high_2"}, fake.appends[1].IDs)

	// Verify all locks happen before any append.
	require.Equal(t, []string{
		"try_lock:" + mLow.String(),
		"notify",
		"try_lock:" + mHigh.String(),
		"ensure:" + mHigh.String(),
		"lock:" + mHigh.String(),
		"append:" + mLow.String(),
		"append:" + mHigh.String(),
	}, fake.calls)
}

func TestAppendEventLogEventsQueryInvariants(t *testing.T) {
	sqlBytes, err := os.ReadFile("../db/queries/event_log.sql")
	require.NoError(t, err)
	sql := string(sqlBytes)

	require.NotContains(t, sql, "hev_", "pre-v1.0 hev_ dedupe shim must be removed")
	require.NotContains(t, sql, "regexp_replace", "pre-v1.0 regexp_replace shim must be removed")
	require.Contains(t, sql, "-- name: AppendEventLogEvents :exec")
	require.Contains(t, sql, "WITH ORDINALITY")
	require.Contains(t, sql, "row_number() OVER (ORDER BY i.ord) AS seq")
	require.Contains(t, sql, "SET position = st.position + sm.added")
	require.Contains(t, sql, "b.base_position + f.seq")
	require.Contains(t, sql, "b.base_recorded_at + ((f.seq - 1) * interval '1 microsecond')")
}
