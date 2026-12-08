package riverjobs

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
)

type fakeRetryReader struct {
	raws        []eventstore.RawUsageEvent
	readRawErr  error
	stored      map[uuid.UUID]bool
	storedErr   error
	readRawIDs  []uuid.UUID
	storedIDs   []uuid.UUID
	readRawCall int
	storedCall  int
}

func (f *fakeRetryReader) ReadRawUsageByEventIDs(_ context.Context, eventIDs []uuid.UUID, _ time.Time) ([]eventstore.RawUsageEvent, error) {
	f.readRawCall++
	f.readRawIDs = append([]uuid.UUID(nil), eventIDs...)
	if f.readRawErr != nil {
		return nil, f.readRawErr
	}
	return f.raws, nil
}

func (f *fakeRetryReader) StoredUsageEventIDs(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	f.storedCall++
	f.storedIDs = append([]uuid.UUID(nil), ids...)
	if f.storedErr != nil {
		return nil, f.storedErr
	}
	return f.stored, nil
}

type fakeRetrySyncer struct {
	resolvedIDs []uuid.UUID
	expiredIDs  []uuid.UUID
	ratedBatch  []eventstore.RawUsageEvent
	resolveErr  error
	expireErr   error
	rateRes     usagestreams.RateWindowResult
	rateErr     error
}

func (f *fakeRetrySyncer) ResolveAlreadyRatedFailures(_ context.Context, _ uuid.UUID, eventIDs []uuid.UUID) error {
	f.resolvedIDs = append(f.resolvedIDs, eventIDs...)
	return f.resolveErr
}

func (f *fakeRetrySyncer) ExpireUnrateableFailures(_ context.Context, _ uuid.UUID, eventIDs []uuid.UUID) error {
	f.expiredIDs = append(f.expiredIDs, eventIDs...)
	return f.expireErr
}

func (f *fakeRetrySyncer) RateRawUsageBatch(_ context.Context, _ uuid.UUID, batch []eventstore.RawUsageEvent) (usagestreams.RateWindowResult, error) {
	f.ratedBatch = append(f.ratedBatch, batch...)
	return f.rateRes, f.rateErr
}

func TestRetryFailureRows_ResolvesRatedExpiresMissingAndRetriesPresent(t *testing.T) {
	mid := uuid.New()
	presentID := uuid.New()
	alreadyRatedID := uuid.New()
	expiredID := uuid.New()
	erasedID := uuid.New()
	dedupFloor := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	rows := []gen.ListRetryableUsageRatingFailuresRow{
		{EventID: presentID, EventType: "tokens"},
		{EventID: alreadyRatedID, EventType: "tokens"},
		{EventID: expiredID, EventType: "tokens"},
		{EventID: erasedID, EventType: "api_calls"},
	}

	reader := &fakeRetryReader{
		raws: []eventstore.RawUsageEvent{
			{EventID: presentID, EventType: "tokens"},
		},
		stored: map[uuid.UUID]bool{
			alreadyRatedID: true,
		},
	}
	syncer := &fakeRetrySyncer{
		rateRes: usagestreams.RateWindowResult{Scanned: 1, Rated: 1},
	}

	res, err := retryFailureRows(context.Background(), reader, syncer, mid, rows, dedupFloor)
	require.NoError(t, err)
	require.Equal(t, usagestreams.RateWindowResult{Scanned: 1, Rated: 1}, res)

	require.Equal(t, []uuid.UUID{presentID, alreadyRatedID, expiredID, erasedID}, reader.readRawIDs)
	require.Equal(t, []uuid.UUID{alreadyRatedID, expiredID, erasedID}, reader.storedIDs)
	require.Equal(t, []uuid.UUID{alreadyRatedID}, syncer.resolvedIDs)
	require.Equal(t, []uuid.UUID{expiredID, erasedID}, syncer.expiredIDs)
	require.Len(t, syncer.ratedBatch, 1)
	require.Equal(t, presentID, syncer.ratedBatch[0].EventID)
}

func TestRetryFailureRows_AllMissingUnratedExpiresWithoutRateCall(t *testing.T) {
	mid := uuid.New()
	id1 := uuid.New()
	id2 := uuid.New()
	rows := []gen.ListRetryableUsageRatingFailuresRow{
		{EventID: id1, EventType: "tokens"},
		{EventID: id2, EventType: "tokens"},
	}

	reader := &fakeRetryReader{
		raws:   nil,
		stored: map[uuid.UUID]bool{},
	}
	syncer := &fakeRetrySyncer{}

	res, err := retryFailureRows(context.Background(), reader, syncer, mid, rows, time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, usagestreams.RateWindowResult{}, res)
	require.Empty(t, syncer.resolvedIDs)
	require.Equal(t, []uuid.UUID{id1, id2}, syncer.expiredIDs)
	require.Empty(t, syncer.ratedBatch)
}

func TestRetryFailureRows_TransientClickHouseErrorsNeverExpireRows(t *testing.T) {
	mid := uuid.New()
	id1 := uuid.New()
	id2 := uuid.New()
	rows := []gen.ListRetryableUsageRatingFailuresRow{
		{EventID: id1, EventType: "tokens"},
		{EventID: id2, EventType: "tokens"},
	}

	t.Run("ReadRawUsageByEventIDs unavailable", func(t *testing.T) {
		reader := &fakeRetryReader{readRawErr: eventstore.ErrUnavailable}
		syncer := &fakeRetrySyncer{}

		_, err := retryFailureRows(context.Background(), reader, syncer, mid, rows, time.Now().UTC())
		require.ErrorIs(t, err, eventstore.ErrUnavailable)
		require.Equal(t, 0, reader.storedCall)
		require.Empty(t, syncer.resolvedIDs)
		require.Empty(t, syncer.expiredIDs)
		require.Empty(t, syncer.ratedBatch)
	})

	t.Run("StoredUsageEventIDs transient error", func(t *testing.T) {
		boom := errors.New("clickhouse timeout")
		reader := &fakeRetryReader{
			raws:      nil,
			storedErr: boom,
		}
		syncer := &fakeRetrySyncer{}

		_, err := retryFailureRows(context.Background(), reader, syncer, mid, rows, time.Now().UTC())
		require.ErrorIs(t, err, boom)
		require.Equal(t, 1, reader.storedCall)
		require.Empty(t, syncer.resolvedIDs)
		require.Empty(t, syncer.expiredIDs)
		require.Empty(t, syncer.ratedBatch)
	})
}

func TestRetryFailureRows_EmptyRowsIsNoop(t *testing.T) {
	reader := &fakeRetryReader{}
	syncer := &fakeRetrySyncer{}

	res, err := retryFailureRows(context.Background(), reader, syncer, uuid.New(), nil, time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, usagestreams.RateWindowResult{}, res)
	require.Equal(t, 0, reader.readRawCall)
	require.Equal(t, 0, reader.storedCall)
}

func TestExpireUsageRatingFailuresQueryContract(t *testing.T) {
	sqlBytes, err := os.ReadFile("../db/queries/usage_rating.sql")
	require.NoError(t, err)
	sql := string(sqlBytes)

	idx := strings.Index(sql, "-- name: ExpireUsageRatingFailures :many")
	require.NotEqual(t, -1, idx, "ExpireUsageRatingFailures query must exist")
	block := sql[idx:]
	if next := strings.Index(block[1:], "-- name:"); next != -1 {
		block = block[:next+1]
	}

	require.Contains(t, block, "SET code = 'usage_expired'")
	require.Contains(t, block, "resolved_at = sqlc.arg(now)::timestamptz")
	require.Contains(t, block, "AND resolved_at IS NULL")
	require.Contains(t, block, "RETURNING event_id, event_type")
}
