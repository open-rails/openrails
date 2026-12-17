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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/jobargs"
)

func TestWaveDelaySpacingAndJitter(t *testing.T) {
	interval := 2 * time.Second
	idA := uuid.MustParse("01960000-0000-7000-8000-000000000001")
	idB := uuid.MustParse("01960000-0000-7000-8000-000000000002")

	// Index 0 always runs immediately (no wave delay).
	require.Equal(t, time.Duration(0), WaveDelay(0, idA, interval))
	require.Equal(t, time.Duration(0), WaveDelay(0, idB, interval))
	// Zero interval disables wave pacing.
	require.Equal(t, time.Duration(0), WaveDelay(5, idA, 0))

	// Deterministic for same inputs and bounded strictly to k*interval ± 20% of interval.
	for k := 1; k <= 10; k++ {
		d1 := WaveDelay(k, idA, interval)
		d2 := WaveDelay(k, idA, interval)
		require.Equal(t, d1, d2, "WaveDelay must be deterministic")

		base := time.Duration(k) * interval
		maxJitter := interval / 5 // 20%
		require.GreaterOrEqual(t, d1, base-maxJitter)
		require.LessOrEqual(t, d1, base+maxJitter)
	}

	// Distinct IDs exhibit jitter variation.
	seen := map[time.Duration]bool{}
	for i := 0; i < 32; i++ {
		seen[WaveDelay(1, uuid.New(), interval)] = true
	}
	require.Greater(t, len(seen), 10, "FNV jitter must spread distinct action IDs")
}

type waveReleaseTx struct {
	pgx.Tx
	mu            sync.Mutex
	held          []gen.LockHeldOperationsForReleaseRow
	released      bool
	execCalls     int
	riverInserted []river.InsertManyParams
}

func (tx *waveReleaseTx) Begin(context.Context) (pgx.Tx, error) { return tx, nil }
func (tx *waveReleaseTx) Commit(context.Context) error          { return nil }
func (tx *waveReleaseTx) Rollback(context.Context) error        { return nil }

func (tx *waveReleaseTx) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	tx.execCalls++
	return pgconn.NewCommandTag("UPDATE 0"), nil
}

type waveRows struct {
	pgx.Rows
	rows []gen.LockHeldOperationsForReleaseRow
	idx  int
}

func (r *waveRows) Close()                        {}
func (r *waveRows) Err() error                    { return nil }
func (r *waveRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *waveRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}
func (r *waveRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	*dest[0].(*uuid.UUID) = row.MerchantID
	*dest[1].(*uuid.UUID) = row.ID
	*dest[2].(*time.Time) = row.ReleasedAt
	return nil
}

func (tx *waveReleaseTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if strings.Contains(sql, "-- name: LockHeldOperationsForRelease") && !tx.released {
		tx.released = true
		return &waveRows{rows: tx.held}, nil
	}
	return &noopRows{}, nil
}

type waveRiverProducer struct {
	tx *waveReleaseTx
}

func (p *waveRiverProducer) InsertTx(_ context.Context, _ pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	p.tx.mu.Lock()
	defer p.tx.mu.Unlock()
	p.tx.riverInserted = append(p.tx.riverInserted, river.InsertManyParams{Args: args, InsertOpts: opts})
	return &rivertype.JobInsertResult{}, nil
}

func (p *waveRiverProducer) InsertManyTx(_ context.Context, _ pgx.Tx, params []river.InsertManyParams) ([]*rivertype.JobInsertResult, error) {
	p.tx.mu.Lock()
	defer p.tx.mu.Unlock()
	p.tx.riverInserted = append(p.tx.riverInserted, params...)
	return make([]*rivertype.JobInsertResult, len(params)), nil
}

func (*waveRiverProducer) JobListTx(context.Context, pgx.Tx, *river.JobListParams) (*river.JobListResult, error) {
	return &river.JobListResult{}, nil
}

func (*waveRiverProducer) JobRetryTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func (*waveRiverProducer) JobDeleteTx(context.Context, pgx.Tx, int64) (*rivertype.JobRow, error) {
	return &rivertype.JobRow{}, nil
}

func TestReleasePacesWavePerMerchant(t *testing.T) {
	defer SetDrainInterval(DefaultDrainInterval)()
	interval := 2 * time.Second
	SetDrainInterval(interval)

	releasedAt := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	mA := uuid.MustParse("00000000-0000-7000-8000-00000000000a")
	mB := uuid.MustParse("00000000-0000-7000-8000-00000000000b")
	a0 := uuid.MustParse("01960000-0000-7000-8000-000000000010")
	a1 := uuid.MustParse("01960000-0000-7000-8000-000000000011")
	a2 := uuid.MustParse("01960000-0000-7000-8000-000000000012")
	b0 := uuid.MustParse("01960000-0000-7000-8000-000000000020")
	b1 := uuid.MustParse("01960000-0000-7000-8000-000000000021")

	tx := &waveReleaseTx{
		held: []gen.LockHeldOperationsForReleaseRow{
			{MerchantID: mA, ID: a0, ReleasedAt: releasedAt},
			{MerchantID: mA, ID: a1, ReleasedAt: releasedAt},
			{MerchantID: mA, ID: a2, ReleasedAt: releasedAt},
			{MerchantID: mB, ID: b0, ReleasedAt: releasedAt},
			{MerchantID: mB, ID: b1, ReleasedAt: releasedAt},
		},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	base := db.NewWithPgxTx(logger, tx)
	base.SetRiverJobInserter(&waveRiverProducer{tx: tx})
	d := base.NewWithPgxTx(tx)
	q := d.Gen(context.Background())

	require.NoError(t, release(context.Background(), q, uuid.New()))

	// 5 total River jobs: index 0 of each merchant is immediate; indices >=1 are paced.
	require.Len(t, tx.riverInserted, 5)
	byID := map[uuid.UUID]time.Time{}
	for _, job := range tx.riverInserted {
		args := job.Args.(jobargs.ProviderOperationArgs)
		require.True(t, args.Released)
		byID[args.IntentID] = job.InsertOpts.ScheduledAt
	}
	require.True(t, byID[a0].Equal(releasedAt), "merchant A first action wakes immediately at release time")
	require.True(t, byID[b0].Equal(releasedAt), "merchant B first action wakes immediately at release time")
	require.True(t, byID[a1].Equal(releasedAt.Add(WaveDelay(1, a1, interval)).Truncate(time.Microsecond)))
	require.True(t, byID[a2].Equal(releasedAt.Add(WaveDelay(2, a2, interval)).Truncate(time.Microsecond)))
	require.True(t, byID[b1].Equal(releasedAt.Add(WaveDelay(1, b1, interval)).Truncate(time.Microsecond)))
	require.Equal(t, 1, tx.execCalls, "persist the release slots in one batch")
}
