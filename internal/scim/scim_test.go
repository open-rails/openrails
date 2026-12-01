package scim

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseUserIgnoresMeta(t *testing.T) {
	for _, modified := range []string{"not-a-time", "9999-01-01T00:00:00Z"} {
		t.Run(modified, func(t *testing.T) {
			in, err := parseUser(attrs{"username": "kept", "meta": map[string]any{"lastModified": modified}})
			require.Nil(t, err)
			require.Equal(t, "kept", in.contact.userName)
		})
	}
}
