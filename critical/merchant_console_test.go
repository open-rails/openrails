//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/authkit/userinfo"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// consoleAction is a step the spec asks of the fixture between browser steps.
// It runs on a request goroutine, so it fails by returning an error.
type consoleAction func(ctx context.Context) (any, error)

// switchedDirectory is the host's directory, which a test can take down.
type switchedDirectory struct {
	userinfo.Lookup
	down atomic.Bool
}

func (d *switchedDirectory) Get(ctx context.Context, ids []string) (map[string]userinfo.User, error) {
	if d.down.Load() {
		return nil, errors.New("directory unavailable")
	}
	return d.Lookup.Get(ctx, ids)
}

// consoleStaff signs in a new person holding exactly perms in alpha's group,
// through a custom role named name.
func consoleStaff(t *testing.T, a *authorityWorld, name string, perms ...billing.Permission) string {
	t.Helper()
	return consoleStaffIn(t, a, a.alphaGroup, name, perms...)
}

// consoleStaffIn is consoleStaff of the merchant group names. In authorityWorld
// only alpha is bound to the test issuer, so non-alpha groups mint a group-bound
// API key whose BoundScope routes requests to that merchant instead of alpha.
func consoleStaffIn(t *testing.T, a *authorityWorld, group iam.GroupRef, name string, perms ...billing.Permission) string {
	t.Helper()
	granted := make([]iam.Perm, 0, len(perms))
	for _, p := range perms {
		granted = append(granted, mustPermission(t, string(p)))
	}
	role, err := a.auth.Groups().CreateRole(t.Context(), iam.SystemIdentity(), group, iam.NewGroupRole{Name: name, Permissions: granted})
	require.NoError(t, err)
	if group != a.alphaGroup {
		key, err := a.auth.APIKeys().Create(t.Context(), iam.SystemIdentity(), group, iam.NewAPIKey{Name: name, Role: role.Name})
		require.NoError(t, err)
		return key.Secret
	}
	user := authtest.NewUser(t, a.auth)
	_, err = a.auth.Groups().SetRole(t.Context(), iam.SystemIdentity(), group, iam.UserSubject(user.ID), role.Name)
	require.NoError(t, err)
	return signIn(t, a.auth, user).AccessToken
}

// consoleOperator holds what a person reviewing an import needs: merchant
// configuration, the catalog to map prices, and customer support to see
// whom a record links; more adds to it.
func consoleOperator(t *testing.T, a *authorityWorld, more ...billing.Permission) string {
	t.Helper()
	return consoleStaff(t, a, "console-operator", append([]billing.Permission{billing.MerchantConfigRead, billing.MerchantConfigManage,
		billing.MerchantCatalogRead, billing.MerchantCatalogManage, billing.MerchantCustomerRead}, more...)...)
}

// consoleBrowser drives the built BillingAdmin in Chromium. This server only
// serves the console and the fixture; every API request is proxied to the
// real router and counted by method and path, which it returns.
func consoleBrowser(t *testing.T, a *authorityWorld, config map[string]any, actions map[string]consoleAction, cases ...string) map[string]int {
	t.Helper()
	directory, err := filepath.Abs("../web/billing-ui")
	require.NoError(t, err)
	app := filepath.Join(directory, "test-results", "admin-app")
	_, err = os.Stat(filepath.Join(app, "app.js"))
	require.NoError(t, err, "critical:build must build the console browser bundle")
	target, err := url.Parse(a.server.URL)
	require.NoError(t, err)
	proxy := browserSession(t, a.auth, httputil.NewSingleHostReverseProxy(target))
	var mu sync.Mutex
	counts := map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /__fixture/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(config)
	})
	mux.HandleFunc("POST /__fixture/{action}", func(w http.ResponseWriter, r *http.Request) {
		action, ok := actions[r.PathValue("action")]
		if !ok {
			http.Error(w, "no such fixture action", http.StatusNotFound)
			return
		}
		out, err := action(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET /__admin/admin.css", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(directory, "dist", "admin-styles.css"))
	})
	mux.Handle("GET /__admin/", http.StripPrefix("/__admin/", http.FileServer(http.Dir(app))))
	mux.HandleFunc("GET /console/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head><link rel="stylesheet" href="/__admin/admin.css"></head><body><div id="app"></div><script type="module" src="/__admin/app.js"></script></body></html>`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.Method+" "+r.URL.Path]++
		mu.Unlock()
		proxy.ServeHTTP(w, r)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	playwright(t, directory, "playwright.admin.config.ts", []string{"OPENRAILS_BROWSER_URL=" + server.URL}, cases...)
	mu.Lock()
	defer mu.Unlock()
	return maps.Clone(counts)
}

// playwright runs the selected cases of a browser suite under directory with
// config and env, and requires each to have run and passed once. Its
// results, screenshots among them, go to the critical report when one is
// kept.
func playwright(t *testing.T, directory, config string, env []string, cases ...string) {
	t.Helper()
	results := t.TempDir()
	if root := os.Getenv("OPENRAILS_CRITICAL_REPORT_DIR"); root != "" {
		root, err := filepath.Abs(filepath.Join(root, "browser"))
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(root, 0700))
		results, err = os.MkdirTemp(root, strings.Join(cases, "_")+"-")
		require.NoError(t, err)
	}
	report := filepath.Join(results, "report.json")
	command := exec.CommandContext(t.Context(), "pnpm", "exec", "playwright", "test", "-c", config, "--grep", strings.Join(cases, "|"))
	command.Dir = directory
	command.Env = append(append(os.Environ(), env...), "OPENRAILS_BROWSER_RESULTS="+results, "OPENRAILS_BROWSER_REPORT="+report)
	output, err := command.CombinedOutput()
	t.Log(string(output))
	require.NoError(t, err, "browser assertions failed")
	raw, err := os.ReadFile(report)
	require.NoError(t, err)
	var receipt struct {
		Stats struct{ Expected, Unexpected, Flaky, Skipped int }
	}
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.Equal(t, len(cases), receipt.Stats.Expected, "every selected browser case ran and passed")
	require.Zero(t, receipt.Stats.Unexpected)
	require.Zero(t, receipt.Stats.Flaky)
	require.Zero(t, receipt.Stats.Skipped)
}

// consoleStart is the world's start as a fixture action.
func consoleStart(t *testing.T, iw *importWorld) consoleAction {
	return func(context.Context) (any, error) {
		if err := iw.engine.Start(t.Context()); err != nil {
			return nil, err
		}
		return nil, iw.fleet.Start(t.Context())
	}
}

// settleJobs runs every queued job of kinds now, instead of after its
// debounce, until none is left to run.
func settleJobs(ctx context.Context, fleet *river.Client[pgx.Tx], kinds ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	for {
		res, err := fleet.JobList(ctx, river.NewJobListParams().Kinds(kinds...).First(200))
		if err != nil {
			return err
		}
		idle := true
		for _, j := range res.Jobs {
			switch {
			case jobWaits(fleet, j):
				if _, err := fleet.JobRetry(ctx, j.ID); err != nil {
					return err
				}
				idle = false
			case j.State == rivertype.JobStateAvailable || j.State == rivertype.JobStateRunning || j.State == rivertype.JobStatePending:
				idle = false
			}
		}
		if idle {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("jobs did not settle")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// postReads are reads sent as POST: their body is the question.
var postReads = map[string]bool{
	"POST /v1/metrics/query":        true,
	"POST /v1/metrics/batch":        true,
	"POST /v1/psps/routing-preview": true,
}

// writes are the requests that were not reads.
func writes(counts map[string]int) map[string]int {
	out := map[string]int{}
	for k, n := range counts {
		if !strings.HasPrefix(k, "GET ") && !postReads[k] {
			out[k] = n
		}
	}
	return out
}

func TestMerchantConsole(t *testing.T) {
	t.Run("OR-J38-S101/console-catalog-tree-folds-archived-and-shows-the-document", func(t *testing.T) {
		iw := bootImportWorld(t, "ccbill")
		flex := "681cb38f-afb9-4665-931f-2b896072178a"
		document, err := catalog.ParseApplicationYAML([]byte(`schema_version: 1
products:
  gold:
    display_name: Gold
    entitlements: [member:gold]
    prices:
      monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 1 month}}
      launch: {kind: fixed, archived: true, fixed: {amount: 15 USD, billing_interval: 1 month}}
    provider_prices:
      ccbill-monthly: {psp: ccbill, flex_id: "` + flex + `", recurring_billing_option_id: "0000000020", amount: 20 USD, billing_interval: 30 days}
  bronze:
    display_name: Bronze
    entitlements: [member:bronze]
    prices:
      monthly: {kind: fixed, fixed: {amount: 5 USD, billing_interval: 1 month}}
`))
		require.NoError(t, err)
		receipt, err := declare(t, iw.alpha, document)
		require.NoError(t, err)
		require.Empty(t, receipt.Failed)
		require.Empty(t, receipt.Warnings)
		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), iw.alpha, "ListProducts", billing.ProductListParams{Keys: []string{"bronze"}})
		require.NoError(t, err)
		require.Len(t, products.Items, 1)
		_, err = invoke[*billing.Product](t.Context(), iw.alpha, "UpdateProduct", products.Items[0].ID, billing.UpdateProductParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		prices, err := invoke[*billing.ListPage[billing.Price]](t.Context(), iw.alpha, "ListPrices", billing.PriceListParams{ProductKey: "gold", Key: "monthly"})
		require.NoError(t, err)
		require.Len(t, prices.Items, 1)

		counts := consoleBrowser(t, iw.authorityWorld,
			map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, iw.authorityWorld)}, "monthly": prices.Items[0].ID, "flex": flex},
			map[string]consoleAction{"from-file": func(ctx context.Context) (any, error) {
				_, err := iw.pool.Exec(ctx, "UPDATE "+pgx.Identifier{iw.schema, "merchants"}.Sanitize()+" SET catalog_source = 'file'")
				return nil, err
			}}, "console-catalog-tree-folds-archived-and-shows-the-document")
		require.NotZero(t, counts["GET /v1/catalog/document"], "the YAML tab reads the catalog's document")
		require.Empty(t, writes(counts), "browsing the tree and opening its dialogs writes nothing")
	})

	t.Run("OR-J38-S160/console-allowance-edit-keeps-rollover", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, `schema_version: 1
meters:
  ai-requests: {event_type: ai-request, aggregation: count}
allowances:
  ai-weekly: {meter: ai-requests, amount: "10", usage_period: {interval: "1 week"}, max_rollover_amount: "20"}
`)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, a)}}, nil, "console-allowance-edit-keeps-rollover")
		require.Equal(t, 1, counts["PUT /v1/allowances/ai-weekly"])
		limit, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "ai-weekly")
		require.NoError(t, err)
		require.Equal(t, catalog.AllowanceAmount("12"), limit.Amount)
		require.Equal(t, catalog.AllowanceAmount("20"), limit.MaxRolloverAmount, "an edit keeps the rollover")
	})

	t.Run("OR-J38-S30/console-pull-link-map-apply-lands-once", func(t *testing.T) {
		iw := bootImportWorld(t, "nmi")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		carol := authtest.NewUser(t, iw.auth)
		alice := iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		bob := iw.nmiMember(t, iw.bob.Email, "silver", "10.00", start)
		vault := iw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "1881"})
		iw.nmi.EditVault(vault, func(v *nmimock.Vault) { v.Email = "carol@legacy.invalid" })
		legacy := iw.nmi.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "gold", Amount: "20.00", Days: 30, Created: start, NextBilling: start.AddDate(0, 0, 30), Order: "invoice-legacy"})
		iw.nmi.AddScheduleSale(legacy, start)
		products := map[string]billing.ProductID{}
		for key, name := range map[string]string{"gold": "Gold", "silver": "Silver"} {
			product, err := invoke[*billing.Product](t.Context(), iw.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: name, Entitlements: []string{"member:" + key}})
			require.NoError(t, err)
			products[key] = product.ID
		}
		gold, err := invoke[*billing.Price](t.Context(), iw.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: products["gold"], Key: "nmi-gold", PSP: "nmi", PlanID: "gold"})
		require.NoError(t, err)
		iw.noImports(t)

		counts := consoleBrowser(t, iw.authorityWorld,
			map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, iw.authorityWorld)}, "carol": carol.ID, "vault": vault, "gold": gold.ID},
			map[string]consoleAction{"start": consoleStart(t, iw)},
			"console-pull-link-map-apply-lands-once")
		require.Equal(t, 1, counts["POST /v1/psp-imports"], "the console's Pull creates the import")
		created, err := invoke[*billing.ListPage[billing.PSPImport]](t.Context(), iw.alpha, "ListPSPImports", billing.PSPImportListParams{})
		require.NoError(t, err)
		require.Len(t, created.Items, 1)
		imp := created.Items[0]

		var silver *billing.Price
		prices, err := invoke[*billing.ListPage[billing.Price]](t.Context(), iw.alpha, "ListPrices", billing.PriceListParams{})
		require.NoError(t, err)
		for i, p := range prices.Items {
			if p.Key == "nmi-silver" {
				silver = &prices.Items[i]
			}
		}
		require.NotNil(t, silver, "Map to product created the provider price under its default key")
		require.True(t, silver.Archived, "mapped from an import, it is no tier-change target by default")
		require.Equal(t, products["silver"], silver.ProductID)
		require.Equal(t, decUSD(10_000_000), silver.UnitAmount)
		require.Equal(t, catalog.Currency("USD"), silver.Currency)
		all, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), iw.alpha, "ListSubscriptions", billing.SubscriptionListParams{})
		require.NoError(t, err)
		require.Len(t, all.Items, 3, "Apply and Apply again land each subscription once")
		for _, want := range []struct {
			customer billing.CustomerID
			ref      string
			price    billing.PriceID
		}{{customerOf(iw.alice), alice, gold.ID}, {customerOf(iw.bob), bob, silver.ID}, {billing.CustomerID(uuid.MustParse(carol.ID)), legacy, gold.ID}} {
			subs := iw.subscriptions(t, want.customer)
			require.Len(t, subs, 1)
			require.Equal(t, want.ref, *subs[0].RailSubscriptionID)
			require.Equal(t, want.price, *subs[0].PriceID)
			// Landed awaiting NMI's read, which the running fleet makes.
			eventually(t, func() bool {
				current := iw.subscriptions(t, want.customer)
				return len(current) == 1 && current[0].Status == billing.SubscriptionActive && subscriptionReadState(t, iw.world, current[0].ID) == "verified"
			}, 3*time.Minute, 100*time.Millisecond, "a read of NMI settles %s", want.ref)
		}
		require.True(t, iw.entitled(t, billing.CustomerID(uuid.MustParse(carol.ID)), "member:gold"))
		records := iw.records(t, imp.ID)
		require.Equal(t, billing.PSPImportCustomer, records[vault].Kind, "the vault's record is its staged customer")
		require.Equal(t, "manual", deref(records[vault].LinkedVia))
		eventually(t, func() bool {
			return iw.records(t, imp.ID)[legacy].Status == billing.PSPImportRead
		}, time.Minute, 100*time.Millisecond, "the landed schedule is read")
		require.Len(t, iw.nmi.Sales(), 3, "the seeded sales only: nothing was charged")
		require.Empty(t, iw.nmi.Calls())
		require.Empty(t, iw.nmi.Unexpected())
		require.Equal(t, 2, counts["POST /v1/psp-imports/"+imp.ID.String()+"/apply"], "Apply and Apply again")
		require.Equal(t, 1, counts["POST /v1/psp-imports/"+imp.ID.String()+"/link"], "the manual link")
		require.Equal(t, 1, counts["POST /v1/provider-prices"])
		require.Equal(t, 1, counts["GET /v1/prices/"+gold.ID.String()+"/verification"], "Verify reads the price's verification")
		verified, err := invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", gold.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusInSync, verified.Provider.SyncStatus)
	})

	t.Run("OR-J38-S33/console-orphaned-signup-lands-after-mapping", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		start := tw.clock.Now().Add(-time.Hour)
		customer := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
		sub := tw.stripe.AddSubscription(customer, "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(sub, "user_id", tw.alice.ID, start)
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, "price.unmapped", tw.orphan(t, sub).Kind)
		incident := tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["price_gold"]
		require.Equal(t, billing.IncidentOpen, incident.Status)
		product := tw.stripeProduct(t, "gold", "member:gold")

		consoleBrowser(t, tw.authorityWorld,
			map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, tw.authorityWorld), "owner": tw.aliceToken}, "subscription": sub, "incident": incident.ID.String()},
			map[string]consoleAction{"settle": func(ctx context.Context) (any, error) { return nil, settleJobs(ctx, tw.fleet, kindPlace, kindConverge) }},
			"console-orphaned-signup-lands-after-mapping")

		subs := tw.subscriptions(t, customerOf(tw.alice))
		require.Len(t, subs, 1)
		require.Equal(t, sub, *subs[0].RailSubscriptionID)
		price, err := invoke[*billing.Price](t.Context(), tw.alpha, "GetPrice", *subs[0].PriceID)
		require.NoError(t, err)
		require.Equal(t, product, price.ProductID)
		require.True(t, price.Archived)
		require.True(t, tw.entitled(t, customerOf(tw.alice), "member:gold"))
		require.Empty(t, tw.orphans(t), "it landed: its item cleared")
		require.Equal(t, billing.IncidentResolved, tw.incidentsOf(t, incidents.OrphanUnplaced, "price.unmapped:")["price_gold"].Status)
	})

	t.Run("OR-J38-S85/console-dashboard-shows-merchant-units-at-their-scale", func(t *testing.T) {
		// Alice buys a pack of each of alpha's units, CREDITS (scale 2) and
		// GOLD (scale 0), by card: credit held in units the registry does not
		// know.
		s, _ := unitPaymentWorld(t)
		credits := s.pack(t, "credits-20", "CREDITS", 2000, 365, unitPrice{"usd", 20_000_000, "USD"})
		gold := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
		s.buy(t, credits["usd"], 20_000_000, "console-buy-credits")
		s.buy(t, gold["usd"], 20_000_000, "console-buy-gold")
		staff := consoleStaff(t, s.a, "console-metrics", billing.MerchantMetricsRead, billing.MerchantConfigRead)
		counts := consoleBrowser(t, s.a, map[string]any{"tokens": map[string]string{"staff": staff}}, nil, "console-dashboard-shows-merchant-units")
		require.NotZero(t, counts["GET /v1/configuration"], "the dashboard reads the declared units")
	})

	t.Run("OR-J38-S99/console-overview-asks-for-a-payment-provider-until-one-is-armed", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		staff := consoleStaff(t, a, "console-setup", billing.MerchantMetricsRead, billing.MerchantConfigRead, billing.MerchantConfigManage)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}},
			map[string]consoleAction{"arm": func(ctx context.Context) (any, error) {
				return invoke[*billing.PSP](ctx, a.alphaRemote, "CreatePSP", pspInput())
			}},
			"console-overview-asks-for-a-payment-provider-until-one-is-armed")
		require.NotZero(t, counts["GET /v1/psps"], "the overview reads the PSPs")
		status, raw := a.request(t, http.MethodGet, "/v1/psps", staff, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var psps struct {
			Data []struct{ Armed bool }
		}
		require.NoError(t, json.Unmarshal(raw, &psps))
		require.Len(t, psps.Data, 1)
		require.True(t, psps.Data[0].Armed, "the PSP the fixture added is armed: %s", raw)
	})

	t.Run("OR-J38-S34/console-failed-pull-and-read-only-access", func(t *testing.T) {
		iw := bootImportWorld(t, "nmi", "stripe")
		iw.stripe.Intercept(func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bearer sk_test_import" },
			func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				return answer(r, http.StatusUnauthorized, `{"error":{"type":"invalid_request_error","message":"Invalid API Key provided"}}`), nil
			})
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		iw.start(t)
		nmiImport := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		stripeImport := iw.await(t, iw.started(t, "stripe").ID, billing.PSPImportFailed)
		require.Equal(t, billing.PSPImportCredentialsRejected, *stripeImport.ErrorCode)

		counts := consoleBrowser(t, iw.authorityWorld,
			map[string]any{
				"tokens": map[string]string{
					"reader": consoleStaff(t, iw.authorityWorld, "console-reader", billing.MerchantConfigRead),
					"config": consoleStaff(t, iw.authorityWorld, "console-config", billing.MerchantConfigRead, billing.MerchantConfigManage),
				},
				"nmiImport": nmiImport.ID.String(), "stripeImport": stripeImport.ID.String(),
			},
			nil, "console-failed-pull-and-read-only-access")

		require.Empty(t, writes(counts), "reading every page writes nothing")
		require.Empty(t, iw.records(t, stripeImport.ID), "a refused pull stages nothing")
		prices, err := invoke[*billing.ListPage[billing.Price]](t.Context(), iw.alpha, "ListPrices", billing.PriceListParams{})
		require.NoError(t, err)
		require.Empty(t, prices.Items)
		require.Empty(t, iw.subscriptions(t, customerOf(iw.alice)))
	})
}

// The console's actions on a customer's money and access: cancels, refunds,
// incident records and erasure holds.
func TestMerchantConsoleActions(t *testing.T) {
	t.Run("OR-J38-S41/console-cancel-says-what-ends-and-a-cleared-hold-confirms", func(t *testing.T) {
		directory := &switchedDirectory{}
		a, _, sub := purchasedMembershipWith(t, 24, func(w *world) {
			directory.Lookup = w.deps.UserInfo
			w.deps.UserInfo = directory
		}, merchantHourly(5))
		// Staff lists name each row's customer; with the directory down they
		// still list, by customer id.
		contacts := func() []*billing.CustomerContact {
			subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alphaRemote, "ListSubscriptions", billing.SubscriptionListParams{})
			require.NoError(t, err)
			invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alphaRemote, "ListInvoices", billing.InvoiceListParams{})
			require.NoError(t, err)
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alphaRemote, "ListPayments", billing.PaymentListParams{})
			require.NoError(t, err)
			require.Len(t, subs.Items, 1)
			require.Len(t, invoices.Items, 1)
			require.Len(t, payments.Items, 1)
			return []*billing.CustomerContact{subs.Items[0].CustomerContact, invoices.Items[0].CustomerContact, payments.Items[0].CustomerContact}
		}
		named := contacts()
		for _, contact := range named {
			require.NotNil(t, contact)
			require.Equal(t, a.alice.Email, *contact.Email)
		}
		// The console names a customer by username, else email.
		who := a.alice.Email
		if named[0].Username != nil {
			who = *named[0].Username
		}
		// The customer's own lists carry no contact.
		for _, path := range []string{"/v1/me/subscriptions", "/v1/me/payments", "/v1/me/invoices"} {
			status, raw := a.request(t, http.MethodGet, path, a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.NotContains(t, string(raw), a.alice.Email, path)
			var page struct {
				Data []struct {
					CustomerContact *billing.CustomerContact `json:"customer_contact"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(raw, &page), path)
			for _, item := range page.Data {
				require.Nil(t, item.CustomerContact, path)
			}
		}
		directory.down.Store(true)
		same(t, []*billing.CustomerContact{nil, nil, nil}, contacts())
		directory.down.Store(false)
		a.clock.Advance(time.Hour)
		grants := destructiveAccesses(t, a, 6, "console-hold-access")
		for _, grant := range grants[:5] {
			{
				_, err := a.alphaRemote.Entitlements().Revoke(t.Context(), grant.ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
				require.NoError(t, err)
			}
		}
		{
			_, err := a.alphaRemote.Entitlements().Revoke(t.Context(), grants[5].ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
			require.Error(t, err, "the sixth revoke trips the merchant's breaker")
		}
		trip := onlyTrip(t, a.alpha)
		// An open incident with a long action, as an undeclared PSP account
		// raises.
		raise(t, a.world, incidentDB(t, a.world), incidents.Incident{Type: incidents.ConfigInvalid, Subject: merchantdocs.UndeclaredAccountSubject + "accounts/nmi/0000000",
			Action: "accounts/nmi/0000000: nmi account 0000000 has no declared credentials but holds 2 cards in its vault, 0 subscriptions it bills itself and 0 subscriptions OpenRails renews on it; declare the account's credentials under any PSP key."})
		// Someone other than the staff member whose revoke tripped it, holding
		// root's permissions.
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(a.alice.ID), iam.RootPersona().OwnerRole())

		missing := map[string]string{"customer": billing.CustomerID(uuid.New()).String(), "subscription": billing.SubscriptionID(uuid.New()).String(), "payment": billing.PaymentID(uuid.New()).String()}
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": a.aliceToken}, "subscription": sub.ID.String(), "customer": sub.CustomerID.String(), "who": who, "missing": missing},
			nil, "console-cancel-says-what-ends-and-a-cleared-hold-confirms")
		require.NotZero(t, counts["GET /v1/subscriptions/"+sub.ID.String()+"/change/options"])
		require.Equal(t, 1, counts["POST /v1/subscriptions/"+sub.ID.String()+"/cancel"])
		require.Equal(t, 1, counts["POST /v1/incidents/"+trip.ID.String()+"/resolve"])
		ended, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, ended.Status)
		require.NotNil(t, ended.EndedAt)
		require.False(t, ended.EndedAt.After(a.clock.Now()), "End access now ended it")
		require.Equal(t, billing.IncidentResolved, incidentByID(t, a.alpha, trip.ID).Status)
	})

	t.Run("OR-J38-S121/console-incident-records-cancel-and-refund-or-dismiss-one-by-one-and-retry-a-failed-one", func(t *testing.T) {
		w := newDupWorld(t)
		// A third schedule on the member's card: a second record beside the
		// one the first two raise.
		third := w.p.core.AddSchedule(nmimock.Schedule{Vault: w.kept.vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: w.now.Add(-5 * claimDay),
			NextBilling: w.now.Add(2 * claimDay), Order: "third-" + w.kept.vault})
		w.p.core.AddScheduleSale(third, w.now.Add(-5*claimDay))
		res := w.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: w.kept.customer}},
			Subscriptions: []billing.DeclaredSubscription{w.subscription(claimed{customer: w.kept.customer, schedule: third, vault: w.kept.vault}, "legacy-third", nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		w.read(t, third)
		thirdSub := w.subscriptionOf(t, third)
		found, records := w.duplicates(t, "")
		require.Len(t, found, 1)
		require.Len(t, records, 2, "the second and the third each duplicate the first")
		armDestructive(t, w.a, true)
		setWritePosture(t, w.a.world, "readonly", w.a.alpha.MerchantID())
		dismissed := duplicatePair(thirdSub, w.keptSub)

		// Approving cancels and refunds: it also needs customer support's manage.
		// Cancel is a person canceling the approval's held operations.
		var canceled []billing.ProviderOperationID
		cancel := func(ctx context.Context) (any, error) {
			items, err := invoke[*billing.ListPage[billing.IncidentItem]](ctx, w.a.alpha, "ListIncidentItems", found[0].ID, billing.IncidentItemListParams{})
			if err != nil {
				return nil, err
			}
			for _, item := range items.Items {
				if item.Key != w.subject() || len(item.Operations) == 0 {
					continue
				}
				status, raw, err := w.a.do(ctx, http.MethodPost, "/v1/provider-operations/cancel", w.a.aliceToken,
					billing.CancelProviderOperationsParams{IDs: item.Operations, Reason: "not now"}, nil)
				if err == nil && status != http.StatusOK {
					err = fmt.Errorf("cancel: %d %s", status, raw)
				}
				canceled = item.Operations
				return nil, err
			}
			return nil, errors.New("no approved record holds operations")
		}
		counts := consoleBrowser(t, w.a, map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, w.a, billing.MerchantCustomerManage)},
			"incident": found[0].ID.String(), "approve": w.subject(), "dismiss": dismissed, "customer": w.kept.customer.String(), "kept": w.keptSub.String()},
			map[string]consoleAction{"cancel": cancel}, "console-incident-records-cancel-and-refund-or-dismiss-one-by-one-and-retry-a-failed-one")
		require.Equal(t, 1, counts["POST /v1/incidents/"+found[0].ID.String()+"/dismiss"], "a dismissal clears its record")
		require.Equal(t, 2, counts["POST /v1/incidents/"+found[0].ID.String()+"/actions/cancel_and_refund"], "the approval cancels and refunds the other; its retry stops and refunds anew")

		dup := w.stored(t, claimed{schedule: w.second})
		require.Equal(t, string(billing.SubscriptionEnded), dup.Status, "canceled in OpenRails")
		require.Contains(t, cancelReason(t, w.a.world, w.a.alpha.MerchantID().UUID(), w.dupSub.UUID()), "duplicate of "+w.keptSub.String())
		require.True(t, w.p.core.ScheduleLive(w.second), "read-only: the delete is held")
		require.Equal(t, []int64{0, 0}, refundedCents(w.p.core, w.secondSales), "read-only: the refunds are held")
		require.Equal(t, string(billing.SubscriptionActive), w.stored(t, claimed{schedule: third}).Status, "a dismissal changes no subscription")
		require.Equal(t, string(billing.SubscriptionActive), w.stored(t, w.kept).Status)
		// The approved item names who approved it and stays open; its held
		// work canceled, it was approved again, and waits on the retry's.
		open, items := w.duplicates(t, "")
		require.Len(t, open, 1)
		require.Len(t, items, 2)
		for _, item := range items {
			if item.Key == dismissed {
				require.NotNil(t, item.ClearedAt, item.Key)
				require.NotNil(t, item.DismissedAt, "dismissed, with why")
				continue
			}
			require.Nil(t, item.DismissedAt, "approved, not dismissed")
			require.NotNil(t, item.Action)
			require.Equal(t, string(incidents.ActionCancelAndRefund), *item.Action)
			require.NotNil(t, item.ActedBy)
			require.Len(t, item.Operations, 2, "it clears once the retry's refund and stop run")
			for _, op := range item.Operations {
				require.NotContains(t, canceled, op, "the retry's own operations")
			}
			require.Nil(t, item.ClearedAt, "its work did not run")
			require.False(t, item.ActionFailed, "the retry's operations wait")
			require.Empty(t, item.Actions, "nothing more while they may run")
		}
	})

	t.Run("OR-J38-S162/console-incident-record-partly-done-names-what-did-not-succeed-and-is-dismissed", func(t *testing.T) {
		w := newDupWorld(t)
		armDestructive(t, w.a, true)
		setWritePosture(t, w.a.world, "readonly", w.a.alpha.MerchantID())
		found, records := w.duplicates(t, "")
		require.Len(t, records, 1)
		approve := func() billing.IncidentActionDone {
			t.Helper()
			res, err := invoke[*billing.IncidentActionResult](t.Context(), ownerRemote(t, w.a), "ActOnIncident", found[0].ID, incidents.ActionCancelAndRefund,
				billing.IncidentActionParams{Items: []string{records[0].Key}, Reason: "billed twice"})
			require.NoError(t, err)
			require.Len(t, res.Done, 1)
			return res.Done[0]
		}
		ops := approve().Operations
		require.Len(t, ops, 2, "the latest refund and the delete")
		ids := make([]uuid.UUID, len(ops))
		for i, op := range ops {
			ids[i] = op.UUID()
		}
		// The refund never goes out: a person cancels it while it waits. The
		// delete runs.
		var undone billing.ProviderOperationID
		require.NoError(t, w.a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = ANY($2) AND intent_type = 'refund' ORDER BY id LIMIT 1", w.a.alpha.MerchantID().UUID(), ids).Scan(&undone))
		status, raw := w.a.request(t, http.MethodPost, "/v1/provider-operations/cancel", w.a.aliceToken,
			billing.CancelProviderOperationsParams{IDs: []billing.ProviderOperationID{undone}, Reason: "refunded by hand"})
		require.Equal(t, http.StatusOK, status, string(raw))
		setWritePosture(t, w.a.world, "full", w.a.alpha.MerchantID())
		eventually(t, func() bool {
			wakeJobs(t, w.fleet, "openrails.provider_operation")
			return !w.p.core.ScheduleLive(w.second) && slicesEqual(refundedCents(w.p.core, w.secondSales), []int64{0, 0})
		}, time.Minute, 200*time.Millisecond, "NMI deletes the schedule while the canceled refund stays undone")
		settleOperations(t, w.fleet)

		// Its work ended with a refund undone: the record says so and names
		// it, is not approved again, and waits for a person through a
		// converge.
		w.converge(t)
		_, items := w.duplicates(t, "")
		require.Len(t, items, 1)
		require.True(t, items[0].ActionFailed)
		require.Equal(t, []billing.ProviderOperationID{undone}, items[0].FailedOperations)
		require.Empty(t, items[0].Actions, "a partly done approval is not retried")
		require.Nil(t, items[0].ClearedAt)
		again := approve()
		require.Equal(t, billing.IncidentActionSkipped, again.Outcome, "approved again it sends nothing")
		require.NotNil(t, again.Detail)
		require.Contains(t, *again.Detail, undone.String())
		require.Equal(t, []int64{0, 0}, refundedCents(w.p.core, w.secondSales), "nothing more is refunded")

		counts := consoleBrowser(t, w.a, map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, w.a, billing.MerchantCustomerManage)},
			"incident": found[0].ID.String(), "record": records[0].Key, "failed": undone.String()},
			nil, "console-incident-record-partly-done-names-what-did-not-succeed-and-is-dismissed")
		require.Equal(t, 1, counts["POST /v1/incidents/"+found[0].ID.String()+"/dismiss"])
		resolved, items := w.duplicates(t, billing.IncidentResolved)
		require.Len(t, resolved, 1, "its one record dismissed, it resolved")
		require.NotNil(t, resolved[0].ResolvedBy, "as the person's")
		require.NotNil(t, items[0].DismissedAt)
	})

	t.Run("OR-J38-S168/console-settles-a-stuck-nmi-sale-from-its-incident", func(t *testing.T) {
		a, p := newNMIWorld(t)
		chargedPrice, releasedPrice := nmiCheckoutPrice(t, a, "console-charged", false), nmiCheckoutPrice(t, a, "console-released", false)
		p.core.HideSales(1)
		charged := payNMISession(t, a, chargedPrice, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false, "console-charged")
		transaction := p.core.LastSale().TransactionID
		p.core.FailRequests(nmiSaleRequest, http.StatusBadGateway, 1)
		released := payNMISession(t, a, releasedPrice, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), false, "console-released")
		a.clock.Advance(6 * time.Minute)
		for _, session := range []billing.CheckoutSession{charged, released} {
			require.Equal(t, intents.StatusUnknownNeedsVerify, nmiCheckoutOperationFor(t, a, session.ID.UUID(), true).Status)
		}
		// NMI's reads show the charged sale by now.
		p.core.Reveal()
		found, chargedItems := unsettledSales(t, a.alpha, charged.ID.String())
		_, releasedItems := unsettledSales(t, a.alpha, released.ID.String())
		require.Len(t, chargedItems, 1)
		require.Len(t, releasedItems, 1)
		refund := uuid.NewString()
		raise(t, a.world, incidentDB(t, a.world), incidents.Incident{Type: incidents.OperationUnsettled, Subject: intents.RefundUnresolved, Action: "check the refund"},
			incidents.Item{Key: refund, Body: []byte(`{}`)})
		other := incidentsOf(t, a.alpha, incidents.OperationUnsettled, intents.RefundUnresolved, "")
		require.Len(t, other, 1)

		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, a, billing.MerchantCustomerManage)},
			"incident": found.ID.String(), "charged": chargedItems[0].Key, "released": releasedItems[0].Key, "transaction": transaction,
			"other": other[0].ID.String(), "otherItem": refund}, nil, "console-settles-a-stuck-nmi-sale-from-its-incident")
		require.Equal(t, 1, counts["POST /v1/incidents/"+found.ID.String()+"/actions/confirm_sale"])
		require.Equal(t, 1, counts["POST /v1/incidents/"+found.ID.String()+"/actions/release_sale"])
		require.Equal(t, intents.StatusSucceeded, nmiCheckoutOperationFor(t, a, charged.ID.UUID(), false).Status)
		require.Equal(t, intents.StatusFailedTerminal, nmiCheckoutOperationFor(t, a, released.ID.UUID(), false).Status)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customerOf(a.alice), Entitlements: []string{"console-charged:owned", "console-released:owned"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["console-charged:owned"])
		require.False(t, access.Entitlements["console-released:owned"])
		p.money(t, 1, 500)
	})

	t.Run("OR-J38-S123/console-incident-record-actions-need-their-own-permission", func(t *testing.T) {
		w := newDupWorld(t)
		found, records := w.duplicates(t, "")
		require.Len(t, found, 1)
		require.Len(t, records, 1)
		// Configuration's manage without customer support's: a dismissal, no
		// approval. Read-only staff: neither.
		manager := consoleOperator(t, w.a)
		reader := consoleStaff(t, w.a, "console-reader", billing.MerchantConfigRead, billing.MerchantCustomerRead)
		counts := consoleBrowser(t, w.a, map[string]any{"tokens": map[string]string{"staff": manager, "reader": reader},
			"incident": found[0].ID.String(), "item": w.subject()}, nil, "console-incident-record-actions-need-their-own-permission")
		require.NotZero(t, counts["GET /v1/incidents/"+found[0].ID.String()+"/items"])
		require.Empty(t, writes(counts), "looking writes nothing")
	})

	t.Run("OR-J38-S169/console-grant-retried-after-a-lost-answer-grants-once", func(t *testing.T) {
		a, _, sub := purchasedMembershipWith(t, 24)
		staff := consoleStaff(t, a, "console-grants", billing.MerchantCustomerRead, billing.MerchantCustomerManage, billing.MerchantCatalogRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}, "customer": sub.CustomerID.String()},
			nil, "console-grant-retried-after-a-lost-answer-grants-once")
		require.Equal(t, 3, counts["POST /v1/entitlement-grants"])
		// The lost answer's retry granted nothing again: one window per dialog.
		page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{sub.CustomerID}})
		require.NoError(t, err)
		granted := 0
		for _, w := range page.Items {
			if w.SourceType == billing.EntitlementGrantSourceGrant {
				granted++
			}
		}
		require.Equal(t, 2, granted)
	})

	t.Run("OR-J38-S125/console-refund-retried-after-a-lost-answer-refunds-once", func(t *testing.T) {
		a, provider, sub := purchasedMembershipWith(t, 24)
		armDestructive(t, a, true)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		id := paid.Items[0].ID
		staff := consoleStaff(t, a, "console-refunds", billing.MerchantCustomerRead, billing.MerchantCustomerManage)
		// Stripe declines refunds while refusing is on.
		refuse := func(on bool) consoleAction {
			return func(context.Context) (any, error) {
				provider.mu.Lock()
				provider.refuseRefund = on
				provider.mu.Unlock()
				return map[string]bool{"refusing": on}, nil
			}
		}
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}, "payment": id.String()},
			map[string]consoleAction{"refuse-refunds": refuse(true), "allow-refunds": refuse(false)},
			"console-refund-retried-after-a-lost-answer-refunds-once")
		require.Equal(t, 11, counts["POST /v1/payments/"+id.String()+"/refunds"])
		// Each lost answer's retry refunded nothing again, after a reload or an
		// edit; the declined refunds moved nothing and each retry was a refund
		// of its own.
		payment, err := a.alpha.Payments().Get(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, decUSD(9_000_000), payment.AmountRefunded)
		statuses := map[billing.PaymentStatus][]int64{}
		for _, refund := range payment.Refunds {
			statuses[refund.Status] = append(statuses[refund.Status], -parseUSD(t, refund.Amount))
		}
		for _, amounts := range statuses {
			slices.Sort(amounts)
		}
		require.Equal(t, map[billing.PaymentStatus][]int64{billing.PaymentSucceeded: {1_000_000, 1_000_000, 2_000_000, 2_000_000, 3_000_000},
			billing.PaymentFailed: {1_000_000, 2_000_000}}, statuses)
		var cents []int64
		for _, effect := range provider.effects(t) {
			if effect.Kind == "refund" {
				cents = append(cents, effect.Amount)
			}
		}
		slices.Sort(cents)
		require.Equal(t, []int64{100, 100, 200, 200, 300}, cents, "Stripe refunded each once, in cents")

		// A key sent again with other terms names the refund it made.
		key := map[string]string{"Idempotency-Key": "s125-direct"}
		status, raw := a.request(t, http.MethodPost, "/v1/payments/"+id.String()+"/refunds", a.alphaKey.Secret, map[string]any{"amount": "0.5"}, key)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var made billing.Payment
		require.NoError(t, json.Unmarshal(raw, &made))
		reused := reusedRefundKey(t, a, id, "s125-direct", "0.25")
		require.Equal(t, billing.RefundKeyRefunded, reused.State)
		require.NotNil(t, reused.RefundID)
		require.Equal(t, made.ID, *reused.RefundID)
	})

	t.Run("OR-J38-S129/console-refund-still-processing-keeps-its-key", func(t *testing.T) {
		a, provider, sub := purchasedMembershipWith(t, 24)
		armDestructive(t, a, true)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		id := paid.Items[0].ID
		staff := consoleStaff(t, a, "console-refunds", billing.MerchantCustomerRead, billing.MerchantCustomerManage)
		// Billing's refund lock on the payment, held from outside: a refund
		// admitted behind it waits there, nothing booked.
		lock := holdRefundLock(t, a, id)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}, "payment": id.String()},
			map[string]consoleAction{
				"hold-refunds":   func(ctx context.Context) (any, error) { return nil, lock.hold(ctx) },
				"await-admitted": func(ctx context.Context) (any, error) { return nil, lock.awaitWaiting(ctx) },
				"release-refunds": func(ctx context.Context) (any, error) {
					return nil, lock.release(ctx)
				},
			},
			"console-refund-still-processing-keeps-its-key")
		require.Equal(t, 3, counts["POST /v1/payments/"+id.String()+"/refunds"])
		// The first try, once free, refunded; nothing else did.
		payment, err := a.alpha.Payments().Get(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, decUSD(1_000_000), payment.AmountRefunded)
		require.Len(t, payment.Refunds, 1)
		var cents []int64
		for _, effect := range provider.effects(t) {
			if effect.Kind == "refund" {
				cents = append(cents, effect.Amount)
			}
		}
		require.Equal(t, []int64{100}, cents)

		// A first try its caller abandons while it waits ends with no effect,
		// and its key sent again with other terms says so: only then is a new
		// key safe.
		require.NoError(t, lock.hold(t.Context()))
		client := *a.server.Client()
		client.Timeout = 0
		ctx, abandon := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, _, err := a.doWith(ctx, &client, http.MethodPost, "/v1/payments/"+id.String()+"/refunds", a.alphaKey.Secret,
				map[string]any{"amount": "2"}, map[string]string{"Idempotency-Key": "s129-abandoned"})
			done <- err
		}()
		require.NoError(t, lock.awaitWaiting(t.Context()))
		require.Equal(t, billing.RefundKeyInProgress, reusedRefundKey(t, a, id, "s129-abandoned", "1").State)
		abandon()
		require.Error(t, <-done)
		eventually(t, func() bool {
			return refundAdmission(t, a, id, "s129-abandoned") == string(destructive.StateNoEffect)
		}, 30*time.Second, 100*time.Millisecond, "the abandoned try ends with no effect")
		require.NoError(t, lock.release(t.Context()))
		reused := reusedRefundKey(t, a, id, "s129-abandoned", "1")
		require.Equal(t, billing.RefundKeyNoEffect, reused.State)
		require.Nil(t, reused.RefundID)
		payment, err = a.alpha.Payments().Get(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, decUSD(1_000_000), payment.AmountRefunded, "the abandoned try refunded nothing")
	})

	t.Run("OR-J38-S128/console-erasure-hold-resolves-for-one-who-also-manages-customers", func(t *testing.T) {
		// An erasure budget of one an hour: the second erasure waits under the
		// merchant's erasure hold.
		a := newAuthorityWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			w.limits = func(l *destructive.Limits) { l.ErasurePerHour = 1 }
		})
		quietFleet(t, a.world)
		users := []billing.CustomerID{keptCustomer(t, a, "first-erased"), keptCustomer(t, a, "second-erased")}
		config := consoleStaff(t, a, "console-config", billing.MerchantConfigRead, billing.MerchantConfigManage)
		opener := consoleStaff(t, a, "console-opener", billing.MerchantConfigRead, billing.MerchantConfigManage, billing.MerchantCustomerManage)
		support := consoleStaff(t, a, "console-support", billing.MerchantConfigRead, billing.MerchantConfigManage, billing.MerchantCustomerManage)
		for i, id := range users {
			status, raw := a.request(t, http.MethodDelete, "/v1/customers/"+id.String(), opener, nil)
			var result billing.CustomerErasureResult
			require.NoError(t, json.Unmarshal(raw, &result), string(raw))
			if i == 0 {
				require.Equal(t, http.StatusOK, status, string(raw))
				require.Equal(t, billing.CustomerErasureCommitted, result.State)
			} else {
				require.Equal(t, http.StatusAccepted, status, string(raw), "the second erasure waits under the hold")
				require.Equal(t, billing.CustomerErasureHeld, result.State)
			}
		}
		state := func(target billing.CustomerID) string {
			t.Helper()
			var state string
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT state FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+
				" WHERE merchant_id = $1 AND kind = 'erase_contact' AND target = $2 ORDER BY admission_sequence DESC LIMIT 1", a.alpha.MerchantID().UUID(), target.String()).Scan(&state))
			return state
		}
		require.Equal(t, "reserved", state(users[1]), "the second erasure waits")
		hold := onlyErasureHold(t, a.alpha)
		require.Equal(t, "hour", hold.Evidence["window"])
		require.EqualValues(t, 1, hold.Evidence["limit"])

		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": config, "opener": opener, "support": support}, "hold": hold.ID.String()}, nil,
			"console-erasure-hold-resolves-for-one-who-also-manages-customers")
		require.Equal(t, 1, counts["POST /v1/incidents/"+hold.ID.String()+"/resolve"], "only the eligible person submitted a reset")
		require.Equal(t, billing.IncidentResolved, incidentByID(t, a.alpha, hold.ID).Status)
		eventually(t, func() bool { return state(users[1]) == "succeeded" }, 30*time.Second, 100*time.Millisecond,
			"the waiting erasure runs once the hold is resolved")
	})
}

// The console's lists: customers, subscriptions, payments and invoices.
func TestMerchantConsoleLists(t *testing.T) {
	t.Run("OR-J38-S53/console-names-customers-by-username-then-email", func(t *testing.T) {
		a, _, sub := purchasedMembershipWith(t, 24)
		alice, err := a.alpha.Customers().Get(t.Context(), sub.CustomerID)
		require.NoError(t, err)
		require.NotNil(t, alice.Contact)
		// Two customers no directory holds, named by the merchant's own copy:
		// one by username, one by email alone.
		tag := uuid.NewString()[:8]
		carol, dave := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		for _, id := range []billing.CustomerID{carol, dave} {
			_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: id, Currency: walletUnit, Amount: decCredits(1000), Source: "host", SourceID: "named-" + id.String()}})
			require.NoError(t, err)
		}
		declareContact(t, a.alpha, carol, "carol-"+tag, "carol-"+tag+"@declared.invalid")
		declareContact(t, a.alpha, dave, "", "dave-"+tag+"@declared.invalid")
		staff := consoleStaff(t, a, "console-support", billing.MerchantCustomerRead, billing.MerchantConfigRead, billing.MerchantCatalogRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff},
			"named":      []string{deref(alice.Contact.Username), "carol-" + tag, "dave-" + tag + "@declared.invalid"},
			"ids":        []string{sub.CustomerID.String(), carol.String(), dave.String()},
			"subscriber": deref(alice.Contact.Username)}, nil,
			"console-names-customers-by-username-then-email")
		require.Empty(t, writes(counts), "reading pages writes nothing")
	})

	t.Run("OR-J38-S54/console-customers-are-a-customer-book", func(t *testing.T) {
		a, _, sub := purchasedMembershipWith(t, 24)
		alice, err := a.alpha.Customers().Get(t.Context(), sub.CustomerID)
		require.NoError(t, err)
		require.NotNil(t, alice.Contact)
		// Carol and thirty more customers hold credit, not access: no member.
		tag := uuid.NewString()[:8]
		carol := billing.CustomerID(uuid.New())
		grants := []billing.CreateCreditGrantParams{{CustomerID: carol, Currency: walletUnit, Amount: decCredits(100), Source: "host", SourceID: "book-carol"}}
		for i := range 30 {
			grants = append(grants, billing.CreateCreditGrantParams{CustomerID: billing.CustomerID(uuid.New()), Currency: walletUnit, Amount: decCredits(100), Source: "host", SourceID: fmt.Sprintf("book-%d", i)})
		}
		_, err = a.alpha.Customers().Credit(t.Context(), grants)
		require.NoError(t, err)
		declareContact(t, a.alpha, carol, "carol-"+tag, "carol-"+tag+"@declared.invalid")
		status, raw := a.request(t, http.MethodGet, "/v1/customers?members=true", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var members billing.ListPage[billing.Customer]
		require.NoError(t, json.Unmarshal(raw, &members))
		require.Len(t, members.Items, 1, "only the customer holding access now")
		require.Equal(t, sub.CustomerID, members.Items[0].ID)
		byPrefix, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), a.alphaRemote, "ListCustomers", billing.CustomerListParams{Search: carol.String()[:8]})
		require.NoError(t, err)
		require.NotEmpty(t, byPrefix.Items)
		require.Equal(t, carol, byPrefix.Items[0].ID, "the customer whose id begins with it first")
		staff := consoleStaff(t, a, "console-support", billing.MerchantCustomerRead, billing.MerchantConfigRead, billing.MerchantCatalogRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff},
			"member": deref(alice.Contact.Username), "memberId": sub.CustomerID.String(), "spent": "$10.00",
			"carol": map[string]string{"id": carol.String(), "username": "carol-" + tag, "email": "carol-" + tag + "@declared.invalid"}}, nil,
			"console-customers-are-a-customer-book")
		require.NotZero(t, counts["GET /v1/customers"])
		require.Empty(t, writes(counts), "reading pages writes nothing")
	})

	t.Run("OR-J38-S126/console-subscription-dates-filter-the-days-the-list-shows", func(t *testing.T) {
		a, _, _ := purchasedMembershipWith(t, 24)
		status, raw := a.request(t, http.MethodGet, "/v1/subscriptions", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var page struct {
			Data []struct {
				StartedAt time.Time `json:"started_at"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(raw, &page))
		require.Len(t, page.Data, 1)
		staff := consoleStaff(t, a, "console-support", billing.MerchantCustomerRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}, "started": page.Data[0].StartedAt.Format(time.RFC3339Nano)}, nil,
			"console-subscription-dates-filter-the-days-the-list-shows")
		require.Empty(t, writes(counts), "filtering writes nothing")
	})

	t.Run("OR-J38-S122/console-shared-cards-name-each-account-on-a-card", func(t *testing.T) {
		w := newSharedCardWorld(t)
		staff := consoleStaff(t, w.a, "console-support", billing.MerchantCustomerRead, billing.MerchantConfigRead, billing.MerchantCatalogRead)
		person := func(name string) map[string]string {
			return map[string]string{"id": w.members()[name].customer.String(), "email": w.email(name)}
		}
		counts := consoleBrowser(t, w.a, map[string]any{"tokens": map[string]string{"staff": staff},
			"ann": person("ann"), "ben": person("ben"), "cat": person("cat"), "eve": person("eve")}, nil,
			"console-shared-cards-name-each-account-on-a-card")
		require.NotZero(t, counts["GET /v1/shared-cards"])
		require.Empty(t, writes(counts), "reading pages writes nothing")
	})

	t.Run("OR-J38-S55/console-subscriptions-name-product-amount-and-state", func(t *testing.T) {
		c := newClaimWorld(t)
		price, err := invoke[*billing.Price](t.Context(), c.a.alpha, "GetPrice", c.price)
		require.NoError(t, err)
		start := c.now.Add(-20 * claimDay)
		// A member whose source kept the product, not the price, and one who
		// canceled herself.
		unpriced := c.schedule(t, start, c.now.Add(claimDay))
		vault := c.p.core.Vault(unpriced.vault)
		quit := c.schedule(t, start.Add(-30*claimDay), start)
		c.p.core.DeleteSchedule(quit.schedule)
		res := c.post(t, billing.DeclaredBilling{
			Customers:      []billing.DeclaredCustomer{{Customer: unpriced.customer}, {Customer: quit.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-unpriced", Customer: unpriced.customer, Rail: "nmi", RailCustomerRef: unpriced.vault, RailMethodRef: vault.BillingID}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "unpriced", Customer: unpriced.customer, Product: price.ProductID, Rail: "nmi", RailSubscriptionID: unpriced.schedule},
				c.subscription(quit, "quit", &billing.DeclaredEnd{At: start, EndReason: billing.EndReasonUser})},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		tag := uuid.NewString()[:8]
		declareContact(t, c.a.alpha, unpriced.customer, "unpriced-"+tag, "")
		declareContact(t, c.a.alpha, quit.customer, "quit-"+tag, "")

		// The API names each one's product, state and terms.
		listed := func(query string) []map[string]any {
			t.Helper()
			status, raw := c.a.request(t, http.MethodGet, "/v1/subscriptions?"+query, c.a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var page struct {
				Data []map[string]any `json:"data"`
			}
			require.NoError(t, json.Unmarshal(raw, &page))
			return page.Data
		}
		one := func(query string) map[string]any {
			t.Helper()
			rows := listed(query)
			require.Len(t, rows, 1, query)
			return rows[0]
		}
		held := one("customer_id=" + unpriced.customer.String())
		product, _ := held["product"].(map[string]any)
		require.NotNil(t, product, "the product it grants, though its price is unknown")
		require.Equal(t, "NMI membership", product["display_name"])
		require.Equal(t, "active", held["status"])
		heldID, err := billing.ParseSubscriptionID(held["id"].(string))
		require.NoError(t, err)
		require.Equal(t, "unverified", subscriptionReadState(t, c.a.world, heldID))
		require.Equal(t, false, held["cancel_at_period_end"])
		require.Contains(t, held, "terms")
		require.Nil(t, held["terms"], "no terms until its provider is read")
		ended := one("customer_id=" + quit.customer.String())
		require.Equal(t, "ended", ended["status"])
		require.Nil(t, ended["dunning_state"])
		require.Equal(t, false, ended["cancel_at_period_end"])
		require.Equal(t, "user", ended["end_reason"])
		require.Equal(t, ended["id"], one("status=ended")["id"])
		require.Equal(t, held["id"], one("status=active&product_id=" + price.ProductID.String())["id"])
		require.Empty(t, listed("status=active&cancel_at_period_end=true"))
		require.Len(t, listed("sort=started_at"), 2)

		staff := consoleStaff(t, c.a, "console-support", billing.MerchantCustomerRead, billing.MerchantConfigRead, billing.MerchantCatalogRead)
		counts := consoleBrowser(t, c.a, map[string]any{"tokens": map[string]string{"staff": staff},
			"unpriced": "unpriced-" + tag, "quit": "quit-" + tag, "quitId": ended["id"]}, nil,
			"console-subscriptions-name-product-amount-and-state")
		require.Empty(t, writes(counts), "reading pages writes nothing")

		// Read from NMI: what the schedule bills, a week, over a month.
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND price_id IS NOT NULL", uuid.MustParse(strings.TrimPrefix(held["id"].(string), "sub_"))) == 1
		}, 20*time.Second, 20*time.Millisecond)
		terms, _ := one("customer_id=" + unpriced.customer.String())["terms"].(map[string]any)
		require.NotNil(t, terms)
		require.Equal(t, "10", terms["amount"])
		require.Equal(t, "USD", terms["currency"])
		require.EqualValues(t, 168, terms["interval_hours"])
		require.Equal(t, "43.333333", terms["monthly_amount"], "a week is 52/12 to a month")
	})

	t.Run("OR-J38-S56/console-payments-list-every-charge", func(t *testing.T) {
		a, provider, sub := purchasedMembershipWith(t, 24)
		require.NotNil(t, sub.PriceID)
		// Bob's card is declined buying the same membership.
		declined := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "0002", Decline: "insufficient_funds"})
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: *sub.PriceID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Payment: &billing.PaymentParams{Token: declined}}
		_, _ = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, input, map[string]string{"Idempotency-Key": "declined-purchase"})
		attempts := func(query string) []map[string]any {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/payment-attempts?"+query, a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var page struct {
				Data []map[string]any `json:"data"`
			}
			require.NoError(t, json.Unmarshal(raw, &page))
			return page.Data
		}
		charges := attempts("kind=initial")
		require.Len(t, charges, 2, "the approved purchase and the declined one")
		var paid map[string]any
		for _, c := range charges {
			contact, _ := c["customer_contact"].(map[string]any)
			require.NotNil(t, contact, "each names its customer")
			if c["outcome"] == "approved" {
				paid = c
			}
		}
		require.NotNil(t, paid)
		found := attempts("transaction_id=" + paid["transaction_id"].(string))
		require.Len(t, found, 1, "a transaction id finds its charge")
		alice, err := a.alpha.Customers().Get(t.Context(), sub.CustomerID)
		require.NoError(t, err)
		bob, err := a.alpha.Customers().Get(t.Context(), billing.CustomerID(uuid.MustParse(a.bob.ID)))
		require.NoError(t, err)
		staff := consoleStaff(t, a, "console-support", billing.MerchantCustomerRead, billing.MerchantConfigRead, billing.MerchantCatalogRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff},
			"paid": deref(alice.Contact.Username), "declined": deref(bob.Contact.Username), "payment": paid["payment_id"]}, nil,
			"console-payments-list-every-charge")
		require.Empty(t, writes(counts), "reading pages writes nothing")
	})

	t.Run("OR-J38-S57/console-invoices-name-their-origin-and-find-a-customer", func(t *testing.T) {
		a, _, sub := purchasedMembershipWith(t, 24)
		alice, err := a.alpha.Customers().Get(t.Context(), sub.CustomerID)
		require.NoError(t, err)
		staff := consoleStaff(t, a, "console-support", billing.MerchantCustomerRead, billing.MerchantConfigRead, billing.MerchantCatalogRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff},
			"buyer": deref(alice.Contact.Username), "customer": sub.CustomerID.String()}, nil,
			"console-invoices-name-their-origin-and-find-a-customer")
		require.Empty(t, writes(counts), "reading pages writes nothing")
	})

	t.Run("OR-J38-S58/console-customer-page-shows-spending-limits-where-credit-is-sold", func(t *testing.T) {
		// A merchant selling credit: Alice's page shows what she may run up
		// and spend, and staff set her limit there.
		s, _ := unitPaymentWorld(t)
		credits := s.pack(t, "credits-20", "CREDITS", 2000, 365, unitPrice{"usd", 20_000_000, "USD"})
		s.buy(t, credits["usd"], 20_000_000, "limits-buy-credits")
		staff := consoleStaff(t, s.a, "console-support", billing.MerchantCustomerRead, billing.MerchantCustomerManage, billing.MerchantConfigRead, billing.MerchantCatalogRead)
		counts := consoleBrowser(t, s.a, map[string]any{"tokens": map[string]string{"staff": staff}, "customer": s.alice.String()}, nil,
			"console-customer-page-shows-spending-limits-where-credit-is-sold")
		require.NotZero(t, counts["PATCH /v1/customers/"+s.alice.String()], "the limit is set from her page")
		customer, err := s.a.alpha.Customers().Get(t.Context(), s.alice)
		require.NoError(t, err)
		require.Contains(t, customer.Settings.CreditLimits, billing.CreditLimit{Currency: "USD", Amount: decUSD(25_000_000)})
	})

	t.Run("OR-J38-S100/console-sidebar-is-the-viewports-height-whatever-the-page", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		buyMembership(t, a, a.alpha, p, 24)
		staff := consoleStaff(t, a, "console-shell", billing.MerchantMetricsRead, billing.MerchantConfigRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}}, nil,
			"console-sidebar-is-the-viewports-height-whatever-the-page")
		require.Empty(t, writes(counts), "reading pages writes nothing")
	})
}

// refundLock holds billing's per-payment refund lock (LockAdminRefund's
// advisory lock) from outside the engine, so a refund admitted behind it
// waits there with nothing booked.
type refundLock struct {
	a      *authorityWorld
	key    int64
	target string
	mu     sync.Mutex
	held   *pgxpool.Conn
}

func holdRefundLock(t *testing.T, a *authorityWorld, payment billing.PaymentID) *refundLock {
	t.Helper()
	h := fnv.New64a()
	_, _ = h.Write([]byte("admin_refund:" + payment.UUID().String()))
	key, err := safecast.Convert[int64](h.Sum64() & math.MaxInt64)
	require.NoError(t, err)
	l := &refundLock{a: a, key: key, target: payment.UUID().String()}
	t.Cleanup(func() { _ = l.release(context.Background()) })
	return l
}

func (l *refundLock) hold(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	conn, err := l.a.pool.Acquire(context.WithoutCancel(ctx))
	if err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", l.key); err != nil {
		conn.Release()
		return err
	}
	l.held = conn
	return nil
}

// awaitWaiting returns once a refund of the payment is admitted and waits.
func (l *refundLock) awaitWaiting(ctx context.Context) error {
	return l.await(ctx, func(n int) bool { return n > 0 })
}

// release frees the lock and returns once no refund of the payment waits
// or runs.
func (l *refundLock) release(ctx context.Context) error {
	l.mu.Lock()
	held := l.held
	l.held = nil
	l.mu.Unlock()
	if held == nil {
		return nil
	}
	_, err := held.Exec(ctx, "SELECT pg_advisory_unlock($1)", l.key)
	held.Release()
	if err != nil {
		return err
	}
	return l.await(ctx, func(n int) bool { return n == 0 })
}

// await polls the payment's refund admissions still reserved or started.
func (l *refundLock) await(ctx context.Context, done func(int) bool) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		var n int
		if err := l.a.pool.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{l.a.schema, "destructive_actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND kind = 'refund' AND target = $2 AND state IN ('reserved', 'started')", l.a.alpha.MerchantID().UUID(), l.target).Scan(&n); err != nil {
			return err
		}
		if done(n) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("refund admissions waiting: %d: %w", n, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// refundAdmission is the state of the payment's refund admission of key.
func refundAdmission(t *testing.T, a *authorityWorld, payment billing.PaymentID, key string) string {
	t.Helper()
	var state string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT state FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND action_key = $2", a.alpha.MerchantID().UUID(), "refund:"+payment.UUID().String()+":"+key).Scan(&state))
	return state
}

// reusedRefundKey sends key again for amount, other terms than it was first
// sent with, and returns what the refusal says the key did.
func reusedRefundKey(t *testing.T, a *authorityWorld, payment billing.PaymentID, key, amount string) (out struct {
	State    billing.RefundKeyState `json:"state"`
	RefundID *billing.PaymentID     `json:"refund_id"`
}) {
	t.Helper()
	status, raw := a.request(t, http.MethodPost, "/v1/payments/"+payment.String()+"/refunds", a.alphaKey.Secret,
		map[string]any{"amount": amount}, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
	var refusal struct {
		Error struct {
			Code     billing.ErrorCode `json:"code"`
			Metadata json.RawMessage   `json:"metadata"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &refusal))
	require.Equal(t, billing.CodeIdempotencyKeyReused, refusal.Error.Code)
	require.NoError(t, json.Unmarshal(refusal.Error.Metadata, &out))
	return out
}
