package billing

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestHostEventIDPrefixes(t *testing.T) {
	u := uuid.New()
	id := HostEventID(u)
	require.Equal(t, "evt_"+u.String(), id.String())

	parsed, err := ParseHostEventID("evt_" + u.String())
	require.NoError(t, err)
	require.Equal(t, id, parsed)

	// Retained legacy hev_ rows within retention remain valid on parse.
	legacy, err := ParseHostEventID("hev_" + u.String())
	require.NoError(t, err)
	require.Equal(t, id, legacy)

	var unmarshaled HostEventID
	require.NoError(t, unmarshaled.UnmarshalText([]byte("hev_"+u.String())))
	require.Equal(t, id, unmarshaled)

	marshaled, err := unmarshaled.MarshalText()
	require.NoError(t, err)
	require.Equal(t, "evt_"+u.String(), string(marshaled))

	for _, bad := range []string{u.String(), "ntf_" + u.String(), "evt_not-a-uuid", "hev_not-a-uuid"} {
		_, err := ParseHostEventID(bad)
		require.Error(t, err, bad)
	}
}
