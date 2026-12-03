package db

import (
	"encoding/binary"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

// pgx refuses an infinite timestamptz into a time.Time and keeps it in a
// pgtype.Timestamptz; the UTC scan leaves both as pgx answered.
func TestUTCScanKeepsInfinity(t *testing.T) {
	m := pgtype.NewMap()
	binaryOf := func(micros int64) []byte { return binary.BigEndian.AppendUint64(nil, uint64(micros)) }
	for _, c := range []struct {
		name     string
		format   int16
		src      []byte
		modifier pgtype.InfinityModifier
	}{
		{"infinity", pgx.TextFormatCode, []byte("infinity"), pgtype.Infinity},
		{"-infinity", pgx.TextFormatCode, []byte("-infinity"), pgtype.NegativeInfinity},
		{"binary infinity", pgx.BinaryFormatCode, binaryOf(math.MaxInt64), pgtype.Infinity},
		{"binary -infinity", pgx.BinaryFormatCode, binaryOf(math.MinInt64), pgtype.NegativeInfinity},
	} {
		var at time.Time
		want := m.Scan(pgtype.TimestamptzOID, c.format, c.src, &at)
		require.Error(t, want, c.name)
		require.Equal(t, want, utcScanned(want, []any{&at}), c.name)
		require.True(t, at.IsZero(), c.name)

		var maybe *time.Time
		want = m.Scan(pgtype.TimestamptzOID, c.format, c.src, &maybe)
		require.Error(t, want, c.name)
		require.Equal(t, want, utcScanned(want, []any{&maybe}), c.name)

		var kept pgtype.Timestamptz
		require.NoError(t, utcScanned(m.Scan(pgtype.TimestamptzOID, c.format, c.src, &kept), []any{&kept}), c.name)
		require.Equal(t, pgtype.Timestamptz{InfinityModifier: c.modifier, Valid: true}, kept, c.name) //openrails:testequal an infinity scans as this exact value
	}
}

// A finite instant scans in UTC.
func TestUTCScanFinite(t *testing.T) {
	var at time.Time
	err := pgtype.NewMap().Scan(pgtype.TimestamptzOID, pgx.TextFormatCode, []byte("2026-10-25 08:00:00-04"), &at)
	require.NoError(t, utcScanned(err, []any{&at}))
	require.Equal(t, time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC), at) //openrails:testequal the scan puts the instant in UTC
}
