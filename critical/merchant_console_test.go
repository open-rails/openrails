//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/authkit/userinfo"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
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

// consoleStaffIn is consoleStaff of the merchant group names.
func consoleStaffIn(t *testing.T, a *authorityWorld, group iam.GroupRef, name string, perms ...billing.Permission) string {
	t.Helper()
	user := authtest.NewUser(t, a.auth)
	granted := make([]iam.Perm, 0, len(perms))
	for _, p := range perms {
		granted = append(granted, mustPermission(t, string(p)))
	}
	role, err := a.auth.CreateGroupRole(t.Context(), iam.SystemIdentity(), group, iam.NewGroupRole{Name: name, Permissions: granted})
	require.NoError(t, err)
	_, err = a.auth.SetGroupRole(t.Context(), iam.SystemIdentity(), group, iam.UserSubject(user.ID), role.Name)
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
		http.ServeFile(w, r, filepath.Join(directory, "dist", "admin.css"))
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
		if err := iw.engine.Start(t.Context(), openrails.WithRiverClient(iw.fleet)); err != nil {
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
			case jobWaits(j):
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

// writes are the requests that were not reads: a metrics query or batch is
// a read.
func writes(counts map[string]int) map[string]int {
	out := map[string]int{}
	for k, n := range counts {
		if !strings.HasPrefix(k, "GET ") && k != "POST /v1/metrics/query" && k != "POST /v1/metrics/batch" {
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
      monthly: {amount: 20 USD, billing_interval: 1 month}
      launch: {amount: 15 USD, billing_interval: 1 month, archived: true}
    provider_prices:
      ccbill-monthly: {psp: ccbill, flex_id: "` + flex + `", recurring_billing_option_id: "0000000020", amount: 20 USD, billing_interval: 30 days}
  bronze:
    display_name: Bronze
    entitlements: [member:bronze]
    prices:
      monthly: {amount: 5 USD, billing_interval: 1 month}
`))
		require.NoError(t, err)
		receipt, err := iw.alpha.ApplyCatalog(t.Context(), document, billing.ApplyCatalogParams{})
		require.NoError(t, err)
		require.Empty(t, receipt.Conflicts)
		require.Empty(t, receipt.Warnings)
		products, err := iw.alpha.ListProducts(t.Context(), billing.ProductListParams{Keys: []string{"bronze"}})
		require.NoError(t, err)
		require.Len(t, products.Items, 1)
		_, err = iw.alpha.UpdateProduct(t.Context(), products.Items[0].ID, billing.UpdateProductParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		prices, err := iw.alpha.ListPrices(t.Context(), billing.PriceListParams{ProductKey: "gold", Key: "monthly"})
		require.NoError(t, err)
		require.Len(t, prices.Items, 1)

		counts := consoleBrowser(t, iw.authorityWorld,
			map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, iw.authorityWorld)}, "monthly": prices.Items[0].ID, "flex": flex},
			nil, "console-catalog-tree-folds-archived-and-shows-the-document")
		require.NotZero(t, counts["GET /v1/catalog/document"], "the YAML tab reads the catalog's document")
		require.Empty(t, writes(counts), "browsing the tree and opening its dialogs writes nothing")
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
			product, err := iw.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: key, DisplayName: name, Entitlements: []string{"member:" + key}})
			require.NoError(t, err)
			products[key] = product.ID
		}
		gold, err := iw.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: products["gold"], Key: "nmi-gold", PSP: "nmi", PlanID: "gold"})
		require.NoError(t, err)
		iw.noImports(t)

		counts := consoleBrowser(t, iw.authorityWorld,
			map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, iw.authorityWorld)}, "carol": carol.ID, "vault": vault, "gold": gold.ID},
			map[string]consoleAction{"start": consoleStart(t, iw)},
			"console-pull-link-map-apply-lands-once")
		require.Equal(t, 1, counts["POST /v1/merchant/psp-imports"], "the console's Pull creates the import")
		created, err := iw.alpha.ListPSPImports(t.Context(), billing.PSPImportListParams{})
		require.NoError(t, err)
		require.Len(t, created.Items, 1)
		imp := created.Items[0]

		var silver *billing.Price
		prices, err := iw.alpha.ListPrices(t.Context(), billing.PriceListParams{})
		require.NoError(t, err)
		for i, p := range prices.Items {
			if p.Key == "nmi-silver" {
				silver = &prices.Items[i]
			}
		}
		require.NotNil(t, silver, "Map to product created the provider price under its default key")
		require.True(t, silver.Archived, "mapped from an import, it is no tier-change target by default")
		require.Equal(t, products["silver"], silver.ProductID)
		require.EqualValues(t, 10_000_000, silver.UnitAmount)
		require.Equal(t, catalog.Currency("USD"), silver.Currency)
		all, err := iw.alpha.ListSubscriptions(t.Context(), billing.SubscriptionListParams{})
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
			require.Equal(t, billing.SubscriptionActive, subs[0].Status)
		}
		require.True(t, iw.entitled(t, billing.CustomerID(uuid.MustParse(carol.ID)), "member:gold"))
		records := iw.records(t, imp.ID)
		require.Equal(t, "manual", *records[vault].LinkedVia)
		require.Equal(t, billing.PSPImportImported, records[legacy].State)
		require.Len(t, iw.nmi.Sales(), 3, "the seeded sales only: nothing was charged")
		require.Empty(t, iw.nmi.Calls())
		require.Empty(t, iw.nmi.Unexpected())
		require.Equal(t, 2, counts["POST /v1/merchant/psp-imports/"+imp.ID.String()+"/apply"], "Apply and Apply again")
		require.Equal(t, 1, counts["POST /v1/merchant/psp-imports/"+imp.ID.String()+"/link"], "the manual link")
		require.Equal(t, 1, counts["POST /v1/catalog/provider-prices"])
		require.Equal(t, 1, counts["GET /v1/catalog/prices/"+gold.ID.String()+"/verification"], "Verify reads the price's verification")
		verified, err := iw.alpha.VerifyPrice(t.Context(), gold.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusInSync, verified.Provider.SyncStatus)
	})

	t.Run("OR-J38-S31/console-mapping-upload-and-ccbill-price", func(t *testing.T) {
		iw := bootImportWorld(t, "ccbill")
		flex := "681cb38f-afb9-4665-931f-2b896072178a"
		price := func(product, key, rbo string, amount int64, archived bool) *billing.Price {
			t.Helper()
			p, err := iw.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductKey: product, Key: key, PSP: "ccbill", FlexID: flex, RecurringBillingOptionID: rbo,
				UnitAmount: &amount, Currency: "USD", BillingIntervalHours: new(720), Archived: archived})
			require.NoError(t, err)
			return p
		}
		for _, key := range []string{"premium", "basic"} {
			_, err := iw.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{"member:" + key}})
			require.NoError(t, err)
		}
		premium := price("premium", "ccbill-23", "0000000023", 23_000_000, false)
		picked := price("basic", "ccbill-999-a", "0000000999", 9_990_000, false)
		price("basic", "ccbill-999-b", "0000001999", 9_990_000, true)
		carol, dave := authtest.NewUser(t, iw.auth), authtest.NewUser(t, iw.auth)
		signup := iw.clock.Now().Add(-40 * 24 * time.Hour)
		rebilled := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour).Add(18 * time.Hour)
		next := rebilled.Add(30 * 24 * time.Hour)
		// The legacy site's emails are not the directory's: only the
		// merchant's username mapping links these members.
		member := func(u authtest.User, rebill string) string {
			id := iw.ccbill.AddMember(ccbillmock.Member{Username: u.Username, Email: u.Username + "@legacy.invalid", Signup: signup, Rebill: &next})
			iw.ccbill.AddRebill(ccbillmock.Rebill{SubscriptionID: id, At: rebilled, Amount: rebill})
			return id
		}
		m23, m999, unmapped := member(iw.alice, "23.00"), member(carol, "9.99"), member(dave, "23.00")
		iw.start(t)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "ccbill"}})
		_, err := iw.api.UpdatePSPImport(t.Context(), imp.ID, billing.UpdatePSPImportParams{Rules: &[]billing.PSPImportRule{{Fact: "username", Via: billing.PSPImportViaMapping, Mapping: "legacy"}}})
		require.NoError(t, err)
		_, err = iw.api.SetPSPImportMappings(t.Context(), billing.SetPSPImportMappingsParams{Mappings: []billing.PSPImportMapping{{Mapping: "legacy", Key: dave.Username, Customer: new(billing.CustomerID(uuid.MustParse(dave.ID)))}}})
		require.NoError(t, err)
		csv := []string{"mapping,key,customer", "legacy," + iw.alice.Username + "," + iw.alice.ID, "legacy," + carol.Username + "," + carol.ID}
		for i := range 147 {
			csv = append(csv, fmt.Sprintf("legacy,former-member-%03d,%s", i, uuid.NewString()))
		}
		csv = append(csv, "legacy,"+dave.Username+",")

		counts := consoleBrowser(t, iw.authorityWorld,
			map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, iw.authorityWorld)}, "csv": strings.Join(csv, "\r\n") + "\r\n", "blocked": m999, "picked": picked.ID.String()},
			nil, "console-mapping-upload-and-ccbill-price")

		require.Equal(t, 2, counts["POST /v1/merchant/psp-import-mappings"], "150 rows go out 100 a request")
		records := iw.records(t, imp.ID)
		require.Equal(t, "rule:1", *records[m23].LinkedVia)
		require.Equal(t, billing.PSPImportImported, records[m23].State)
		require.Equal(t, billing.PSPImportUnmatched, records[unmapped].State, "the upload deleted its mapping")
		require.Equal(t, picked.ID, *records[m999].ManualPrice)
		require.Equal(t, billing.PSPImportImported, records[m999].State)
		subs := iw.subscriptions(t, customerOf(iw.alice))
		require.Len(t, subs, 1)
		require.Equal(t, premium.ID, *subs[0].PriceID)
		subs = iw.subscriptions(t, billing.CustomerID(uuid.MustParse(carol.ID)))
		require.Len(t, subs, 1)
		require.Equal(t, picked.ID, *subs[0].PriceID, "the price picked by hand")
		require.Empty(t, iw.subscriptions(t, billing.CustomerID(uuid.MustParse(dave.ID))))
	})

	t.Run("OR-J38-S32/console-proposals-group-approve-held-dismiss", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := openPeriod(iw)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.premium(t, "gold")
		carol := authtest.NewUser(t, iw.auth)
		renewed := []string{iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start), iw.nmiMember(t, carol.Email, "gold", "20.00", start)}
		gone := iw.nmiMember(t, iw.bob.Email, "gold", "20.00", start)
		since := start.Add(-24 * time.Hour)
		first := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		iw.apply(t, first.ID)
		// NMI billed two renewals OpenRails has not seen, and deleted a schedule.
		for _, ref := range renewed {
			iw.renewEarly(ref)
		}
		iw.nmi.DeleteSchedule(gone)

		// Approving the access-ending change needs customer support's manage
		// permission, as the cancel route it runs does.
		staff := consoleOperator(t, iw.authorityWorld, billing.MerchantCustomerManage)
		counts := consoleBrowser(t, iw.authorityWorld, map[string]any{"tokens": map[string]string{"staff": staff}, "first": first.ID.String()},
			nil, "console-proposals-group-approve-held-dismiss")
		for _, step := range []string{"link", "apply"} {
			require.Zero(t, counts["POST /v1/merchant/psp-imports/"+first.ID.String()+"/"+step], "the console offers no %s of a superseded import", step)
		}

		imports, err := iw.alpha.ListPSPImports(t.Context(), billing.PSPImportListParams{})
		require.NoError(t, err)
		reconciled := imports.Items[0]
		require.Equal(t, billing.PSPImportApplied, reconciled.Status)
		require.Equal(t, billing.PSPImportProposals{Approved: 2, Dismissed: 1, Superseded: 2}, reconciled.Proposals)
		page, err := iw.alpha.ListProposals(t.Context(), billing.ProposalListParams{Pull: reconciled.ID, Status: "fixed", PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		var run *billing.RunID
		approved := 0
		for _, f := range page.Items {
			if f.Resolution == nil || *f.Resolution != "approved" {
				continue
			}
			approved++
			require.Equal(t, billing.ChangeRecordCharge, f.Change.Kind)
			if run == nil {
				run = f.ApprovalRunID
			}
			require.Equal(t, *run, *f.ApprovalRunID, "Apply approved its corrections under one run")
		}
		require.Equal(t, 2, approved)
		for _, customer := range []billing.CustomerID{customerOf(iw.alice), billing.CustomerID(uuid.MustParse(carol.ID))} {
			require.Equal(t, []int64{20_000_000, 20_000_000}, paidAmounts(t, &trailWorld{iw}, customer), "the missed renewal is recorded once, exactly")
		}
		bob := iw.subscriptions(t, customerOf(iw.bob))
		require.Len(t, bob, 1)
		require.Equal(t, billing.SubscriptionActive, bob[0].Status, "held, then dismissed: access stays")
		require.True(t, iw.entitled(t, customerOf(iw.bob), "member:premium"))
		require.Empty(t, iw.nmi.Calls())
	})

	t.Run("OR-J38-S33/console-parked-signup-lands-after-mapping", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		start := tw.clock.Now().Add(-time.Hour)
		customer := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
		sub := tw.stripe.AddSubscription(customer, "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(sub, "user_id", tw.alice.ID, start)
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)
		require.Equal(t, billing.ParkPriceUnmapped, openPark(t, tw.parks(t, billing.ParkedSubscriptionListParams{}), sub).Reason)
		finding := tw.findings(t, "catalog.price.unmapped")["price_gold"]
		require.Nil(t, finding.ResolvedAt)
		product := tw.stripeProduct(t, "gold", "member:gold")

		consoleBrowser(t, tw.authorityWorld,
			map[string]any{"tokens": map[string]string{"staff": consoleOperator(t, tw.authorityWorld), "owner": tw.aliceToken}, "subscription": sub, "finding": finding.ID.String()},
			map[string]consoleAction{"settle": func(ctx context.Context) (any, error) { return nil, settleJobs(ctx, tw.fleet, kindConverge) }},
			"console-parked-signup-lands-after-mapping")

		subs := tw.subscriptions(t, customerOf(tw.alice))
		require.Len(t, subs, 1)
		require.Equal(t, sub, *subs[0].RailSubscriptionID)
		price, err := tw.alpha.GetPrice(t.Context(), *subs[0].PriceID)
		require.NoError(t, err)
		require.Equal(t, product, price.ProductID)
		require.True(t, price.Archived)
		require.True(t, tw.entitled(t, customerOf(tw.alice), "member:gold"))
		closed := openPark(t, tw.parks(t, billing.ParkedSubscriptionListParams{Released: true}), sub)
		require.NotNil(t, closed.ReleasedAt)
		require.Equal(t, billing.ParkLanded, *closed.ReleasedBy)
		require.Equal(t, subs[0].ID, *closed.Subscription)
		require.Empty(t, tw.parks(t, billing.ParkedSubscriptionListParams{}))
		require.NotNil(t, tw.findings(t, "catalog.price.unmapped")["price_gold"].ResolvedAt)
	})

	t.Run("OR-J38-S41/console-cancel-says-what-ends-and-a-cleared-hold-confirms", func(t *testing.T) {
		directory := &switchedDirectory{}
		a, _, sub := purchasedMembershipWith(t, 24, func(w *world) {
			directory.Lookup = w.deps.UserInfo
			w.deps.UserInfo = directory
		})
		// Staff lists name each row's customer; with the directory down they
		// still list, by customer id.
		contacts := func() []*billing.CustomerContact {
			subs, err := a.alphaRemote.ListSubscriptions(t.Context(), billing.SubscriptionListParams{})
			require.NoError(t, err)
			invoices, err := a.alphaRemote.ListInvoices(t.Context(), billing.InvoiceListParams{})
			require.NoError(t, err)
			payments, err := a.alphaRemote.ListPayments(t.Context(), billing.PaymentListParams{})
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
			require.NotContains(t, string(raw), "customer_contact", path)
		}
		directory.down.Store(true)
		require.Equal(t, []*billing.CustomerContact{nil, nil, nil}, contacts())
		directory.down.Store(false)
		a.clock.Advance(time.Hour)
		var in []billing.CreateCreditGrantParams
		for i := range 6 {
			in = append(in, billing.CreateCreditGrantParams{CustomerID: sub.CustomerID, Currency: "USD", Amount: 100, Source: "critical", SourceID: fmt.Sprintf("console-hold-%d", i)})
		}
		grants, err := a.alpha.CreateCreditGrants(t.Context(), in)
		require.NoError(t, err)
		for _, grant := range grants {
			_, err = a.alphaRemote.RevokeCreditGrant(t.Context(), "", grant.ID, billing.RevokeCreditGrantParams{Reason: "operator correction"})
		}
		require.Error(t, err, "the sixth revoke is held")
		holds, err := a.alpha.ListDestructiveHolds(t.Context(), billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Len(t, holds.Items, 1)
		// An open finding with a long recommendation, as an undeclared PSP
		// account raises.
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			_, err := (&reconcile.PGStore{DB: database, Now: a.clock.Now}).RaiseFinding(ctx, reconcile.RaisedFinding{Type: "consistency.merchant_config.undeclared_account", SubjectKey: "accounts/nmi/0000000", Severity: reconcile.SeverityHigh,
				RecommendedAction: "accounts/nmi/0000000: nmi account 0000000 has no declared credentials but holds 2 cards in its vault, 0 subscriptions it bills itself and 0 subscriptions OpenRails renews on it; declare the account's credentials under any PSP key."})
			return err
		}))
		// Someone other than the held staff member, holding root's permissions.
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(a.alice.ID), iam.RootPersona().OwnerRole())

		missing := map[string]string{"customer": billing.CustomerID(uuid.New()).String(), "subscription": billing.SubscriptionID(uuid.New()).String(), "payment": billing.PaymentID(uuid.New()).String()}
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": a.aliceToken}, "subscription": sub.ID.String(), "customer": sub.CustomerID.String(), "who": who, "missing": missing},
			nil, "console-cancel-says-what-ends-and-a-cleared-hold-confirms")
		require.NotZero(t, counts["GET /v1/admin/subscriptions/"+sub.ID.String()+"/change/options"])
		require.Equal(t, 1, counts["POST /v1/admin/subscriptions/"+sub.ID.String()+"/cancel"])
		require.Equal(t, 1, counts["POST /v1/merchant/destructive-holds/"+holds.Items[0].ID.String()+"/clear"])
		ended, err := a.alpha.GetSubscription(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionStatus("canceled"), ended.Status)
		require.NotNil(t, ended.EndedAt)
		require.False(t, ended.EndedAt.After(a.clock.Now()), "End access now ended it")
		cleared, err := a.alpha.ListDestructiveHolds(t.Context(), billing.DestructiveHoldListParams{IDs: []billing.DestructiveHoldID{holds.Items[0].ID}})
		require.NoError(t, err)
		require.NotNil(t, cleared.Items[0].ClearedAt)
	})

	t.Run("OR-J38-S85/console-dashboard-shows-merchant-units-at-their-scale", func(t *testing.T) {
		// Alice buys a pack of each of alpha's units, CREDITS (scale 2) and
		// GOLD (scale 0), by card: credit held in units the registry does not
		// know.
		s, _ := unitPaymentWorld(t, 0)
		credits := s.pack(t, "credits-20", "CREDITS", 2000, 365, unitPrice{"usd", 20_000_000, "USD"})
		gold := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
		s.buy(t, credits["usd"], 20_000_000, "console-buy-credits")
		s.buy(t, gold["usd"], 20_000_000, "console-buy-gold")
		staff := consoleStaff(t, s.a, "console-metrics", billing.MerchantMetricsRead, billing.MerchantConfigRead)
		counts := consoleBrowser(t, s.a, map[string]any{"tokens": map[string]string{"staff": staff}}, nil, "console-dashboard-shows-merchant-units")
		require.NotZero(t, counts["GET /v1/merchant/configuration"], "the dashboard reads the declared units")
	})

	t.Run("OR-J38-S99/console-overview-asks-for-a-payment-provider-until-one-is-armed", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		staff := consoleStaff(t, a, "console-setup", billing.MerchantMetricsRead, billing.MerchantConfigRead, billing.MerchantConfigManage)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}},
			map[string]consoleAction{"arm": func(ctx context.Context) (any, error) { return a.alphaRemote.CreatePSP(ctx, pspInput()) }},
			"console-overview-asks-for-a-payment-provider-until-one-is-armed")
		require.NotZero(t, counts["GET /v1/merchant/psps"], "the overview reads the PSPs")
		status, raw := a.request(t, http.MethodGet, "/v1/merchant/psps", staff, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var psps struct {
			Data []struct{ Armed bool }
		}
		require.NoError(t, json.Unmarshal(raw, &psps))
		require.Len(t, psps.Data, 1)
		require.True(t, psps.Data[0].Armed, "the PSP the fixture added is armed: %s", raw)
	})

	t.Run("OR-J38-S53/console-names-customers-by-username-then-email", func(t *testing.T) {
		a, _, sub := purchasedMembershipWith(t, 24)
		alice, err := a.alpha.GetCustomer(t.Context(), sub.CustomerID)
		require.NoError(t, err)
		require.NotNil(t, alice.Contact)
		// Two customers no directory holds, named by the merchant's own copy:
		// one by username, one by email alone.
		tag := uuid.NewString()[:8]
		carol, dave := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		for _, id := range []billing.CustomerID{carol, dave} {
			_, err := a.alpha.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: id, Currency: "USD", Amount: 1000, Source: "host", SourceID: "named-" + id.String()}})
			require.NoError(t, err)
		}
		declareContact(t, a.pool, a.schema, a.alpha.MerchantID(), carol, "carol-"+tag, "carol-"+tag+"@declared.invalid")
		declareContact(t, a.pool, a.schema, a.alpha.MerchantID(), dave, "", "dave-"+tag+"@declared.invalid")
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
		alice, err := a.alpha.GetCustomer(t.Context(), sub.CustomerID)
		require.NoError(t, err)
		require.NotNil(t, alice.Contact)
		// Carol and thirty more customers hold credit, not access: no member.
		tag := uuid.NewString()[:8]
		carol := billing.CustomerID(uuid.New())
		grants := []billing.CreateCreditGrantParams{{CustomerID: carol, Currency: "USD", Amount: 100, Source: "host", SourceID: "book-carol"}}
		for i := range 30 {
			grants = append(grants, billing.CreateCreditGrantParams{CustomerID: billing.CustomerID(uuid.New()), Currency: "USD", Amount: 100, Source: "host", SourceID: fmt.Sprintf("book-%d", i)})
		}
		_, err = a.alpha.CreateCreditGrants(t.Context(), grants)
		require.NoError(t, err)
		declareContact(t, a.pool, a.schema, a.alpha.MerchantID(), carol, "carol-"+tag, "carol-"+tag+"@declared.invalid")
		status, raw := a.request(t, http.MethodGet, "/v1/admin/customers?members=true", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var members billing.ListPage[billing.Customer]
		require.NoError(t, json.Unmarshal(raw, &members))
		require.Len(t, members.Items, 1, "only the customer holding access now")
		require.Equal(t, sub.CustomerID, members.Items[0].ID)
		byPrefix, err := a.alphaRemote.ListCustomers(t.Context(), billing.CustomerListParams{Search: carol.String()[:8]})
		require.NoError(t, err)
		require.NotEmpty(t, byPrefix.Items)
		require.Equal(t, carol, byPrefix.Items[0].ID, "the customer whose id begins with it first")
		staff := consoleStaff(t, a, "console-support", billing.MerchantCustomerRead, billing.MerchantConfigRead, billing.MerchantCatalogRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff},
			"member": deref(alice.Contact.Username), "memberId": sub.CustomerID.String(), "spent": "$10.00",
			"carol": map[string]string{"id": carol.String(), "username": "carol-" + tag, "email": "carol-" + tag + "@declared.invalid"}}, nil,
			"console-customers-are-a-customer-book")
		require.NotZero(t, counts["GET /v1/admin/customers"])
		require.Empty(t, writes(counts), "reading pages writes nothing")
	})

	t.Run("OR-J38-S55/console-subscriptions-name-product-amount-and-state", func(t *testing.T) {
		c := newClaimWorld(t)
		price, err := c.a.alpha.GetPrice(t.Context(), c.price)
		require.NoError(t, err)
		start := c.now.Add(-20 * claimDay)
		// A member whose source kept the product, not the price, and one who
		// canceled herself.
		unpriced := c.schedule(t, start, c.now.Add(claimDay))
		vault := c.p.core.Vault(unpriced.vault)
		require.NoError(t, c.p.persist(t.Context()))
		res, err := c.a.alpha.ImportBilling(t.Context(), declaredBook(t, map[string]any{
			"as_of": c.now, "default_psp": map[string]any{"key": "nmi"},
			"customers": []any{map[string]any{"customer": unpriced.customer}},
			"payment_methods": []any{map[string]any{"customer": unpriced.customer, "rail": "nmi", "rail_customer_ref": unpriced.vault, "rail_method_ref": vault.BillingID,
				"created_at": start}},
			"subscriptions": []any{map[string]any{"source_id": "unpriced", "customer": unpriced.customer, "product": price.ProductID, "rail": "nmi",
				"rail_subscription_id": unpriced.schedule, "started_at": start, "paid_through": c.now.Add(claimDay),
				"payment_method": map[string]any{"rail": "nmi", "rail_customer_ref": unpriced.vault, "rail_method_ref": vault.BillingID}}},
		}))
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		quit := c.schedule(t, start.Add(-30*claimDay), start)
		c.land(t, string(billing.EndUserCanceled), quit)
		tag := uuid.NewString()[:8]
		declareContact(t, c.a.pool, c.a.schema, c.a.alpha.MerchantID(), unpriced.customer, "unpriced-"+tag, "")
		declareContact(t, c.a.pool, c.a.schema, c.a.alpha.MerchantID(), quit.customer, "quit-"+tag, "")

		// The API names each one's product, state and terms.
		listed := func(query string) []map[string]any {
			t.Helper()
			status, raw := c.a.request(t, http.MethodGet, "/v1/admin/subscriptions?"+query, c.a.alphaKey.Secret, nil)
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
		require.Equal(t, "unconfirmed", held["state"])
		require.Contains(t, held, "terms")
		require.Nil(t, held["terms"], "no terms until its provider is read")
		ended := one("customer_id=" + quit.customer.String())
		require.Equal(t, "ended", ended["state"])
		require.Equal(t, "user", ended["cancel_type"])
		require.Equal(t, ended["id"], one("state=ended")["id"])
		require.Equal(t, held["id"], one("state=unconfirmed&product_id=" + price.ProductID.String())["id"])
		require.Empty(t, listed("state=ending"))
		require.Len(t, listed("sort=started_at"), 2)

		staff := consoleStaff(t, c.a, "console-support", billing.MerchantCustomerRead, billing.MerchantConfigRead, billing.MerchantCatalogRead)
		counts := consoleBrowser(t, c.a, map[string]any{"tokens": map[string]string{"staff": staff},
			"unpriced": "unpriced-" + tag, "quit": "quit-" + tag, "quitId": ended["id"]}, nil,
			"console-subscriptions-name-product-amount-and-state")
		require.Empty(t, writes(counts), "reading pages writes nothing")

		// Read from NMI: what the schedule bills, a week, over a month.
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		require.Eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND price_id IS NOT NULL", uuid.MustParse(strings.TrimPrefix(held["id"].(string), "sub_"))) == 1
		}, 20*time.Second, 20*time.Millisecond)
		terms, _ := one("customer_id=" + unpriced.customer.String())["terms"].(map[string]any)
		require.NotNil(t, terms)
		require.Equal(t, "10000000", terms["amount"])
		require.Equal(t, "USD", terms["currency"])
		require.EqualValues(t, 168, terms["interval_hours"])
		require.Equal(t, "43333333", terms["monthly_amount"], "a week is 52/12 to a month")
	})

	t.Run("OR-J38-S56/console-payments-list-every-charge", func(t *testing.T) {
		a, provider, sub := purchasedMembershipWith(t, 24)
		require.NotNil(t, sub.PriceID)
		// Bob's card is declined buying the same membership.
		declined := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "0002", Decline: "insufficient_funds"})
		input := billing.CreateMyInvoiceParams{Lines: []billing.InvoiceLineParams{{PriceID: *sub.PriceID}}, ExpectedTotal: ptr(int64(10_000_000)), Payment: &billing.InvoicePaymentParams{Token: declined}}
		_, _ = a.request(t, http.MethodPost, "/v1/me/invoices", a.bobToken, input, map[string]string{"Idempotency-Key": "declined-purchase"})
		attempts := func(query string) []map[string]any {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/admin/payment-attempts?"+query, a.alphaKey.Secret, nil)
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
		alice, err := a.alpha.GetCustomer(t.Context(), sub.CustomerID)
		require.NoError(t, err)
		bob, err := a.alpha.GetCustomer(t.Context(), billing.CustomerID(uuid.MustParse(a.bob.ID)))
		require.NoError(t, err)
		staff := consoleStaff(t, a, "console-support", billing.MerchantCustomerRead, billing.MerchantConfigRead, billing.MerchantCatalogRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff},
			"paid": deref(alice.Contact.Username), "declined": deref(bob.Contact.Username), "payment": paid["payment_id"]}, nil,
			"console-payments-list-every-charge")
		require.Empty(t, writes(counts), "reading pages writes nothing")
	})

	t.Run("OR-J38-S57/console-invoices-name-their-origin-and-find-a-customer", func(t *testing.T) {
		a, _, sub := purchasedMembershipWith(t, 24)
		alice, err := a.alpha.GetCustomer(t.Context(), sub.CustomerID)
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
		s, _ := unitPaymentWorld(t, 0)
		credits := s.pack(t, "credits-20", "CREDITS", 2000, 365, unitPrice{"usd", 20_000_000, "USD"})
		s.buy(t, credits["usd"], 20_000_000, "limits-buy-credits")
		staff := consoleStaff(t, s.a, "console-support", billing.MerchantCustomerRead, billing.MerchantCustomerManage, billing.MerchantConfigRead, billing.MerchantCatalogRead)
		counts := consoleBrowser(t, s.a, map[string]any{"tokens": map[string]string{"staff": staff}, "customer": s.alice.String()}, nil,
			"console-customer-page-shows-spending-limits-where-credit-is-sold")
		require.NotZero(t, counts["PATCH /v1/admin/customers/"+s.alice.String()], "the limit is set from her page")
		customer, err := s.a.alpha.GetCustomer(t.Context(), s.alice)
		require.NoError(t, err)
		require.Contains(t, customer.Settings.CreditLimits, billing.CreditLimit{Currency: "USD", Amount: 25_000_000})
	})

	t.Run("OR-J38-S100/console-sidebar-is-the-viewports-height-whatever-the-page", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		staff := consoleStaff(t, a, "console-shell", billing.MerchantMetricsRead, billing.MerchantConfigRead)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}}, nil,
			"console-sidebar-is-the-viewports-height-whatever-the-page")
		require.Empty(t, writes(counts), "reading pages writes nothing")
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
		prices, err := iw.alpha.ListPrices(t.Context(), billing.PriceListParams{})
		require.NoError(t, err)
		require.Empty(t, prices.Items)
		require.Empty(t, iw.subscriptions(t, customerOf(iw.alice)))
	})
}
