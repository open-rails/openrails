package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/sqlschema"
	"github.com/open-rails/openrails/tools/internal/schemasnapshot"
)

// upgrade proves that a database from's migrations built, then migrated by
// the working tree's, is what the working tree's build fresh: OpenRails'
// schema by pg_dump, in the default schema and another, and the event store's
// ledger and table definitions. from is the latest release when empty.
func upgrade(ctx context.Context, from, dsn, clickHouse string) error {
	if dsn == "" {
		return fmt.Errorf("upgrade: -dsn or %s must name a disposable PostgreSQL server", schemasnapshot.DSNEnv)
	}
	if clickHouse == "" {
		return fmt.Errorf("upgrade: -clickhouse must name a disposable ClickHouse server")
	}
	if from == "" {
		latest, err := latestRelease(ctx)
		if err != nil {
			return err
		}
		if latest == "" {
			fmt.Printf("No release from %s on; nothing to upgrade.\n", baseline)
			return nil
		}
		from = latest
	}
	out, done, err := dumpDir("")
	if err != nil {
		return err
	}
	defer done()

	old, n, err := chainAt(ctx, from, migrations, ".up.sql")
	if err != nil {
		return err
	}
	tree := os.DirFS(migrations)
	fmt.Printf("%s: %s's %d files, then the working tree's, against the working tree's\n", migrations, from, n)
	for _, schema := range []string{sqlschema.Authored, otherSchema} {
		want, err := dump(ctx, dsn, schema, tree)
		if err != nil {
			return fmt.Errorf("working tree in %s: %w", schema, err)
		}
		got, err := dump(ctx, dsn, schema, old, tree)
		if err != nil {
			return fmt.Errorf("%s, then the working tree, in %s: %w", from, schema, err)
		}
		if err := same(ctx, out, "schema "+schema, want, got); err != nil {
			return err
		}
	}

	old, n, err = chainAt(ctx, from, storeMigrations, ".sql")
	if err != nil {
		return err
	}
	tree = os.DirFS(storeMigrations)
	fmt.Printf("%s: %s's %d files, then the working tree's, against the working tree's\n", storeMigrations, from, n)
	conn, err := schemasnapshot.OpenClickHouse(clickHouse)
	if err != nil {
		return err
	}
	defer conn.Close()
	want, err := storeDump(ctx, conn, tree)
	if err != nil {
		return fmt.Errorf("working tree's event store: %w", err)
	}
	got, err := storeDump(ctx, conn, old, tree)
	if err != nil {
		return fmt.Errorf("%s's event store, then the working tree's: %w", from, err)
	}
	return same(ctx, out, "event store", want, got)
}

// storeDump migrates a scratch ClickHouse database with each chain in turn and
// returns its ledger and its tables' definitions, without its name or the
// store's identity.
func storeDump(ctx context.Context, conn driver.Conn, chains ...fs.FS) ([]byte, error) {
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	database := "upgrade_" + hex.EncodeToString(suffix[:])
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = conn.Exec(ctx, "DROP DATABASE IF EXISTS `"+database+"` SYNC")
	}()
	for _, chain := range chains {
		if err := eventstore.Migrate(ctx, conn, database, eventstore.Options{Chain: chain, Logger: slog.New(slog.DiscardHandler)}); err != nil {
			return nil, err
		}
	}
	var out bytes.Buffer
	read := func(query string, args ...any) error {
		rows, err := conn.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			out.WriteString(strings.ReplaceAll(line, database, "{database}") + "\n")
		}
		return rows.Err()
	}
	if err := read("SELECT concat('migration ', name, ' sha256:', checksum) FROM `" + database + "`.schema_migrations FINAL ORDER BY version"); err != nil {
		return nil, err
	}
	if err := read("SELECT create_table_query FROM system.tables WHERE database = ? AND name != 'store' ORDER BY name", database); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
