package handlers

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestETagMatches(t *testing.T) {
	const etag = `"abcdef0123456789"`

	cases := []struct {
		name   string
		values []string
		want   bool
	}{
		{"empty header", nil, false},
		{"exact match", []string{etag}, true},
		{"weak validator match", []string{"W/" + etag}, true},
		{"comma list with weak match", []string{`"other", W/` + etag + `, "third"`}, true},
		{"multiple header lines", []string{`"other"`, `"second", ` + etag}, true},
		{"wildcard star", []string{"*"}, true},
		{"wildcard in list", []string{`"other", *`}, true},
		{"non-matching etag", []string{`"different"`}, false},
		{"non-matching weak etag", []string{`W/"different"`}, false},
		{"unquoted mismatch", []string{"abcdef0123456789"}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, etagMatches(tc.values, etag))
		})
	}
}
