package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/open-rails/openrails/internal/merchantarchive"
	"github.com/open-rails/openrails/tools/internal/apisurface"
	"github.com/open-rails/openrails/tools/internal/contract"
	"github.com/open-rails/openrails/tools/internal/schemasnapshot"
)

// contracts checks, or rewrites, the Go API list, the schema lists and the
// files generated from the route catalog. The generated files come first: the
// Go API is read from the package they complete.
func contracts(ctx context.Context, write bool, dsn, clickHouse string) error {
	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer root.Close()
	if !write {
		if err := contract.Verify(root.FS()); err != nil {
			return err
		}
		surface, err := apisurface.Load(ctx, ".")
		if err != nil {
			return err
		}
		listed, err := root.ReadFile(apisurface.File)
		if err != nil {
			return err
		}
		if !bytes.Equal(listed, surface.Text()) {
			return apisurface.ErrStale
		}
		return errors.Join(schema(ctx, root, dsn, false), eventSchema(ctx, root, clickHouse, false))
	}
	files, err := contract.Files(root.FS())
	if err != nil {
		return err
	}
	for name, body := range files {
		if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
			return err
		}
		if err := root.WriteFile(name, body, 0o644); err != nil {
			return err
		}
	}
	surface, err := apisurface.Load(ctx, ".")
	if err != nil {
		return err
	}
	if err := root.MkdirAll("api", 0o755); err != nil {
		return err
	}
	if err := root.WriteFile(apisurface.File, surface.Text(), 0o644); err != nil {
		return err
	}
	return errors.Join(schema(ctx, root, dsn, true), eventSchema(ctx, root, clickHouse, true))
}

// eventSchema checks or rewrites api/clickhouse.txt. With no server it can
// only tell whether the list was taken from the migrations as they are now.
func eventSchema(ctx context.Context, root *os.Root, addr string, write bool) error {
	listed, err := root.ReadFile(schemasnapshot.ClickHouseFile)
	if err != nil && !write {
		return err
	}
	if addr == "" {
		return schemasnapshot.CheckClickHouseMigrations(listed)
	}
	applied, err := schemasnapshot.CaptureClickHouse(ctx, addr)
	if err != nil {
		return err
	}
	if write {
		return root.WriteFile(schemasnapshot.ClickHouseFile, applied, 0o644)
	}
	if !bytes.Equal(listed, applied) {
		return schemasnapshot.ErrClickHouseStale
	}
	return nil
}

// lintAPI checks the Go API's findings against the baseline. prune rewrites
// the baseline without its stale lines; it never adds one.
func lintAPI(prune bool) error {
	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer root.Close()
	surface, err := apisurface.Load(context.Background(), ".")
	if err != nil {
		return err
	}
	findings, err := surface.Lint()
	if err != nil {
		return err
	}
	baseline, err := root.ReadFile(apisurface.BaselineFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	kept, err := apisurface.Compare(findings, baseline)
	if prune && baseline != nil {
		if len(kept) == 0 {
			if err := root.Remove(apisurface.BaselineFile); err != nil {
				return err
			}
		} else if err := root.WriteFile(apisurface.BaselineFile, apisurface.Baseline(kept), 0o644); err != nil {
			return err
		}
		// Pruned: only findings the baseline never listed still fail.
		_, err = apisurface.Compare(findings, apisurface.Baseline(kept))
	}
	if err == nil {
		fmt.Printf("%s: %d findings left\n", apisurface.BaselineFile, len(kept))
	}
	return err
}

// schema checks or rewrites api/schema.txt. With no server it can only tell
// whether the list was taken from the migration files as they are now.
func schema(ctx context.Context, root *os.Root, dsn string, write bool) error {
	listed, err := root.ReadFile(schemasnapshot.File)
	if err != nil && !write {
		return err
	}
	if dsn == "" {
		if err := archiveInventory(listed); err != nil {
			return err
		}
		return schemasnapshot.CheckMigrations(listed)
	}
	applied, err := schemasnapshot.Capture(ctx, dsn)
	if err != nil {
		return err
	}
	if err := archiveInventory(applied); err != nil {
		return err
	}
	if write {
		return root.WriteFile(schemasnapshot.File, applied, 0o644)
	}
	if !bytes.Equal(listed, applied) {
		return schemasnapshot.ErrStale
	}
	return nil
}

var (
	schemaTable      = regexp.MustCompile(`(?m)^table billing\.(\w+)(?:\s|$)`)
	schemaColumn     = regexp.MustCompile(`^  column ("(?:[^"]|"")+"|\S+) (.+)$`)
	schemaForeignKey = regexp.MustCompile(`^  constraint \S+ FOREIGN KEY \(([^)]+)\) REFERENCES billing\.(\w+)\([^)]+\)(.*)$`)
)

// archiveInventory checks the schema snapshot against the merchant archive's
// exclusion, omission, and DAG invariants in internal/merchantarchive/schema.go.
func archiveInventory(schema []byte) error {
	if err := merchantarchive.CheckSchemaSnapshot(schemaSnapshot(schema)); err != nil {
		return fmt.Errorf("%s: %w", schemasnapshot.File, err)
	}
	return nil
}

// schemaSnapshot parses each billing table's columns and foreign keys from
// api/schema.txt.
func schemaSnapshot(schema []byte) []merchantarchive.SnapshotTable {
	var out []merchantarchive.SnapshotTable
	var cur *merchantarchive.SnapshotTable
	for line := range strings.SplitSeq(string(schema), "\n") {
		if m := schemaTable.FindStringSubmatch(line); m != nil {
			out = append(out, merchantarchive.SnapshotTable{Name: m[1]})
			cur = &out[len(out)-1]
			continue
		}
		if !strings.HasPrefix(line, "  ") {
			cur = nil
			continue
		}
		if cur == nil {
			continue
		}
		if m := schemaColumn.FindStringSubmatch(line); m != nil {
			name, rest := unquoteIdent(m[1]), m[2]
			typ := rest
			for _, marker := range []string{" COLLATE ", " NOT NULL", " GENERATED ", " DEFAULT "} {
				typ, _, _ = strings.Cut(typ, marker)
			}
			isIdentity := strings.Contains(rest, " AS IDENTITY")
			isGenerated := strings.Contains(rest, " GENERATED ") && !isIdentity
			cur.Columns = append(cur.Columns, merchantarchive.SnapshotColumn{
				Name:      name,
				Type:      typ,
				NotNull:   strings.Contains(rest, " NOT NULL"),
				HasDef:    strings.Contains(rest, " DEFAULT "),
				Generated: isGenerated,
				Identity:  isIdentity,
			})
			continue
		}
		if m := schemaForeignKey.FindStringSubmatch(line); m != nil {
			rawCols := strings.Split(m[1], ",")
			cols := make([]string, len(rawCols))
			for i, c := range rawCols {
				cols[i] = unquoteIdent(strings.TrimSpace(c))
			}
			cur.ForeignKeys = append(cur.ForeignKeys, merchantarchive.SnapshotForeignKey{
				Columns:    cols,
				RefTable:   m[2],
				Deferrable: strings.Contains(m[3], "DEFERRABLE"),
			})
		}
	}
	return out
}

func unquoteIdent(ident string) string {
	if strings.HasPrefix(ident, `"`) && strings.HasSuffix(ident, `"`) && len(ident) >= 2 {
		return strings.ReplaceAll(ident[1:len(ident)-1], `""`, `"`)
	}
	return ident
}
