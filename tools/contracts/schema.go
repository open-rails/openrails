package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/mod/semver"

	"github.com/open-rails/openrails/internal/migrate"
)

// sqlcVetDB is the database sqlc vet prepares every query against.
const sqlcVetDB = "openrails_sqlc_vet"

// sqlcDB recreates sqlcVetDB on admin's server from this build's migrations,
// never from a drifted volume, and prints its URL.
func sqlcDB(ctx context.Context, admin string) error {
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	name := pgx.Identifier{sqlcVetDB}.Sanitize()
	if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		return err
	}
	target, err := url.Parse(admin)
	if err != nil {
		return err
	}
	target.Path = "/" + sqlcVetDB
	pool, err := pgxpool.New(ctx, target.String())
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := migrate.Apply(ctx, pool, migrate.Options{Logger: slog.New(slog.NewTextHandler(os.Stderr, nil))}); err != nil {
		return err
	}
	fmt.Println(target.String())
	return nil
}

// baseline is the first release whose migrations never change: from it a
// schema change is a new migration, applied in place.
// Owner decision (2026-12-15): compacted migrations 0001..0010 into a single
// pre-launch 0001_schema.up.sql baseline. v0.296.2 was released from master
// on the earlier chain, so the RC baseline is its own release, v0.296.3.
const baseline = "v0.296.3"

// latestRelease is the newest release tag on origin, fetched, or "" when none
// is baseline or later.
func latestRelease(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "ls-remote", "--tags", "--refs", "origin", "refs/tags/v*").Output()
	if err != nil {
		return "", fmt.Errorf("git ls-remote: %w", err)
	}
	latest := ""
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		tag := strings.TrimPrefix(line[strings.LastIndexByte(line, '\t')+1:], "refs/tags/")
		if semver.Canonical(tag) == tag && semver.Prerelease(tag) == "" && semver.Compare(tag, latest) > 0 {
			latest = tag
		}
	}
	if semver.Compare(latest, baseline) < 0 {
		return "", nil
	}
	if err := exec.CommandContext(ctx, "git", "fetch", "--quiet", "--no-tags", "--depth=1", "origin", "refs/tags/"+latest+":refs/tags/"+latest).Run(); err != nil {
		return "", fmt.Errorf("fetch %s: %w", latest, err)
	}
	return latest, nil
}

// released checks that every migration file the latest release shipped,
// PostgreSQL's and the event store's, is unchanged: a schema change is a new
// migration.
func released(ctx context.Context) error {
	latest, err := latestRelease(ctx)
	if err != nil {
		return err
	}
	if latest == "" {
		fmt.Printf("No release from %s on; nothing to compare.\n", baseline)
		return nil
	}
	// Added files are new migrations; anything else touches a released one.
	changed, err := exec.CommandContext(ctx, "git", "diff", "--name-only", "--diff-filter=a", latest, "HEAD", "--", migrations, storeMigrations).Output()
	if err != nil {
		return err
	}
	if len(changed) > 0 {
		return fmt.Errorf("released migrations are immutable; add a new migration. Changed since %s:\n%s", latest, changed)
	}
	fmt.Printf("The migrations released in %s are unchanged.\n", latest)
	return nil
}
