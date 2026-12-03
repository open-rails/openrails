package usagestreams

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReceiptDigest(t *testing.T) {
	var receipts []receipt
	require.NoError(t, json.Unmarshal([]byte(`[
		{"from_n": 1, "through_n": 3, "digest": "0123456789abcdef", "refused": []},
		{"from_n": 4, "through_n": 6, "digests": ["a", "b"], "refused": []},
		{"from_n": 7, "through_n": 8, "digests": ["c", "d"], "refused": []}
	]`), &receipts))
	for _, n := range []int64{1, 2, 3} {
		_, ok := receipts[0].digest(n)
		require.False(t, ok, "a receipt without per-item digests checks no item")
	}
	_, ok := receipts[1].digest(5)
	require.False(t, ok, "a receipt short of its range checks no item")
	for n, want := range map[int64]string{7: "c", 8: "d"} {
		got, ok := receipts[2].digest(n)
		require.True(t, ok)
		require.Equal(t, want, got)
	}
	for _, n := range []int64{6, 9} {
		_, ok := receipts[2].digest(n)
		require.False(t, ok)
	}
}
