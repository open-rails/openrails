//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/destructive"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantbootstrap"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/retention"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/stretchr/testify/require"
)

// Every scenario owns its schemas and server. SQL below is fixture lifecycle,
// never an alternate business API or an oracle for application behavior.
type world struct {
	pool   *pgxpool.Pool
	schema string
	clock  *businessClock
	engine *embedded.Engine
	alpha  *openrails.Client
	beta   *openrails.Client
	cfg    embedded.Config
	deps   embedded.Deps
	// posture is the declared merchants' write posture once the engine is
	// up, with destructive actions disarmed: readonly unless a scenario sets
	// full (fullWrites) or limited. Empty (asCreated) leaves them as OpenRails
	// creates a merchant.
	posture string
	// limits changes the destructive-action limits of every engine the world
	// starts, so a scenario trips or clears a hold in a few actions.
	limits func(*destructive.Limits)
	// skipInvariants disables automatic end-of-test DB invariant checks for
	// fault-injection scenarios that intentionally leave malformed rows behind.
	skipInvariants bool
}

// criticalSchema is a fresh schema name short enough for its River schema,
// <schema>_river, to be a valid one too.
func criticalSchema() string {
	return "critical_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:30]
}

// applyAllowances sets the world's destructive-action limits on its engine.
func (w *world) applyAllowances() {
	if w.limits == nil {
		return
	}
	l := destructive.DefaultLimits
	w.limits(&l)
	internalengine.Graph(w.engine).Runtime.DestructiveAdmissions.SetLimits(l)
}

// setLimits applies destructive-action limits now, after setup they must not
// refuse.
func (w *world) setLimits(limits func(*destructive.Limits)) {
	w.limits = limits
	w.applyAllowances()
}

// flat is a quota of n whatever the scope's active customers.
func flat(n int64) destructive.Quota { return destructive.Quota{Floor: n, Per: 1 << 30} }

// merchantHourly limits each merchant to n destructive actions an hour.
func merchantHourly(n int64) func(*world) {
	return func(w *world) { w.limits = func(l *destructive.Limits) { l.Merchant.Hour = flat(n) } }
}

func newWorld(t *testing.T, configure ...func(*world)) *world {
	t.Helper()
	dsn := os.Getenv("OPENRAILS_CRITICAL_DSN")
	require.NotEmpty(t, dsn, "OPENRAILS_CRITICAL_DSN must name a disposable PostgreSQL database; critical scenarios never skip")
	pc, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	pc.MaxConns = 16
	// Instants a scenario reads back compare in UTC, as the engine's do.
	pc.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
		conn.TypeMap().RegisterType(&pgtype.Type{Name: "timestamptz", OID: pgtype.TimestamptzOID, Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC}})
		return nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), pc)
	require.NoError(t, err)
	require.NoError(t, pool.Ping(t.Context()))
	w := &world{pool: pool, schema: criticalSchema(), clock: newBusinessClock(t), posture: "readonly"}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{w.schema}.Sanitize()+", "+pgx.Identifier{w.schema + "_river"}.Sanitize()+" CASCADE")
		require.NoError(t, err)
		if w.deps.Postgres != pool {
			w.deps.Postgres.Close()
		}
		pool.Close()
	})
	w.cfg = embedded.Config{
		Database: billing.DatabaseConfig{Schema: w.schema},
		Merchants: []billing.MerchantDeclaration{
			// Wallets hold a merchant's own units: every world's merchants
			// declare walletUnit.
			{MerchantDocument: billing.MerchantDocument{Slug: "alpha", DisplayName: "Alpha", MerchantSettings: billing.MerchantSettings{PricingUnits: []billing.PricingUnit{creditsUnit}}}},
			{MerchantDocument: billing.MerchantDocument{Slug: "beta", DisplayName: "Beta", MerchantSettings: billing.MerchantSettings{PricingUnits: []billing.PricingUnit{creditsUnit}}}},
		},
	}
	w.deps = embedded.Deps{Postgres: pool, Clock: w.clock, FXTransport: fixedFX(t), ClickHouse: criticalClickHouse(t, w.schema)}
	w.cfg.ClickHouse.Database = w.schema
	for _, change := range configure {
		change(w)
	}
	// Worlds wired with test seams cannot declare live PSPs; default their
	// test merchants to the test environment unless a scenario explicitly sets
	// an environment or declares a live PSP.
	if worldHasTestSeams(w.deps) {
		for i := range w.cfg.Merchants {
			m := &w.cfg.Merchants[i]
			if m.Environment == "" && !declaresLivePSP(m.PSPs) {
				m.Environment = billing.MerchantEnvironmentTest
			}
		}
	}
	// A configure that rebuilt alpha's or beta's declaration (a Vault
	// world's slug-only one) keeps walletUnit.
	for i := range w.cfg.Merchants {
		if m := &w.cfg.Merchants[i]; (m.Slug == "alpha" || m.Slug == "beta") && len(m.PricingUnits) == 0 {
			m.PricingUnits = []billing.PricingUnit{creditsUnit}
		}
	}
	// Where Vault holds merchant configuration a declaration names only its
	// slug: its units are written to Vault once the engine runs.
	vaultUnits := map[string][]billing.PricingUnit{}
	if w.cfg.Vault.KVMount != "" {
		for i := range w.cfg.Merchants {
			if units := w.cfg.Merchants[i].PricingUnits; len(units) > 0 {
				vaultUnits[merchantSelector(w.cfg.Merchants[i])] = units
			}
			w.cfg.Merchants[i].PricingUnits = nil
		}
	}
	w.deps.Logger = census.logger(w.deps.Logger)
	w.engine, err = embedded.New(t.Context(), w.cfg, w.deps)
	require.NoError(t, err)
	w.applyAllowances()
	t.Cleanup(func() {
		if !t.Failed() && !w.skipInvariants {
			assertWorldInvariants(t, w)
		}
	})
	t.Cleanup(func() { require.NoError(t, w.engine.Close(context.Background())) })
	w.alpha, err = declaredMerchant(w.engine, "alpha")
	require.NoError(t, err)
	w.beta, err = declaredMerchant(w.engine, "beta")
	require.NoError(t, err)
	// A mount named without a Vault client holds nothing.
	if w.deps.Vault != nil {
		for _, slug := range slices.Sorted(maps.Keys(vaultUnits)) {
			id, err := w.engine.DeclaredMerchant(slug)
			require.NoError(t, err)
			holdUnitsInVault(t, w, id, vaultUnits[slug])
		}
	}
	if w.posture != "" {
		// The fixture's merchants bill at once: writes at the world's posture.
		// Scenarios build their catalogs through the catalog routes, as the
		// dashboard; one that applies a document makes its catalog come from a
		// file.
		for _, id := range declaredMerchants(w) {
			setControl(t, w, "catalog_source", "dashboard", id)
		}
		setWritePosture(t, w, w.posture, declaredMerchants(w)...)
	}
	for _, id := range declaredMerchants(w) {
		worldsByMerchant.Store(id, w)
		t.Cleanup(func() { worldsByMerchant.Delete(id) })
	}
	return w
}

// holdUnitsInVault writes units into the merchant's Vault document as its
// operator would, outside OpenRails: no edit is admitted or recorded as an
// actor's. The reload that serves them records the document as Vault's, as a
// file world's start records its declaration as the file's.
func holdUnitsInVault(t *testing.T, w *world, id billing.MerchantID, units []billing.PricingUnit) {
	t.Helper()
	cache := internalengine.Graph(w.engine).Runtime.MerchantConfig
	source, ok := cache.Source().(*merchantdocs.VaultSource)
	require.True(t, ok, "Vault holds the merchants' configuration")
	ctx := merchant.WithID(t.Context(), id)
	held, err := cache.Reload(ctx, id)
	require.NoError(t, err)
	doc := held.Merchant.Value
	doc.PricingUnits = units
	_, err = source.PutMerchant(ctx, id, doc, held.Merchant.Revision)
	require.NoError(t, err)
	served, err := cache.Reload(ctx, id)
	require.NoError(t, err)
	require.NotContains(t, served.Rejected, merchantdocs.MerchantDoc)
	require.Len(t, served.Merchant.Value.PricingUnits, len(units), "Vault serves %s's units", id)
}

// worldsByMerchant finds a fixture's world from one of its merchants.
var worldsByMerchant sync.Map

// declare makes what doc declares part of the merchant's catalog, as fixture
// setup: the document applied is the catalog's own (GetCatalogDocument) with
// doc's declarations in place of theirs, and the catalog comes from a file
// for the apply only.
func declare(t *testing.T, client *openrails.Client, doc *catalog.Application) (*billing.CatalogApplicationReceipt, error) {
	t.Helper()
	found, ok := worldsByMerchant.Load(client.MerchantID())
	require.True(t, ok, "no world runs merchant %s", client.MerchantID())
	w := found.(*world)
	table := pgx.Identifier{w.schema, "merchants"}.Sanitize()
	var source string
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT catalog_source FROM "+table+" WHERE id = $1", client.MerchantID().UUID()).Scan(&source))
	setControl(t, w, "catalog_source", "file", client.MerchantID())
	defer setControl(t, w, "catalog_source", source, client.MerchantID())
	whole, err := invoke[*catalog.Application](t.Context(), client, "GetCatalogDocument")
	require.NoError(t, err)
	whole.EntitlementReplacements = doc.EntitlementReplacements
	if doc.DefaultEntitlements.Set {
		whole.DefaultEntitlements = doc.DefaultEntitlements
	}
	whole.Products = overlaid(whole.Products, doc.Products)
	whole.Meters = overlaid(whole.Meters, doc.Meters)
	whole.Allowances = overlaid(whole.Allowances, doc.Allowances)
	return client.Catalog().Apply(t.Context(), whole)
}

func overlaid[T any](base, over map[string]T) map[string]T {
	out := maps.Clone(base)
	if out == nil {
		out = map[string]T{}
	}
	maps.Copy(out, over)
	return out
}

// catalogFromFile makes the declared merchants' catalogs come from a file, as
// fixture setup: catalog documents apply, the catalog routes refuse writes.
func catalogFromFile(t *testing.T, w *world) {
	t.Helper()
	for _, id := range declaredMerchants(w) {
		setControl(t, w, "catalog_source", "file", id)
	}
}

// catalogFromDashboard makes them the dashboard's again.
func catalogFromDashboard(t *testing.T, w *world) {
	t.Helper()
	for _, id := range declaredMerchants(w) {
		setControl(t, w, "catalog_source", "dashboard", id)
	}
}

// catalogsFromDashboard makes every merchant of schema build its catalog by
// route, as the fixture's own worlds do: for merchants a world did not
// declare, an archive's target or another engine's schema.
func catalogsFromDashboard(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{schema, "merchants"}.Sanitize()+" SET catalog_source = 'dashboard'")
	require.NoError(t, err)
}

// declaredMerchants is the world's declared merchants. A declaration refused
// (a slug declared twice) has no merchant.
func declaredMerchants(w *world) []billing.MerchantID {
	var declared []billing.MerchantID
	for _, m := range w.cfg.Merchants {
		if id, err := w.engine.DeclaredMerchant(merchantSelector(m)); err == nil {
			declared = append(declared, id)
		}
	}
	return declared
}

func merchantSelector(m billing.MerchantDeclaration) string {
	if m.Environment == billing.MerchantEnvironmentTest {
		return m.Slug + ":test"
	}
	return m.Slug
}

func worldHasTestSeams(deps embedded.Deps) bool {
	return deps.Clock != nil || deps.FXTransport != nil || deps.StripeTransport != nil ||
		deps.NMITransport != nil || deps.BasisTheoryTransport != nil ||
		deps.ProviderEndpoints.NMIGatewayURL != "" || deps.ProviderEndpoints.StripeAPIURL != "" ||
		deps.ProviderEndpoints.CCBillDataLinkURL != "" || len(deps.ProviderEndpoints.CCBillWebhookSources) > 0
}

func declaresLivePSP(psps billing.PSPs) bool {
	for _, p := range psps {
		if p.Environment == "" || p.Environment == billing.EnvironmentLive || p.Environment == billing.EnvironmentMainnet {
			return true
		}
	}
	return false
}

// fullWrites leaves the declared merchants' write posture full.
func fullWrites(w *world) { w.posture = "full" }

// asCreated leaves the declared merchants' controls as OpenRails creates a
// merchant's: no fixture sets them.
func asCreated(w *world) { w.posture = "" }

// setWritePosture stores the merchants' writes as an operator's
// `openrails merchant writes` would.
func setWritePosture(t *testing.T, w *world, mode string, merchants ...billing.MerchantID) {
	t.Helper()
	setControl(t, w, "writes", mode, merchants...)
}

// setControl stores one of the merchants' controls (writes,
// destructive_armed or catalog_source) as fixture setup, outside the history
// an operator's change records. What it lifts (writes above readonly,
// destructive actions armed) is released, as an operator's change releases
// it.
func setControl(t *testing.T, w *world, column string, value any, merchants ...billing.MerchantID) {
	t.Helper()
	require.Contains(t, []string{"writes", "destructive_armed", "catalog_source"}, column)
	table := pgx.Identifier{w.schema, "merchants"}.Sanitize()
	for _, id := range merchants {
		tag, err := w.pool.Exec(t.Context(), "UPDATE "+table+" SET "+column+" = $2 WHERE id = $1", id.UUID(), value)
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
	}
	var lifted []string
	switch {
	case column == "writes" && value == "limited":
		lifted = []string{incidents.ControlReadonly}
	case column == "writes" && value == "full":
		lifted = []string{incidents.ControlReadonly, incidents.ControlLimited}
	case column == "destructive_armed" && value == true:
		lifted = []string{incidents.ControlDisarmed}
	default:
		return
	}
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	for _, id := range merchants {
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), id), func(ctx context.Context, tx pgx.Tx) error {
			q := database.NewWithPgxTx(tx).Gen(ctx)
			for _, control := range lifted {
				if _, err := incidents.Resolve(ctx, q, id.UUID(), incidents.HoldControls, nil, control); err != nil {
					return err
				}
				// Notices wait on readonly writes with no incident of their own.
				if control == incidents.ControlReadonly {
					if err := controls.WakeNotices(ctx, q, id.UUID()); err != nil {
						return err
					}
				}
			}
			return nil
		}))
	}
}

// destructiveArmed is the merchant's stored destructive arming.
func destructiveArmed(t *testing.T, w *world, id billing.MerchantID) bool {
	t.Helper()
	var armed bool
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT destructive_armed FROM "+pgx.Identifier{w.schema, "merchants"}.Sanitize()+" WHERE id = $1", id.UUID()).Scan(&armed))
	return armed
}

// criticalClickHouse is a connection to the owned ClickHouse; the world's
// event store is database, dropped with the world.
func criticalClickHouse(t *testing.T, database string) driver.Conn {
	t.Helper()
	addr := os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR")
	require.NotEmpty(t, addr, "OPENRAILS_CRITICAL_CLICKHOUSE_ADDR must name a disposable ClickHouse; critical scenarios never skip")
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		require.NoError(t, conn.Exec(ctx, "DROP DATABASE IF EXISTS `"+database+"` SYNC"))
		require.NoError(t, conn.Close())
	})
	return conn
}

// withoutEventStore runs the world without ClickHouse: usage is off.
func withoutEventStore(w *world) { w.deps.ClickHouse = nil }

// withoutWorldInvariants disables newWorld's automatic end-of-test DB invariant
// check for scenarios that intentionally seed malformed rows.
func withoutWorldInvariants(w *world) { w.skipInvariants = true }

// assertWorldInvariants checks universal database invariants that must hold
// across every passing scenario: no duplicate open incident items across
// incidents, and no impossible date ordering on non-deleted subscriptions.
func assertWorldInvariants(t *testing.T, w *world) {
	t.Helper()
	if w == nil || w.pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Zero duplicate open incident items across different incidents.
	itemsTable := pgx.Identifier{w.schema, "incident_items"}.Sanitize()
	rows, err := w.pool.Query(ctx, `
		SELECT COALESCE(merchant_id::text, '<deployment>'), type, key, count(DISTINCT incident_id)
		FROM `+itemsTable+`
		WHERE cleared_at IS NULL
		GROUP BY merchant_id, type, key
		HAVING count(DISTINCT incident_id) > 1
		ORDER BY 1, 2, 3
		LIMIT 20`)
	require.NoError(t, err, "world invariant query: duplicate open incident items")
	var dupItems []string
	for rows.Next() {
		var mid, typ, key string
		var n int64
		require.NoError(t, rows.Scan(&mid, &typ, &key, &n))
		dupItems = append(dupItems, fmt.Sprintf("merchant=%s type=%s key=%s open_incidents=%d", mid, typ, key, n))
	}
	require.NoError(t, rows.Err())
	rows.Close()
	require.Empty(t, dupItems, "world invariant violated: duplicate open incident items across different incidents")

	// 2. Zero impossible subscription date ordering on non-deleted subscriptions.
	maxNow := time.Now().UTC()
	if w.clock != nil {
		if clk := w.clock.Now().UTC(); clk.After(maxNow) {
			maxNow = clk
		}
	}
	futureCutoff := maxNow.Add(5 * time.Minute)
	subsTable := pgx.Identifier{w.schema, "subscriptions"}.Sanitize()
	subRows, err := w.pool.Query(ctx, `
		SELECT merchant_id::text, id::text, started_at, ended_at
		FROM `+subsTable+`
		WHERE deleted_at IS NULL
		  AND started_at IS NOT NULL
		  AND (
			(ended_at IS NOT NULL AND ended_at < started_at)
			OR started_at > $1
		  )
		ORDER BY merchant_id, id
		LIMIT 20`, futureCutoff)
	require.NoError(t, err, "world invariant query: subscription date ordering")
	var badSubs []string
	for subRows.Next() {
		var mid, subID string
		var startedAt time.Time
		var endedAt *time.Time
		require.NoError(t, subRows.Scan(&mid, &subID, &startedAt, &endedAt))
		if endedAt != nil && endedAt.Before(startedAt) {
			badSubs = append(badSubs, fmt.Sprintf("merchant=%s subscription=%s ended_at(%s) < started_at(%s)",
				mid, subID, endedAt.UTC().Format(time.RFC3339), startedAt.UTC().Format(time.RFC3339)))
		} else {
			badSubs = append(badSubs, fmt.Sprintf("merchant=%s subscription=%s future started_at(%s) > cutoff(%s)",
				mid, subID, startedAt.UTC().Format(time.RFC3339), futureCutoff.Format(time.RFC3339)))
		}
	}
	require.NoError(t, subRows.Err())
	subRows.Close()
	require.Empty(t, badSubs, "world invariant violated: non-deleted subscriptions with impossible dates")

	// 3. Every settled card subscription renewal charge within attempt retention
	// (on an engine-collected bill, a subscription with attempt history, or a
	// PSP that ran history pull) must have a linked approved payment_attempts row.
	// Payments a billing restore carried in are exempt: the archive moves no
	// attempts.
	paymentsTable := pgx.Identifier{w.schema, "payments"}.Sanitize()
	invoicesTable := pgx.Identifier{w.schema, "invoices"}.Sanitize()
	attemptsTable := pgx.Identifier{w.schema, "payment_attempts"}.Sanitize()
	watermarksTable := pgx.Identifier{w.schema, "psp_refresh_watermarks"}.Sanitize()
	runsTable := pgx.Identifier{w.schema, "maintenance_runs"}.Sanitize()
	attemptCutoff := maxNow.Add(-retention.PaymentAttempts)
	attRows, err := w.pool.Query(ctx, `
		SELECT p.merchant_id::text, p.id::text, p.subscription_id::text, p.rail, p.transaction_id, p.occurred_at
		FROM `+paymentsTable+` p
		JOIN `+invoicesTable+` i
		  ON i.merchant_id = p.merchant_id
		 AND i.id = p.invoice_id
		WHERE p.deleted_at IS NULL
		  AND p.subscription_id IS NOT NULL
		  AND p.amount > 0
		  AND p.reversal_kind IS NULL
		  AND p.rail IN ('nmi', 'stripe', 'ccbill')
		  AND p.occurred_at >= $1
		  AND i.subscription_bill_kind = 'renewal'
		  -- A billing restore carries payments but never attempts (the
		  -- archive excludes payment_attempts): a payment minted before the
		  -- merchant's restore began came in with it.
		  AND NOT EXISTS (
			SELECT 1 FROM `+runsTable+` r
			WHERE r.merchant_id = p.merchant_id
			  AND r.kind = 'billing_restore'
			  AND uuid_extract_timestamp(p.id) < r.started_at
		  )
		  AND (
			i.collection_owner = 'engine'
			OR EXISTS (
				SELECT 1 FROM `+attemptsTable+` sa
				WHERE sa.merchant_id = p.merchant_id
				  AND sa.subscription_id = p.subscription_id
			)
			OR EXISTS (
				SELECT 1 FROM `+watermarksTable+` wm
				WHERE wm.merchant_id = p.merchant_id
				  AND wm.psp_id = p.psp_id
				  AND wm.event_domain = 'history_cursor'
			)
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM `+attemptsTable+` a
			WHERE a.merchant_id = p.merchant_id
			  AND a.outcome = 'approved'
			  AND (
				a.payment_id = p.id
				OR (a.psp_id = p.psp_id AND a.transaction_id = p.transaction_id AND p.transaction_id <> '')
			  )
		  )
		ORDER BY p.merchant_id, p.id
		LIMIT 20`, attemptCutoff)
	require.NoError(t, err, "world invariant query: settled renewal payments missing approved attempts")
	var missingAttempts []string
	for attRows.Next() {
		var mid, payID, subID, rail, txID string
		var occurredAt time.Time
		require.NoError(t, attRows.Scan(&mid, &payID, &subID, &rail, &txID, &occurredAt))
		missingAttempts = append(missingAttempts, fmt.Sprintf("merchant=%s payment=%s subscription=%s rail=%s tx=%s occurred_at=%s",
			mid, payID, subID, rail, txID, occurredAt.UTC().Format(time.RFC3339)))
	}
	require.NoError(t, attRows.Err())
	attRows.Close()
	require.Empty(t, missingAttempts, "world invariant violated: settled subscription renewal charges missing approved payment_attempts rows")
}

// declaredMerchant is the handle of the merchant engine declares under slug.
func declaredMerchant(engine *embedded.Engine, slug string) (*openrails.Client, error) {
	id, err := engine.DeclaredMerchant(slug)
	if err != nil {
		return nil, err
	}
	return engine.Merchant(id)
}

// The only substituted dependency here is the external FX wire. Every known
// currency has an explicitly fixed unit exchange rate. Financial assertions
// use independent literals; none are calculated from these runtime results.
func fixedFX(t *testing.T, overrides ...map[[2]string]float64) http.RoundTripper {
	t.Helper()
	var quotes map[[2]string]float64
	if len(overrides) > 0 {
		quotes = overrides[0]
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := strings.TrimSuffix(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], ".json")
		rates := map[string]float64{}
		for _, c := range catalog.Currencies() {
			rates[strings.ToLower(string(c.Code))] = 1
		}
		for pair, rate := range quotes {
			if pair[0] == base {
				rates[pair[1]] = rate
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"date": time.Now().UTC().Format(time.DateOnly), base: rates})
	}))
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	require.NoError(t, err)
	wire := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(wire.CloseIdleConnections)
	return loopbackWire{target: target, wire: wire}
}

type loopbackWire struct {
	target *url.URL
	wire   http.RoundTripper
}

func (w loopbackWire) RoundTrip(r *http.Request) (*http.Response, error) {
	copy := r.Clone(r.Context())
	copy.URL.Scheme, copy.URL.Host, copy.Host = w.target.Scheme, w.target.Host, w.target.Host
	return w.wire.RoundTrip(copy)
}

func ptr[T any](v T) *T { return &v }

// billedTo is a new card's billing details as its form collects them: the
// country, and the postal code where it asks for one.
func billedTo(country, postal string) *billing.BillingDetails {
	details := &billing.BillingDetails{Name: ptr("Alice Buyer"), Address: &billing.BillingAddress{}}
	if country != "" {
		details.Address.Country = ptr(country)
	}
	if postal != "" {
		details.Address.PostalCode = ptr(postal)
	}
	return details
}

// cfgMerchant is a copy of cfg's declaration of slug; the bare slug when it
// declares none.
func cfgMerchant(cfg embedded.Config, slug string) billing.MerchantDeclaration {
	for _, m := range cfg.Merchants {
		if m.Slug == slug {
			return m
		}
	}
	return billing.MerchantDeclaration{MerchantDocument: billing.MerchantDocument{Slug: slug}}
}

// setCfgMerchant replaces cfg's declaration of slug with m, or adds it.
func setCfgMerchant(cfg *embedded.Config, slug string, m billing.MerchantDeclaration) {
	m.Slug = slug
	for i := range cfg.Merchants {
		if cfg.Merchants[i].Slug == slug {
			cfg.Merchants[i] = m
			return
		}
	}
	cfg.Merchants = append(cfg.Merchants, m)
}

// redeclare edits the host's declaration of slug and provisions it as the
// engine's next start would: a declaration read from a file is the
// configuration, and no route edits it. The load records the change and
// queues its follow-up.
func redeclare(t *testing.T, w *world, slug string, change func(*billing.MerchantDeclaration)) {
	t.Helper()
	m := cfgMerchant(w.cfg, slug)
	change(&m)
	setCfgMerchant(&w.cfg, slug, m)
	graph := internalengine.Graph(w.engine)
	_, refused, err := merchantbootstrap.ProvisionMerchant(t.Context(), merchantbootstrap.ProvisionMerchantParams{
		Config: graph.Config, Database: graph.Runtime.DB, Merchants: graph.Runtime.Merchants, Slug: slug, Merchant: m.MerchantDocument,
	})
	require.NoError(t, err)
	require.Empty(t, refused, "the declaration serves whole")
}

// balance asserts a customer's USD balance: what it may spend, its usage
// not yet posted (at provisional prices) and the ledger's balance.
func balance(t *testing.T, client *openrails.Client, customer billing.CustomerID, available, pending, posted int64) {
	t.Helper()
	balanceIn(t, client, customer, "USD", available, pending, posted)
}

// dollars asserts the reads of a dollar customer with no dollar credit: what
// it may spend is minus its pending usage, nothing is posted, and what it was
// charged is owed on its receivable.
func dollars(t *testing.T, client *openrails.Client, customer billing.CustomerID, pending, owes int64) {
	t.Helper()
	balance(t, client, customer, -pending, pending, 0)
	require.Equal(t, owes, owed(t, client, customer), "owed")
}

// walletBalance is balance in walletUnit: a wallet-funded customer's.
func walletBalance(t *testing.T, client *openrails.Client, customer billing.CustomerID, available, pending, posted int64) {
	t.Helper()
	balanceIn(t, client, customer, walletUnit, available, pending, posted)
}

// overdraftIn is what the customer's usage in currency took beyond its
// grants.
func overdraftIn(t *testing.T, client *openrails.Client, customer billing.CustomerID, currency string) catalog.Decimal {
	t.Helper()
	b, err := invoke[*billing.CreditBalance](t.Context(), client, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: catalog.Currency(currency)})
	require.NoError(t, err)
	return b.OverdraftAmount
}

func balanceIn(t *testing.T, client *openrails.Client, customer billing.CustomerID, currency string, available, pending, posted int64) {
	t.Helper()
	b, err := invoke[*billing.CreditBalance](t.Context(), client, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: catalog.Currency(currency)})
	require.NoError(t, err)
	require.Equal(t, customer, b.CustomerID)
	require.Equal(t, catalog.Currency(currency), b.Currency)
	scale := walletScale(currency, b.Unit)
	require.Equal(t, catalog.FormatDecimal(available, scale), b.AvailableAmount)
	require.Equal(t, catalog.FormatDecimal(pending, scale), b.PendingAmount)
	require.Equal(t, catalog.FormatDecimal(posted, scale), b.Balance)
}

// walletUnit is the unit every world's merchants declare by default, and
// creditsUnit its declaration: scenarios fund wallets in it, and grant
// dollars where credit in a currency is what they prove.
const walletUnit = "CREDITS"

var creditsUnit = billing.PricingUnit{Code: walletUnit, Name: "Credits", Scale: 2}

// amount is a written amount in native units, as a catalog document writes
// it: "40 USD" is 40_000_000 and "1.5 CREDITS" 150. A currency counts at
// OpenRails' registry's scale; a merchant's unit at its declaration's, from
// units or else the suite's (creditsUnit, goldUnit).
func amount(written string, units ...billing.PricingUnit) int64 {
	value, code, ok := strings.Cut(strings.TrimSpace(written), " ")
	if !ok {
		panic(fmt.Sprintf("amount %q: write a decimal and its currency, as in \"40 USD\"", written))
	}
	for _, unit := range append(units, creditsUnit, goldUnit) {
		if string(unit.Code) == code {
			n, err := catalog.AllowanceAmount(value).Native(unit.Scale)
			if err != nil {
				panic(fmt.Sprintf("amount %q: %v", written, err))
			}
			return n
		}
	}
	if _, ok := currency.Lookup(code); !ok {
		panic(fmt.Sprintf("amount %q: %s is no currency; pass its unit's declaration", written, code))
	}
	a, err := catalog.ParseAmount(written)
	if err != nil {
		panic(fmt.Sprintf("amount %q: %v", written, err))
	}
	return a.Value
}

// qty is a meter quantity written in the meter's unit, in micro-units, as a
// document writes it: "7" is 7_000_000 and "0.25" 250_000.
// money is a written amount ("40 USD") as the wire's major-unit decimal.
func money(written string, units ...billing.PricingUnit) catalog.Decimal {
	_, code, _ := strings.Cut(strings.TrimSpace(written), " ")
	scale := knownScale(code)
	for _, unit := range units {
		if string(unit.Code) == code {
			scale = unit.Scale
		}
	}
	return catalog.FormatDecimal(amount(written, units...), scale)
}

func qty(written string) int64 {
	n, err := catalog.ParseQuantity(written)
	if err != nil {
		panic(fmt.Sprintf("qty %q: %v", written, err))
	}
	return n
}
