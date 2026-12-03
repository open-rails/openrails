package db

import (
	"time"

	"github.com/jackc/pgx/v5"
)

// pgx scans timestamptz into time.Local. Every statement OpenRails runs reads
// its instants in UTC instead, normalized here at the handles below, so a
// host's pool and its own queries are untouched.

// utcScanned puts the instants a successful scan wrote into dest in UTC.
func utcScanned(err error, dest []any) error {
	if err != nil {
		return err
	}
	for _, d := range dest {
		switch t := d.(type) {
		case *time.Time:
			*t = t.UTC()
		case **time.Time:
			if *t != nil {
				at := (**t).UTC()
				*t = &at
			}
		}
	}
	return nil
}

// utcRows scans its rows' instants in UTC.
type utcRows struct{ pgx.Rows }

func (r utcRows) Scan(dest ...any) error { return utcScanned(r.Rows.Scan(dest...), dest) }

// utcRow scans its row's instants in UTC.
type utcRow struct{ pgx.Row }

func (r utcRow) Scan(dest ...any) error { return utcScanned(r.Row.Scan(dest...), dest) }
