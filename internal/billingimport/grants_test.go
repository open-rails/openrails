package billingimport

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCompWindowKeyLengthAndRoundTrip(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 6, 1, 12, 34, 56, 789000, time.UTC)
	end := start.Add(30 * 24 * time.Hour)
	longSource := strings.Repeat("comp-source-segment:", 15) // 300 bytes (validSource max)
	require.Empty(t, validSource(longSource))

	cases := []struct {
		name   string
		source string
		window compWindow
	}{
		{name: "unbounded-first", source: "member-role", window: compWindow{start: start}},
		{name: "bounded-numbered", source: "member-role", window: compWindow{start: start, end: &end, n: 4}},
		{name: "max-length-source-bounded", source: longSource, window: compWindow{start: start, end: &end, n: 99}},
		{name: "delimiters-in-source", source: "a:b#1:2#3", window: compWindow{start: start, end: &end, n: 2}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := tc.window.key(tc.source)
			require.LessOrEqual(t, len(key), 255, "key must fit product_access.source_id 255-byte limit")
			require.Equal(t, key, tc.window.key(tc.source), "key must be deterministic")

			parsed, ok := parseCompKey(tc.source, key)
			require.True(t, ok)
			require.True(t, parsed.same(tc.window))
			require.Equal(t, tc.window.n, parsed.n)

			_, wrongSource := parseCompKey(tc.source+"-other", key)
			require.False(t, wrongSource)
		})
	}
}

func TestPurchaseGrantKeyLength(t *testing.T) {
	t.Parallel()

	longSource := strings.Repeat("purchase-id-", 25) // 300 bytes (validSource max)
	require.Empty(t, validSource(longSource))
	product := uuid.MustParse("0196f8f4-4c60-7a99-8000-000000000001")

	k1 := grantKey(longSource, product)
	k2 := grantKey(longSource, product)
	kOther := grantKey(longSource[:299]+"x", product)

	require.LessOrEqual(t, len(k1), 255, "purchase grant key must fit product_access.source_id 255-byte limit")
	require.Equal(t, k1, k2)
	require.NotEqual(t, k1, kOther)
}
