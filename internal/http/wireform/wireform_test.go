package wireform

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOfNormalizesTimesAndNilSlicesWithoutMutatingInput(t *testing.T) {
	est := time.FixedZone("EST", -5*3600)
	local := time.Date(2026, 12, 16, 10, 30, 0, 0, est)
	utc := local.UTC()
	ptrTime := local

	type nested struct {
		When  time.Time         `json:"when"`
		PTime *time.Time        `json:"ptime"`
		Items []string          `json:"items"`
		Raw   []byte            `json:"raw"`
		Meta  map[string]any    `json:"meta"`
		Empty map[string]string `json:"empty"`
	}

	in := nested{
		When:  local,
		PTime: &ptrTime,
		Items: nil,
		Raw:   nil,
		Meta: map[string]any{
			"ts":   local,
			"list": ([]int)(nil),
		},
		Empty: nil,
	}

	var buf bytes.Buffer
	require.NoError(t, EncodeJSON(&buf, in))

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &decoded))
	require.Equal(t, utc.Format(time.RFC3339), decoded["when"])
	require.Equal(t, utc.Format(time.RFC3339), decoded["ptime"])
	require.Equal(t, []any{}, decoded["items"])
	require.Nil(t, decoded["raw"])
	require.Nil(t, decoded["empty"])

	meta := decoded["meta"].(map[string]any)
	require.Equal(t, utc.Format(time.RFC3339), meta["ts"])
	require.Equal(t, []any{}, meta["list"])

	// Original input must remain untouched.
	require.Equal(t, est, in.When.Location())
	require.Equal(t, est, in.PTime.Location())
	require.Nil(t, in.Items)
}

func TestOfHandlesRecursiveTypes(t *testing.T) {
	type node struct {
		When time.Time `json:"when"`
		Next *node     `json:"next"`
	}
	est := time.FixedZone("EST", -5*3600)
	n := &node{
		When: time.Date(2026, 12, 16, 8, 0, 0, 0, est),
		Next: &node{
			When: time.Date(2026, 12, 16, 9, 0, 0, 0, est),
		},
	}
	got := Of(n).(*node)
	require.Equal(t, time.UTC, got.When.Location())
	require.Equal(t, time.UTC, got.Next.When.Location())
	require.Equal(t, est, n.When.Location())
}

func TestOfZeroAllocsWhenAlreadyWireForm(t *testing.T) {
	type item struct {
		ID   string    `json:"id"`
		At   time.Time `json:"at"`
		Tags []string  `json:"tags"`
	}
	type page struct {
		Items []item `json:"items"`
		Count int    `json:"count"`
	}
	in := &page{
		Items: []item{
			{ID: "a", At: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC), Tags: []string{"x"}},
		},
		Count: 1,
	}
	// Warm the type plan cache.
	_ = Of(in)

	allocs := testing.AllocsPerRun(100, func() {
		out := Of(in)
		if out != in {
			t.Fatal("expected already-wire-form pointer to be returned without cloning")
		}
	})
	require.Zero(t, allocs)
}
