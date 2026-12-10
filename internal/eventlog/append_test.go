package eventlog

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAppendEventLogEventsQueryInvariants(t *testing.T) {
	sqlBytes, err := os.ReadFile("../db/queries/event_log.sql")
	require.NoError(t, err)
	sql := string(sqlBytes)

	require.NotContains(t, sql, "hev_", "pre-v1.0 hev_ dedupe shim must be removed")
	require.NotContains(t, sql, "regexp_replace", "pre-v1.0 regexp_replace shim must be removed")
	require.Contains(t, sql, "-- name: AppendEventLogEvents :exec")
	require.Contains(t, sql, "WITH ORDINALITY")
	require.Contains(t, sql, "row_number() OVER (ORDER BY i.ord) AS seq")
	require.Contains(t, sql, "SET position = st.position + sm.added")
	require.Contains(t, sql, "b.base_position + f.seq")
	require.Contains(t, sql, "b.base_recorded_at + ((f.seq - 1) * interval '1 microsecond')")
}
