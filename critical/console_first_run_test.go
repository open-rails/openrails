//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
)

// The console the openrails binary serves, driven in Chromium
// (web/console/critical): a fresh server's first run.
func TestConsoleFirstRun(t *testing.T) {
	t.Run("OR-J01-S41/the-setup-link-creates-the-owner-then-the-first-merchant-and-asks-for-a-payment-provider", func(t *testing.T) {
		w, keys := consoleFirstRun(t, "first-run-owner-then-merchant-then-payment-provider")

		out, err := staffCLI(t, w, keys, nil, "merchants", "get", "first-shop").Output()
		require.NoError(t, err, string(out))
		var merchant billing.Merchant
		require.NoError(t, json.Unmarshal(out, &merchant))
		require.Equal(t, "first-shop", merchant.Slug)
		require.Equal(t, billing.MerchantActive, merchant.Status)
		require.Empty(t, merchant.RailsArmed, "nothing is armed until the operator declares a PSP")
		listing, err := staffCLI(t, w, keys, nil, "merchant", "controls", "--merchant", "first-shop").Output()
		require.NoError(t, err, string(listing))
		require.Regexp(t, `first-shop\s+readonly\s+disarmed`, string(listing), "the console's merchant writes nothing until an operator turns writes on")
	})
	t.Run("OR-J01-S42/a-reload-shows-the-console-frame-while-the-session-restores-then-fills-it", func(t *testing.T) {
		consoleFirstRun(t, "reload-shows-the-frame-while-the-session-restores")
	})
	t.Run("OR-J01-S43/the-console-has-one-merchant-switcher-and-signs-out-from-its-profile-menu", func(t *testing.T) {
		consoleFirstRun(t, "one-merchant-switcher-and-the-profile-menu")
	})
	t.Run("OR-J01-S61/the-team-is-the-merchants-with-preset-roles-and-server-operators-are-apart", func(t *testing.T) {
		consoleFirstRun(t, "the-team-is-the-merchants-and-server-operators-are-apart")
	})
	t.Run("OR-J01-S72/the-owner-opens-and-acknowledges-the-deployments-incident-without-a-merchant", func(t *testing.T) {
		// A gap only a person resolves: the server's own checks would close
		// a condition-resolved incident before the browser opened it.
		var database *db.DB
		var deployment billing.IncidentID
		consoleFirstRunAfter(t, func(w *world) {
			database = incidentDB(t, w)
			row, err := incidents.Raise(t.Context(), database.GenDirectory(), incidents.Incident{Type: incidents.UsageRollupGap, Merchant: uuid.Nil,
				Action: "restore the missing usage window", Evidence: []byte(`{"window_start":"2026-12-01T00:00:00Z"}`)})
			require.NoError(t, err)
			deployment = billing.IncidentID(row.ID)
		}, "the-owner-opens-the-deployments-incidents")
		row, err := database.GenDirectory().GetIncident(t.Context(), gen.GetIncidentParams{ID: deployment.UUID()})
		require.NoError(t, err)
		require.NotNil(t, row.AcknowledgedBy, "the owner acknowledged it from the Deployment area")
	})
}

// consoleFirstRun starts a fresh server and runs browser cases that begin
// with its setup link.
func consoleFirstRun(t *testing.T, cases ...string) (*world, string) {
	t.Helper()
	return consoleFirstRunAfter(t, nil, cases...)
}

// consoleFirstRunAfter is consoleFirstRun with prepare run on the migrated
// database before the browser opens.
func consoleFirstRunAfter(t *testing.T, prepare func(*world), cases ...string) (*world, string) {
	t.Helper()
	w := bareWorld(t)
	keys := staffKeys(t)
	base, log, _ := runServerAt(t, w, keys, true)
	s := &staffServer{base: base, log: log}
	eventually(t, func() bool { return strings.Contains(log.String(), "OpenRails background work running") }, 90*time.Second, 200*time.Millisecond, "the server starts its background work: %s", log)
	links := s.setupLinks()
	require.Len(t, links, 1, "a fresh server logs one setup link: %s", log)
	require.True(t, strings.HasPrefix(links[0], base+"/admin/setup#token="), links[0])
	if prepare != nil {
		prepare(w)
	}

	directory, err := filepath.Abs("../web/console")
	require.NoError(t, err)
	playwright(t, directory, "playwright.config.ts", []string{"OPENRAILS_BROWSER_URL=" + base, "OPENRAILS_SETUP_LINK=" + links[0]}, cases...)
	return w, keys
}

// bareWorld is a schema nothing has touched: a fresh server's database. The
// server migrates it.
func bareWorld(t *testing.T) *world {
	t.Helper()
	dsn := os.Getenv("OPENRAILS_CRITICAL_DSN")
	require.NotEmpty(t, dsn, "OPENRAILS_CRITICAL_DSN must name a disposable PostgreSQL database")
	pool, err := pgxpool.New(t.Context(), dsn)
	require.NoError(t, err)
	w := &world{pool: pool, schema: criticalSchema()}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema}.Sanitize()+", "+pgx.Identifier{w.schema + "_river"}.Sanitize()+" CASCADE")
		require.NoError(t, err)
		pool.Close()
	})
	return w
}
