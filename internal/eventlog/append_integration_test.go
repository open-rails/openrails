//go:build integration

package eventlog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/migrate"
)

type eventlogTestPG struct {
	pool   *pgxpool.Pool
	db     *db.DB
	schema string
}

func newEventlogTestPG(t *testing.T) *eventlogTestPG {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "eventlog_app_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	return &eventlogTestPG{pool: rawPool, db: database, schema: schema}
}

func (f *eventlogTestPG) seedMerchant(t *testing.T, id uuid.UUID, ensureStream bool) {
	t.Helper()
	ctx := t.Context()
	_, err := f.db.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		id, "elog-"+id.String())
	require.NoError(t, err)
	if ensureStream {
		require.NoError(t, f.db.DataPool().MerchantTx(ctx, billing.MerchantID(id), func(ctx context.Context, tx pgx.Tx) error {
			return gen.New(tx).EnsureEventLogStream(ctx, id)
		}))
	}
}

func (f *eventlogTestPG) listen(t *testing.T) *pgxpool.Conn {
	t.Helper()
	conn, err := f.pool.Acquire(t.Context())
	require.NoError(t, err)
	t.Cleanup(conn.Release)
	_, err = conn.Exec(t.Context(), "LISTEN "+pgx.Identifier{f.schema + NotifyChannelSuffix}.Sanitize())
	require.NoError(t, err)
	return conn
}

type storedEventRow struct {
	Position    int64
	ID          string
	Source      string
	EventType   string
	Version     int32
	RecordedAt  time.Time
	SubjectType string
	SubjectID   string
	Data        []byte
}

func (f *eventlogTestPG) listAllEvents(t *testing.T, mid uuid.UUID) []storedEventRow {
	t.Helper()
	rows, err := f.db.DataPool().Query(t.Context(), `
		SELECT position, id, source, event_type, version, recorded_at, subject_type, COALESCE(subject_id, ''), data
		FROM billing.eventlog_events
		WHERE merchant_id = $1
		ORDER BY position ASC
	`, mid)
	require.NoError(t, err)
	defer rows.Close()
	var out []storedEventRow
	for rows.Next() {
		var r storedEventRow
		require.NoError(t, rows.Scan(&r.Position, &r.ID, &r.Source, &r.EventType, &r.Version, &r.RecordedAt, &r.SubjectType, &r.SubjectID, &r.Data))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

func (f *eventlogTestPG) runTx(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	tx, err := f.db.DataPool().Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func TestWrite_BatchesPerMerchantAndDeduplicates(t *testing.T) {
	pg := newEventlogTestPG(t)
	ctx := t.Context()
	mid := uuid.MustParse("01960000-0000-7000-8000-000000000001")
	pg.seedMerchant(t, mid, true) // pre-existing stream -> hot path
	listener := pg.listen(t)

	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	events := []Event{
		{MerchantID: mid, ID: "evt_1", Source: "host", Type: "invoice.created", OccurredAt: t0, SubjectType: "invoice", SubjectID: "in_1", Data: []byte(`{"step":1}`)},
		{MerchantID: mid, ID: "ntf_1", Source: "notification", Type: "invoice_paid", OccurredAt: t0.Add(time.Second), SubjectType: "customer", SubjectID: "cus_1", Data: []byte(`{"step":2}`)},
		{MerchantID: mid, ID: "evt_2", Source: "host", Type: "payment.settled", OccurredAt: t0.Add(2 * time.Second), SubjectType: "payment", SubjectID: "pay_1", Data: []byte(`{"step":3}`)},
		// Intra-batch duplicate id must be dropped while keeping the first occurrence.
		{MerchantID: mid, ID: "evt_1", Source: "host", Type: "invoice.paid", OccurredAt: t0.Add(3 * time.Second), SubjectType: "invoice", SubjectID: "in_1", Data: []byte(`{"step":4}`)},
	}

	require.NoError(t, pg.db.DataPool().MerchantTx(ctx, billing.MerchantID(mid), func(ctx context.Context, tx pgx.Tx) error {
		return write(ctx, gen.New(tx), events)
	}))

	// Verify LISTEN received pg_notify for the host-event merchant.
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	notif, err := listener.Conn().WaitForNotification(waitCtx)
	require.NoError(t, err)
	require.Equal(t, "openrails "+mid.String(), notif.Payload)

	// Verify dense positions, strictly increasing recorded_at, and first-occurrence data.
	got := pg.listAllEvents(t, mid)
	require.Len(t, got, 3)

	wantIDs := []string{"evt_1", "ntf_1", "evt_2"}
	wantSources := []string{"host", "notification", "host"}
	wantTypes := []string{"invoice.created", "invoice_paid", "payment.settled"}
	wantSubjTypes := []string{"invoice", "customer", "payment"}
	wantSubjIDs := []string{"in_1", "cus_1", "pay_1"}
	wantSteps := []float64{1, 2, 3}

	for i, row := range got {
		require.Equal(t, int64(i+1), row.Position)
		require.Equal(t, wantIDs[i], row.ID)
		require.Equal(t, wantSources[i], row.Source)
		require.Equal(t, wantTypes[i], row.EventType)
		require.Equal(t, int32(1), row.Version)
		require.Equal(t, wantSubjTypes[i], row.SubjectType)
		require.Equal(t, wantSubjIDs[i], row.SubjectID)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(row.Data, &decoded))
		require.Equal(t, wantSteps[i], decoded["step"])
		if i > 0 {
			require.True(t, row.RecordedAt.After(got[i-1].RecordedAt), "recorded_at must be strictly increasing")
		}
	}

	// Cross-batch duplicate id is also skipped without leaving a position gap.
	require.NoError(t, pg.db.DataPool().MerchantTx(ctx, billing.MerchantID(mid), func(ctx context.Context, tx pgx.Tx) error {
		return write(ctx, gen.New(tx), []Event{
			{MerchantID: mid, ID: "evt_1", Source: "host", Type: "invoice.paid", OccurredAt: t0, SubjectType: "invoice", SubjectID: "in_1", Data: []byte(`{"step":99}`)},
			{MerchantID: mid, ID: "evt_3", Source: "host", Type: "invoice.paid", OccurredAt: t0.Add(4 * time.Second), SubjectType: "invoice", SubjectID: "in_2", Data: []byte(`{"step":5}`)},
		})
	}))
	gotAfter := pg.listAllEvents(t, mid)
	require.Len(t, gotAfter, 4)
	require.Equal(t, int64(4), gotAfter[3].Position)
	require.Equal(t, "evt_3", gotAfter[3].ID)
}

func TestWrite_MultiMerchantFallbackEnsureNotifyAndSortedLocking(t *testing.T) {
	pg := newEventlogTestPG(t)
	ctx := t.Context()
	mLow := uuid.MustParse("01960000-0000-7000-8000-000000000001")
	mHigh := uuid.MustParse("01960000-0000-7000-8000-000000000002")

	// mLow has an existing stream; mHigh has NO stream yet (exercises EnsureEventLogStream fallback).
	pg.seedMerchant(t, mLow, true)
	pg.seedMerchant(t, mHigh, false)
	listener := pg.listen(t)

	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	events := []Event{
		{MerchantID: mHigh, ID: "ntf_high_1", Source: "notification", Type: "balance_low", OccurredAt: t0, SubjectType: "customer", SubjectID: "c1", Data: []byte(`{}`)},
		{MerchantID: mLow, ID: "evt_low_1", Source: "host", Type: "payment.settled", OccurredAt: t0, SubjectType: "payment", SubjectID: "p1", Data: []byte(`{}`)},
		{MerchantID: mHigh, ID: "ntf_high_2", Source: "notification", Type: "balance_depleted", OccurredAt: t0, SubjectType: "customer", SubjectID: "c1", Data: []byte(`{}`)},
		{MerchantID: mLow, ID: "evt_low_2", Source: "host", Type: "invoice.paid", OccurredAt: t0, SubjectType: "invoice", SubjectID: "i1", Data: []byte(`{}`)},
	}

	require.NoError(t, pg.runTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return write(ctx, gen.New(tx), events)
	}))

	// Verify mLow got its host events and mHigh's missing stream was created via fallback.
	lowEvents := pg.listAllEvents(t, mLow)
	require.Len(t, lowEvents, 2)
	require.Equal(t, []string{"evt_low_1", "evt_low_2"}, []string{lowEvents[0].ID, lowEvents[1].ID})

	highEvents := pg.listAllEvents(t, mHigh)
	require.Len(t, highEvents, 2)
	require.Equal(t, []string{"ntf_high_1", "ntf_high_2"}, []string{highEvents[0].ID, highEvents[1].ID})

	// Verify pg_notify fired ONLY for mLow (host events) and NOT for notification-only mHigh.
	waitCtx1, cancel1 := context.WithTimeout(ctx, 2*time.Second)
	defer cancel1()
	notif, err := listener.Conn().WaitForNotification(waitCtx1)
	require.NoError(t, err)
	require.Equal(t, "openrails "+mLow.String(), notif.Payload)

	waitCtx2, cancel2 := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel2()
	extra, err := listener.Conn().WaitForNotification(waitCtx2)
	require.Error(t, err, "notification-only merchant must not trigger pg_notify, got %v", extra)

	// Verify concurrent opposite-order multi-merchant writes complete without deadlocks
	// because write locks merchant streams in deterministic sorted order.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for worker := range 2 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range 5 {
				eLow := Event{MerchantID: mLow, ID: fmt.Sprintf("conc_low_%d_%d", w, i), Source: "host", Type: "invoice.paid", OccurredAt: t0, SubjectType: "invoice", SubjectID: "i1", Data: []byte(`{}`)}
				eHigh := Event{MerchantID: mHigh, ID: fmt.Sprintf("conc_high_%d_%d", w, i), Source: "notification", Type: "balance_low", OccurredAt: t0, SubjectType: "customer", SubjectID: "c1", Data: []byte(`{}`)}
				batch := []Event{eLow, eHigh}
				if w == 1 {
					batch = []Event{eHigh, eLow}
				}
				if err := pg.runTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					return write(ctx, gen.New(tx), batch)
				}); err != nil {
					errs <- err
					return
				}
			}
		}(worker)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Len(t, pg.listAllEvents(t, mLow), 12)
	require.Len(t, pg.listAllEvents(t, mHigh), 12)
}
