//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// usageCatalog declares a meter and a limit, which need no event store, and
// a metered price, which does.
const usageCatalog = `schema_version: 1
meters:
  tokens: {event_type: chat, value_property: tokens, aggregation: sum}
limits:
  daily:
    capacity: '100'
    meter: tokens
    unit: tokens
    reset: {kind: fixed, window_seconds: 86400, anchor: first_use}
products:
  basic:
    entitlements: [daily]
    display_name: Basic
    prices:
      tokens:
        kind: metered
        metered:
          meter: tokens
          pricing:
            model: per_unit
            per_unit:
              unit_amount: '1'
`

// requireNoStore is event_store_required, a definite 409, never unreachable.
func requireNoStore(t *testing.T, err error) *billing.StatusError {
	t.Helper()
	failure := requireCode(t, err, billing.CodeEventStoreRequired)
	require.Equal(t, http.StatusConflict, failure.Status)
	require.ErrorIs(t, err, billing.ErrEventStoreRequired)
	require.NotErrorIs(t, err, billing.ErrUnreachable)
	return failure
}

// usageFlag is GET /v1/config's usage.
func usageFlag(t *testing.T, a *authorityWorld) bool {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/config", "", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var public billing.PublicConfig
	require.NoError(t, json.Unmarshal(raw, &public))
	return public.Usage
}

func TestEventStore(t *testing.T) {
	t.Run("OR-J24-S39/without-clickhouse-usage-answers-event-store-required-and-the-rest-works", func(t *testing.T) {
		t.Run("usage-catalog-routes-client-and-gate", noStoreRefusals)
		t.Run("usage-settings", noStoreSettings)
		t.Run("subscriptions-credit-packs-and-running-charges", noStorePurchases)
		t.Run("usage-invoices", noStoreUsageInvoices)
	})
	t.Run("OR-J24-S40/new-migrates-clickhouse-idempotently-and-refuses-another-store", storeMigrationsAndIdentity)
	t.Run("OR-J24-S66/two-engines-migrating-one-fresh-clickhouse-database-together-both-start", concurrentStoreMigrations)
	t.Run("OR-J24-S69/the-servers-default-clickhouse-is-optional-and-a-named-one-is-waited-for", serverClickHouseDefault)
	t.Run("OR-J24-S98/a-store-whose-table-keeps-no-insert-deduplication-window-is-refused", storeWithoutDeduplication)
	t.Run("OR-J24-S99/raw-usage-events-are-kept-the-deployments-days-from-ingestion", rawEventsKept)
	t.Run("OR-J24-S41/public-config-reports-whether-usage-is-served", func(t *testing.T) {
		require.True(t, usageFlag(t, newAuthorityWorld(t)))
		require.False(t, usageFlag(t, newAuthorityWorld(t, withoutEventStore)))
	})
}

func noStoreRefusals(t *testing.T) {
	a := newAuthorityWorld(t, withoutEventStore)
	catalogFromFile(t, a.world)
	ctx := t.Context()
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	document, err := catalog.ParseApplicationYAML([]byte(usageCatalog))
	require.NoError(t, err)
	for _, client := range []*openrails.Client{a.alpha, a.alphaRemote} {
		_, err := client.Catalog().Apply(ctx, document)
		failure := requireNoStore(t, err)
		require.NotNil(t, failure.Param)
		require.Equal(t, "products.basic.prices.tokens", *failure.Param)
		require.Equal(t, []any{"products.basic.prices.tokens"}, failure.Metadata["paths"], "only the metered price needs the store")
	}
	meters, err := invoke[*billing.ListPage[billing.Meter]](ctx, a.alpha, "ListMeters", billing.PageRequest{})
	require.NoError(t, err)
	require.Empty(t, meters.Items, "a refused document applies nothing")
	plain, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  basic:\n    display_name: Basic\n    prices:\n      monthly: {kind: fixed, fixed: {amount: 5 USD, billing_interval: 1 month}}\n"))
	require.NoError(t, err)
	_, err = a.alpha.Catalog().Apply(ctx, plain)
	require.NoError(t, err, "products and prices need no event store")

	// Every event-store route answers 409 once its caller is authenticated,
	// in process and over HTTP alike. Meters and limits need no store
	// (OR-J23-S67).
	_, err = invoke[*billing.SyncUsageResult](ctx, a.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: billing.UsageStreamID(uuid.Must(uuid.NewV7()))})
	requireNoStore(t, err)
	_, err = invoke[*billing.SyncUsageResult](ctx, a.alphaRemote, "SyncUsage", billing.SyncUsageParams{StreamID: billing.UsageStreamID(uuid.Must(uuid.NewV7()))})
	requireNoStore(t, err)
	for _, path := range []string{"/v1/me/usage?currency=USD"} {
		status, raw := a.request(t, http.MethodGet, path, "", nil)
		require.Equal(t, http.StatusUnauthorized, status, "authentication comes first: %s", raw)
		status, raw = a.request(t, http.MethodGet, path, a.aliceToken, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"event_store_required"`)
	}

	// A metrics query naming usage is refused; one that does not answers.
	week := &billing.MetricsRange{From: a.clock.Now().Add(-7 * 24 * time.Hour).Format(time.RFC3339), To: a.clock.Now().Add(time.Second).Format(time.RFC3339)}
	_, err = invoke[*billing.MetricsResult](ctx, a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"usage_charged"}, Range: week})
	requireNoStore(t, err)
	_, err = invoke[*billing.MetricsResult](ctx, a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"rebills"}, Range: week})
	require.NoError(t, err)

	// A gate starts without the store, embedded or remote: a strict admission
	// needs none. Its first sync refuses every other request, and the
	// refusal is kept.
	remote, _ := gateRemote(t, a)
	for _, md := range []clientMode{{"embedded", a.alpha}, {"remote", remote}} {
		g := newGate(t, md.c, openrails.GateDeps{})
		work := billing.AdmitParams{RequestID: "gate-no-store-" + md.name, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
			Usage: &billing.UsageEstimate{EventType: "chat", Dimensions: map[string]int64{"tokens": 1}, Amount: ptr(int64(0))}}
		admitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		_, err = g.Admit(admitCtx, work)
		require.ErrorIs(t, err, billing.ErrEventStoreRequired, md.name)
		require.NotErrorIs(t, err, openrails.ErrUnavailable)
		started := time.Now()
		work.RequestID += "-again"
		_, err = g.Admit(admitCtx, work)
		cancel()
		require.ErrorIs(t, err, billing.ErrEventStoreRequired, md.name)
		require.Less(t, time.Since(started), time.Second, "the refusal is kept, not asked again")
	}
	require.False(t, usageFlag(t, a))
}

func noStoreSettings(t *testing.T) {
	a, _ := newPSPWorld(t, withoutEventStore)
	ctx := t.Context()
	window := []billing.BudgetWindow{{Key: "day", WindowSeconds: 86400, Limit: 1_000_000, Currency: "USD"}}
	for _, settings := range []billing.MerchantSettings{
		{DelegatedInvokerWastedSpendLimits: window},
		{BillingPolicies: []billing.BillingPolicy{{Name: "grace", BadSpendWindows: window}}},
	} {
		_, err := a.alphaRemote.Merchant().Update(ctx, billing.UpdateMerchantConfigurationParams{MerchantSettings: &settings})
		requireNoStore(t, err)
	}
	updated, err := a.alphaRemote.Merchant().Update(ctx, billing.UpdateMerchantConfigurationParams{DisplayName: ptr("Alpha without usage")})
	require.NoError(t, err)
	require.Equal(t, "Alpha without usage", updated.DisplayName)
}

func noStorePurchases(t *testing.T) {
	a, provider, sub := purchasedMembershipWith(t, 24, withoutEventStore)
	require.Equal(t, "active", string(sub.Status))
	ctx := t.Context()
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	pack, err := invoke[*billing.Product](ctx, a.alpha, "CreateProduct", billing.CreateProductParams{Key: "credit-pack", DisplayName: "Credit pack", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(int64(25_000_000)), ExpiresAfterDays: ptr(365)}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](ctx, a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: pack.ID, Key: "pack", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "credit-pack"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	b, err := invoke[*billing.Balance](ctx, a.alpha, "GetBalance", customer, billing.GetBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.EqualValues(t, 25_000_000, b.AvailableAmount)

	charge := billing.StartRunningChargeParams{Reference: "no-store", CustomerID: customer, Currency: "USD", RatePerHour: 3600}
	_, err = a.alpha.Charges().Start(ctx, charge)
	require.NoError(t, err)
	a.clock.Advance(900 * time.Second)
	stopped, err := a.alpha.Charges().Stop(ctx, charge.Reference, billing.StopRunningChargeParams{StoppedAt: ptr(a.clock.Now())})
	require.NoError(t, err)
	require.EqualValues(t, 900, stopped.ChargedAmount)
	require.Zero(t, stopped.PostedAmount, "a stop posts nothing; its period's end posting takes it")
}

// A running charge leaves owed what the balance does not cover, and a usage
// invoice bills it: neither needs the event store.
func noStoreUsageInvoices(t *testing.T) {
	a, p, customer := usageBillingAccount(t, false, withoutEventStore)
	ctx := t.Context()
	charge := billing.StartRunningChargeParams{Reference: "owed", CustomerID: customer, Currency: "USD", RatePerHour: 10_000_000}
	_, err := a.alpha.Charges().Start(ctx, charge)
	require.NoError(t, err)
	a.clock.Advance(2 * time.Hour)
	stopped, err := a.alpha.Charges().Stop(ctx, charge.Reference, billing.StopRunningChargeParams{StoppedAt: ptr(a.clock.Now())})
	require.NoError(t, err)
	require.EqualValues(t, 20_000_000, stopped.ChargedAmount)
	require.Zero(t, stopped.PostedAmount, "the bill's posting takes it")
	fleet := startFleet(t, a.world)
	a.clock.Advance(12 * time.Hour)
	runUsageDue(t, fleet)
	eventually(t, func() bool {
		rows, err := invoke[*billing.ListPage[billing.Invoice]](ctx, a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		return err == nil && len(rows.Items) == 1 && rows.Items[0].Status == billing.InvoicePaid
	}, 15*time.Second, 20*time.Millisecond)
	invoice := oneUsageInvoice(t, a, customer)
	require.EqualValues(t, 20_000_000, invoice.Total)
	require.EqualValues(t, 20_000_000, invoice.Usage.AmountPaid)
	p.money(t, 1, 2000)
}

func storeMigrationsAndIdentity(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	conn := w.deps.ClickHouse
	reopen := func(cfg openrails.Config, deps openrails.Deps) error {
		t.Helper()
		require.NoError(t, w.engine.Close(context.Background()))
		w.engine = nil
		engine, err := openrails.New(ctx, cfg, deps)
		if err == nil {
			w.engine = engine
		}
		return err
	}
	tables := func() []string {
		t.Helper()
		rows, err := conn.Query(ctx, "SELECT name FROM system.tables WHERE database = ? ORDER BY name", w.schema)
		require.NoError(t, err)
		defer rows.Close()
		var names []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			names = append(names, name)
		}
		require.NoError(t, rows.Err())
		return names
	}
	installed := []string{"limit_usage", "limit_usage_mv", "schema_migrations", "store", "usage_events", "usage_events_mv", "usage_history", "usage_history_charges_mv",
		"usage_history_events_mv", "usage_intake", "usage_periods", "usage_periods_charges_mv", "usage_periods_events_mv"}
	require.Equal(t, installed, tables())

	// A restart and an explicit migration change nothing.
	require.NoError(t, reopen(w.cfg, w.deps))
	require.NoError(t, openrails.MigrateClickHouse(ctx, w.pool, conn, w.cfg.ClickHouse))
	require.Equal(t, installed, tables())
	var applied uint64
	require.NoError(t, conn.QueryRow(ctx, "SELECT count() FROM `"+w.schema+"`.schema_migrations FINAL").Scan(&applied))
	require.EqualValues(t, 1, applied)

	// An emptied ClickHouse is not the store this database's usage is in:
	// once migrated it is another store.
	require.NoError(t, conn.Exec(ctx, "DROP DATABASE `"+w.schema+"` SYNC"))
	err := openrailsNewErr(ctx, w.cfg, w.deps)
	require.ErrorContains(t, err, "empty or different ClickHouse")

	// Without ClickHouse the database starts: usage is off.
	without := w.deps
	without.ClickHouse = nil
	engine, err := openrails.New(ctx, w.cfg, without)
	require.NoError(t, err)
	w.engine = engine
	client, err := declaredMerchant(engine, "alpha")
	require.NoError(t, err)
	_, err = invoke[*billing.SyncUsageResult](ctx, client, "SyncUsage", billing.SyncUsageParams{StreamID: billing.UsageStreamID(uuid.Must(uuid.NewV7()))})
	requireNoStore(t, err)
}

// storeWithoutDeduplication: a table that keeps no deduplication window
// could count a retried insert twice, so New and MigrateClickHouse refuse the
// store until the table keeps one again.
func storeWithoutDeduplication(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	conn := w.deps.ClickHouse
	require.NoError(t, w.engine.Close(context.Background()))
	w.engine = nil
	history := "`" + w.schema + "`.usage_history"
	require.NoError(t, conn.Exec(ctx, "ALTER TABLE "+history+" MODIFY SETTING non_replicated_deduplication_window = 10"))
	require.ErrorContains(t, openrailsNewErr(ctx, w.cfg, w.deps), "usage_history keeps non_replicated_deduplication_window = 10, at least 360000")
	require.ErrorContains(t, openrails.MigrateClickHouse(ctx, w.pool, conn, w.cfg.ClickHouse), "usage_history keeps non_replicated_deduplication_window")

	require.NoError(t, conn.Exec(ctx, "ALTER TABLE "+history+" MODIFY SETTING non_replicated_deduplication_window = 360000"))
	engine, err := openrails.New(ctx, w.cfg, w.deps)
	require.NoError(t, err)
	w.engine = engine
}

// rawEventsKept: raw usage events expire the deployment's days after they
// were ingested (7 by default), and reads by invoker reach back as far. A
// restart with another setting moves the TTL.
func rawEventsKept(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	conn := w.deps.ClickHouse
	ttl := func() string {
		t.Helper()
		var engine string
		require.NoError(t, conn.QueryRow(ctx, "SELECT engine_full FROM system.tables WHERE database = ? AND name = 'usage_events'", w.schema).Scan(&engine))
		return engine
	}
	require.Contains(t, ttl(), "PARTITION BY toDate(ingested_at)")
	require.Contains(t, ttl(), "TTL toDateTime(ingested_at) + toIntervalDay(7) ")

	require.NoError(t, w.engine.Close(context.Background()))
	w.engine = nil
	cfg := w.cfg
	cfg.ClickHouse.EventsKeptDays = 30
	engine, err := openrails.New(ctx, cfg, w.deps)
	require.NoError(t, err)
	w.engine = engine
	require.Contains(t, ttl(), "TTL toDateTime(ingested_at) + toIntervalDay(30) ")
	client, err := declaredMerchant(engine, "alpha")
	require.NoError(t, err)
	usageMeter(t, client, 100)
	customer := billing.CustomerID(uuid.New())
	fund(t, client, customer, "kept", 1000)
	settleUsage(t, client, newStream(), numbered(1, usageInput(customer, "kept", 1))...)
	now := w.clock.Now()
	read := func(from time.Time) error {
		_, err := invoke[*billing.Usage](ctx, client, "GetUsage", customer, billing.GetUsageParams{Currency: "USD", GroupBy: billing.UsageByInvoker, From: from, To: now.Add(time.Hour)})
		return err
	}
	require.NoError(t, read(now.Add(-29*24*time.Hour)), "by invoker reaches back the 30 days kept")
	code, ok := billing.ErrorCodeFrom(read(now.Add(-31 * 24 * time.Hour)))
	require.True(t, ok)
	require.Equal(t, billing.CodeUsageEventsExpired, code)
	require.NoError(t, openrails.MigrateClickHouse(ctx, w.pool, conn, w.cfg.ClickHouse))
	require.Contains(t, ttl(), "TTL toDateTime(ingested_at) + toIntervalDay(7) ", "a migration takes the deployment's setting it is given")
}

// openrailsNewErr is New's refusal; an engine it opens is closed.
func openrailsNewErr(ctx context.Context, cfg openrails.Config, deps openrails.Deps) error {
	engine, err := openrails.New(ctx, cfg, deps)
	if err == nil {
		_ = engine.Close(context.Background())
	}
	return err
}

// concurrentStoreMigrations starts two engines together on a fresh schema and
// a fresh ClickHouse database, as replicas of a new deployment do: they take
// turns migrating, so each migration is recorded once and both serve usage.
func concurrentStoreMigrations(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	fresh := "critical_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	cfg := w.cfg
	cfg.Database.Schema, cfg.ClickHouse.Database = fresh, fresh
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = w.deps.ClickHouse.Exec(cleanup, "DROP DATABASE IF EXISTS `"+fresh+"` SYNC")
		_, _ = w.pool.Exec(cleanup, "DROP SCHEMA IF EXISTS "+pgx.Identifier{fresh}.Sanitize()+", "+pgx.Identifier{fresh + "_river"}.Sanitize()+" CASCADE")
	})
	var engines [2]*openrails.Engine
	var errs [2]error
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range engines {
		wg.Go(func() {
			<-start
			engines[i], errs[i] = openrails.New(ctx, cfg, w.deps)
		})
	}
	close(start)
	wg.Wait()
	for i, engine := range engines {
		require.NoError(t, errs[i], "engine %d", i)
		t.Cleanup(func() { require.NoError(t, engine.Close(context.Background())) })
	}
	catalogsFromDashboard(t, w.pool, fresh)

	migrations, err := eventstore.Migrations()
	require.NoError(t, err)
	var recorded, stores uint64
	require.NoError(t, w.deps.ClickHouse.QueryRow(ctx, "SELECT count() FROM `"+fresh+"`.schema_migrations").Scan(&recorded))
	require.EqualValues(t, len(migrations), recorded, "each migration ran and was recorded once")
	require.NoError(t, w.deps.ClickHouse.QueryRow(ctx, "SELECT count() FROM `"+fresh+"`.store").Scan(&stores))
	require.EqualValues(t, 1, stores, "one store identity")
	first, err := declaredMerchant(engines[0], "alpha")
	require.NoError(t, err)
	usageMeter(t, first, 100)
	for i, engine := range engines {
		client, err := declaredMerchant(engine, "alpha")
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.New())
		fund(t, client, customer, "funded", 1000)
		settleUsage(t, client, newStream(), numbered(1, usageInput(customer, fmt.Sprintf("after-the-race-%d", i), 1))...)
		balance(t, client, customer, 900, 100, 1000)
	}
}
