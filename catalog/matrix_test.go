package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEncodeAndParseMatrixCellKey(t *testing.T) {
	t.Run("round-trip valid keys", func(t *testing.T) {
		cases := []struct {
			name   string
			values []string
			want   string
		}{
			{name: "1D plain", values: []string{"gpt-4o"}, want: "gpt-4o"},
			{name: "2D plain", values: []string{"gpt-4o", "us-east"}, want: "gpt-4o|us-east"},
			{name: "3D plain", values: []string{"gpt-4o", "us-east", "batch"}, want: "gpt-4o|us-east|batch"},
			{name: "wildcards", values: []string{"gpt-4o", MatrixWildcard, "batch"}, want: "gpt-4o|*|batch"},
			{name: "escape pipe", values: []string{"a|b", "c"}, want: `a\|b|c`},
			{name: "escape backslash", values: []string{`a\b`, `c\d`}, want: `a\\b|c\\d`},
			{name: "escape backslash before pipe", values: []string{`a\|b`, `x`}, want: `a\\\|b|x`},
			{name: "escape trailing backslash", values: []string{`end\`, `start`}, want: `end\\|start`},
			{name: "1D escaped", values: []string{`foo|bar\baz`}, want: `foo\|bar\\baz`},
			{name: "utf8 values", values: []string{"café", "東京"}, want: "café|東京"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				encoded := EncodeMatrixCellKey(tc.values...)
				require.Equal(t, tc.want, encoded)
				parsed, err := ParseMatrixCellKey(encoded, len(tc.values))
				require.NoError(t, err)
				require.Equal(t, tc.values, parsed)
			})
		}
	})

	t.Run("reject invalid keys", func(t *testing.T) {
		cases := []struct {
			name string
			key  string
			dims int
		}{
			{name: "zero dims", key: "a", dims: 0},
			{name: "negative dims", key: "a", dims: -1},
			{name: "empty key", key: "", dims: 1},
			{name: "leading separator", key: "|us-east", dims: 2},
			{name: "trailing separator", key: "gpt-4o|", dims: 2},
			{name: "middle empty segment", key: "gpt-4o||batch", dims: 3},
			{name: "trailing lone backslash", key: `gpt-4o\`, dims: 1},
			{name: "trailing lone backslash after pair", key: `gpt-4o|us\`, dims: 2},
			{name: "invalid escape letter", key: `gpt-4o\n`, dims: 1},
			{name: "invalid escape wildcard", key: `gpt-4o|\*`, dims: 2},
			{name: "too few dimensions", key: "gpt-4o", dims: 2},
			{name: "too many dimensions", key: "gpt-4o|us-east", dims: 1},
			{name: "escaped pipe counts as one dim", key: `a\|b`, dims: 2},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ParseMatrixCellKey(tc.key, tc.dims)
				require.Error(t, err)
			})
		}
	})
}

func TestMatchMatrixCell(t *testing.T) {
	t.Run("exact and 1D wildcard", func(t *testing.T) {
		cells := map[string]int{
			"gpt-4o": 10,
			"*":      99,
		}
		key, val, ok := MatchMatrixCell(cells, []string{"gpt-4o"})
		require.True(t, ok)
		require.Equal(t, "gpt-4o", key)
		require.Equal(t, 10, val)

		key, val, ok = MatchMatrixCell(cells, []string{"claude"})
		require.True(t, ok)
		require.Equal(t, "*", key)
		require.Equal(t, 99, val)
	})

	t.Run("2D precedence and left-to-right tie break", func(t *testing.T) {
		// Exact beats 1-wildcard; dim0-exact beats dim1-exact; 1-wildcard beats all-wildcard.
		cells := map[string]string{
			"gpt-4o|us-east": "exact",
			"gpt-4o|*":       "model-only",
			"*|us-east":      "region-only",
			"*|*":            "default",
		}
		key, val, ok := MatchMatrixCell(cells, []string{"gpt-4o", "us-east"})
		require.True(t, ok)
		require.Equal(t, "gpt-4o|us-east", key)
		require.Equal(t, "exact", val)

		// Both "gpt-4o|*" and "*|us-east" have popcount 1; earlier exact dim (model) wins.
		delete(cells, "gpt-4o|us-east")
		key, val, ok = MatchMatrixCell(cells, []string{"gpt-4o", "us-east"})
		require.True(t, ok)
		require.Equal(t, "gpt-4o|*", key)
		require.Equal(t, "model-only", val)

		// Without "gpt-4o|*", "*|us-east" matches.
		delete(cells, "gpt-4o|*")
		key, val, ok = MatchMatrixCell(cells, []string{"gpt-4o", "us-east"})
		require.True(t, ok)
		require.Equal(t, "*|us-east", key)
		require.Equal(t, "region-only", val)

		// Fallback to all-wildcard.
		key, val, ok = MatchMatrixCell(cells, []string{"claude", "eu-west"})
		require.True(t, ok)
		require.Equal(t, "*|*", key)
		require.Equal(t, "default", val)
	})

	t.Run("3D popcount and bitmask tie-breaking order", func(t *testing.T) {
		// Expected precedence order for (a, b, c):
		// popcount 3: a|b|c
		// popcount 2: a|b|* (0b110=6) > a|*|c (0b101=5) > *|b|c (0b011=3)
		// popcount 1: a|*|* (0b100=4) > *|b|* (0b010=2) > *|*|c (0b001=1)
		// popcount 0: *|*|* (0b000=0)
		expectedOrder := []string{
			"a|b|c",
			"a|b|*",
			"a|*|c",
			"*|b|c",
			"a|*|*",
			"*|b|*",
			"*|*|c",
			"*|*|*",
		}
		cells := make(map[string]int, len(expectedOrder))
		for i, k := range expectedOrder {
			cells[k] = i
		}
		for i, wantKey := range expectedOrder {
			key, val, ok := MatchMatrixCell(cells, []string{"a", "b", "c"})
			require.True(t, ok, "step %d", i)
			require.Equal(t, wantKey, key, "step %d", i)
			require.Equal(t, i, val, "step %d", i)
			delete(cells, wantKey)
		}
		_, _, ok := MatchMatrixCell(cells, []string{"a", "b", "c"})
		require.False(t, ok)
	})

	t.Run("escaped special chars and empty event dimension value", func(t *testing.T) {
		cells := map[string]int{
			EncodeMatrixCellKey("a|b", `c\d`): 1,
			EncodeMatrixCellKey("a|b", "*"):   2,
		}
		key, val, ok := MatchMatrixCell(cells, []string{"a|b", `c\d`})
		require.True(t, ok)
		require.Equal(t, `a\|b|c\\d`, key)
		require.Equal(t, 1, val)

		// Missing second dimension falls back to wildcard.
		key, val, ok = MatchMatrixCell(cells, []string{"a|b", ""})
		require.True(t, ok)
		require.Equal(t, `a\|b|*`, key)
		require.Equal(t, 2, val)
	})

	t.Run("max 8 dimensions and bounds", func(t *testing.T) {
		vals := []string{"d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8"}
		cells := map[string]int{
			"d1|*|*|*|*|*|*|*": 8,
		}
		key, val, ok := MatchMatrixCell(cells, vals)
		require.True(t, ok)
		require.Equal(t, "d1|*|*|*|*|*|*|*", key)
		require.Equal(t, 8, val)

		// Empty values or > MaxMatrixDimensions never match.
		_, _, ok = MatchMatrixCell(cells, nil)
		require.False(t, ok)
		_, _, ok = MatchMatrixCell(cells, append(vals, "d9"))
		require.False(t, ok)
	})
}

func TestMatrixDocumentRenamedDimensionRefused(t *testing.T) {
	doc := `schema_version: 1
meters:
  tokens: {event_type: chat, value_property: tokens, aggregation: sum, dimensions: {model: model}}
products:
  api:
    display_name: API
    prices:
      tokens:
        kind: metered
        metered:
          meter: tokens
          pricing:
            model: per_unit
            per_unit: {matrix: {dimension: model, cells: {small: {unit_amount: 0.002 USD}}}}
`
	_, err := ParseApplicationYAML([]byte(doc))
	require.ErrorContains(t, err, `field "dimension" was renamed "dimensions"`)
}
