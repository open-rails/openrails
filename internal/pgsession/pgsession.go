// Package pgsession dials a PostgreSQL session of its own from a pool
// configuration, for what a transaction pooler cannot carry: LISTEN and
// session advisory locks; and pins the sessions OpenRails opens to UTC.
package pgsession

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Dial connects with cfg's connection settings and its BeforeConnect and
// AfterConnect hooks. cfg must reach PostgreSQL directly. The caller closes
// the connection.
func Dial(ctx context.Context, cfg *pgxpool.Config) (*pgx.Conn, error) {
	connConfig := cfg.ConnConfig.Copy()
	if cfg.BeforeConnect != nil {
		if err := cfg.BeforeConnect(ctx, connConfig); err != nil {
			return nil, err
		}
	}
	conn, err := pgx.ConnectConfig(ctx, connConfig)
	if err != nil {
		return nil, err
	}
	if cfg.AfterConnect != nil {
		if err := cfg.AfterConnect(ctx, conn); err != nil {
			_ = conn.Close(context.WithoutCancel(ctx))
			return nil, err
		}
	}
	return conn, nil
}

// InUTC pins cfg's sessions to UTC, the zone OpenRails' SQL reads days, weeks
// and rendered instants in, replacing a zone the DSN set under any spelling
// (TimeZone=). It returns cfg.
func InUTC(cfg *pgxpool.Config) *pgxpool.Config {
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	for key := range cfg.ConnConfig.RuntimeParams {
		if strings.EqualFold(key, "timezone") {
			delete(cfg.ConnConfig.RuntimeParams, key)
		}
	}
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	return cfg
}
