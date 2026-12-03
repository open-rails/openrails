package pgsession

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestInUTCReplacesTheDSNsZone(t *testing.T) {
	for _, dsn := range []string{
		"postgres://u@localhost/d?TimeZone=Europe/Berlin",
		"postgres://u@localhost/d?timezone=Europe/Berlin",
		"postgres://u@localhost/d?TIMEZONE=Europe/Berlin",
		"postgres://u@localhost/d",
	} {
		cfg, err := pgxpool.ParseConfig(dsn)
		require.NoError(t, err)
		require.Equal(t, map[string]string{"timezone": "UTC"}, InUTC(cfg).ConnConfig.RuntimeParams, dsn)
	}
}
