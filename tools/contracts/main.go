// Command contracts checks, or rewrites, everything generated from the code:
//
//	go -C tools run ./contracts [-write] [-dsn URL] [-clickhouse ADDR]
//	    the Go API list (api/go.txt), the schema lists (api/schema.txt,
//	    api/clickhouse.txt) and the files generated from the route catalog
//	go -C tools run ./contracts lint [-prune]       the Go API's conventions
//	go -C tools run ./contracts docs [-write]       the documentation
//	go -C tools run ./contracts proof -ref REV      the migrations build what REV's build
//	go -C tools run ./contracts sqlc-db             the database sqlc vet prepares against
//	go -C tools run ./contracts released            the latest release's migrations are unchanged
//	go -C tools run ./contracts upgrade [-from REV]  the migrations upgrade REV's databases (default: the latest release) to a fresh build's
//
// A schema list is read from a disposable server: -dsn (or OPENRAILS_E2E_DSN)
// names a PostgreSQL 18, -clickhouse a ClickHouse. Without one it is only
// checked against the migration files, and -write refuses to leave it behind
// them.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/open-rails/openrails/tools/internal/schemasnapshot"
)

func main() {
	ctx := context.Background()
	if err := chdirRoot(ctx); err != nil {
		fail(err)
	}
	command := "contracts"
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		command = os.Args[1]
		os.Args = os.Args[1:]
	}
	flags := flag.NewFlagSet(command, flag.ExitOnError)
	var write bool
	var err error
	switch command {
	case "contracts":
		flags.BoolVar(&write, "write", false, "rewrite instead of checking")
		dsn := flags.String("dsn", os.Getenv(schemasnapshot.DSNEnv), "disposable PostgreSQL server the schema list is read from")
		clickHouse := flags.String("clickhouse", "", "disposable ClickHouse server (host:port or clickhouse:// DSN) the event store's list is read from")
		flags.Parse(os.Args[1:])
		err = contracts(ctx, write, strings.TrimSpace(*dsn), strings.TrimSpace(*clickHouse))
	case "lint":
		prune := flags.Bool("prune", false, "drop the baseline lines that match nothing")
		flags.Parse(os.Args[1:])
		err = lintAPI(*prune)
	case "docs":
		flags.BoolVar(&write, "write", false, "rewrite tagged fences from their examples/ regions")
		inventory := flags.Bool("inventory", false, "list the Go identifiers docs/guide.md references")
		flags.Parse(os.Args[1:])
		err = docs(ctx, ".", write, *inventory)
	case "proof":
		ref := flags.String("ref", "", "revision whose migration chain is the reference")
		dsn := flags.String("dsn", os.Getenv(schemasnapshot.DSNEnv), "disposable PostgreSQL 18 server whose role may create databases")
		keep := flags.String("keep", "", "directory to keep the dumps in")
		dumpCommand := flags.String("pg-dump", "pg_dump", "the pg_dump 18 command, split on spaces; CI runs the server container's")
		flags.Parse(os.Args[1:])
		if pgDump = strings.Fields(*dumpCommand); len(pgDump) == 0 {
			pgDump = []string{"pg_dump"}
		}
		err = proof(ctx, *ref, strings.TrimSpace(*dsn), *keep)
	case "sqlc-db":
		admin := os.Getenv("SQLC_ADMIN_DATABASE_URL")
		if admin == "" {
			admin = "postgres://app:app_password@127.0.0.1:5434/openrails_db?sslmode=disable"
		}
		dsn := flags.String("dsn", admin, "PostgreSQL server the vet database is created on (default: $SQLC_ADMIN_DATABASE_URL, else the Compose server)")
		flags.Parse(os.Args[1:])
		err = sqlcDB(ctx, *dsn)
	case "released":
		flags.Parse(os.Args[1:])
		err = released(ctx)
	case "upgrade":
		from := flags.String("from", "", "revision whose migrations build the databases upgraded (default: the latest release)")
		dsn := flags.String("dsn", os.Getenv(schemasnapshot.DSNEnv), "disposable PostgreSQL 18 server whose role may create databases")
		clickHouse := flags.String("clickhouse", "", "disposable ClickHouse server (host:port or clickhouse:// DSN)")
		dumpCommand := flags.String("pg-dump", "pg_dump", "the pg_dump 18 command, split on spaces; CI runs the server container's")
		flags.Parse(os.Args[1:])
		if pgDump = strings.Fields(*dumpCommand); len(pgDump) == 0 {
			pgDump = []string{"pg_dump"}
		}
		err = upgrade(ctx, *from, strings.TrimSpace(*dsn), strings.TrimSpace(*clickHouse))
	default:
		err = fmt.Errorf("unknown command %q: contracts, lint, docs, proof, sqlc-db, released or upgrade", command)
	}
	if err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "contracts:", err)
	os.Exit(1)
}

// chdirRoot moves to the repository's top level, where every path here starts.
func chdirRoot(ctx context.Context) error {
	top, err := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return fmt.Errorf("not in a checkout: %w", err)
	}
	return os.Chdir(strings.TrimSpace(string(top)))
}
