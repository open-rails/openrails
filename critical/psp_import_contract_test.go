//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/openrails/catalog"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// importWorld is a merchant whose PSPs are served by the provider fakes. The
// import reads them through OpenRails' own read-only clients; every case
// proves the fakes received no write.
type importWorld struct {
	*authorityWorld
	nmi    *nmimock.Mock
	stripe *stripemock.Mock
	ccbill *ccbillmock.Mock
	fleet  *river.Client[pgx.Tx]
	// api is the merchant's client; a restart replaces it with the new
	// engine's own.
	api *openrails.Client
	// declared are the PSPs the world's fakes serve.
	declared billing.PSPs
	// stripeWrites are the Stripe writes a case made after the import, such
	// as a chargeback's cancel; the import's own make none.
	stripeWrites []stripemock.Call
}

func importNMIPSP(gateway, securityKey string, archived bool) billing.PSPConfig {
	return openrails.NMIPSP{GatewayID: gateway, Environment: billing.EnvironmentTest, SecurityKey: securityKey, WebhookSigningSecret: "critical-import-webhook",
		TokenizationKey: "critical-import-collect", Archived: archived}.PSPConfig()
}

func importStripePSP(secretKey string) billing.PSPConfig {
	return openrails.StripePSP{AccountID: "acct_import", Environment: billing.EnvironmentTest, SecretKey: secretKey, WebhookSigningSecret: "whsec_import",
		PublishableKey: "pk_test_import"}.PSPConfig()
}

func importCCBillPSP(subacc, password string) billing.PSPConfig {
	return openrails.CCBillPSP{ClientAccnum: "999999", ClientSubacc: subacc, Environment: billing.EnvironmentSandbox, Salt: "critical-ccbill-salt",
		DatalinkUsername: "critical-datalink", DatalinkPassword: password}.PSPConfig()
}

// deadRPC is a loopback Solana RPC nothing answers.
const deadRPC = "http://127.0.0.1:1"

// bootImportWorld boots the merchant with psps declared; no fleet runs
// until start.
func bootImportWorld(t *testing.T, psps ...string) *importWorld {
	t.Helper()
	return bootImportWorldDeclaring(t, true, nil, psps...)
}

// bootImportWorldDeclaring is bootImportWorld whose engine declares the PSPs
// (in declared either way) only when declare is set.
func bootImportWorldDeclaring(t *testing.T, declare bool, configure func(*world), psps ...string) *importWorld {
	t.Helper()
	iw := &importWorld{}
	serve := func(handler http.Handler) loopbackWire {
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		target, err := url.Parse(server.URL)
		require.NoError(t, err)
		wire := http.DefaultTransport.(*http.Transport).Clone()
		t.Cleanup(wire.CloseIdleConnections)
		return loopbackWire{target: target, wire: wire}
	}
	iw.authorityWorld = newAuthorityWorld(t, func(w *world) {
		w.posture = "full"
		declared := billing.PSPs{}
		sandbox := openrails.ProviderEndpoints{}
		for _, key := range psps {
			switch key {
			case "nmi":
				iw.nmi = nmimock.NewUnstarted(nmimock.Options{Clock: w.clock.Now})
				w.deps.NMITransport = serve(iw.nmi)
				declared[key] = importNMIPSP("critical-import-gateway", "critical-import-key", false)
			case "nmi-archived":
				declared[key] = importNMIPSP("critical-archived-gateway", "critical-archived-key", true)
				continue
			case "stripe":
				iw.stripe = stripemock.NewUnstarted(stripemock.Options{Clock: w.clock.Now})
				w.deps.StripeTransport = serve(iw.stripe)
				declared[key] = importStripePSP("sk_test_import")
			case "ccbill":
				iw.ccbill = ccbillmock.New()
				t.Cleanup(iw.ccbill.Close)
				sandbox.CCBillDataLinkURL = iw.ccbill.URL()
				declared[key] = importCCBillPSP("0000", "critical-datalink-password")
			case "ccbill-two":
				declared[key] = importCCBillPSP("0001", "critical-datalink-password")
			case "solana":
				sandbox.SolanaRPCURL = deadRPC
				declared[key] = openrails.SolanaPSP{Environment: billing.EnvironmentDevnet, Treasury: solanago.NewWallet().PublicKey().String(), RPCURL: deadRPC}.PSPConfig()
				continue
			}
		}
		w.deps.ProviderEndpoints = sandbox
		iw.declared = declared
		if declare {
			merchant := cfgMerchant(w.cfg, "alpha")
			merchant.PSPs = declared
			setCfgMerchant(&w.cfg, "alpha", merchant)
		}
		if configure != nil {
			configure(w)
		}
	})
	iw.api = iw.alphaRemote
	t.Cleanup(func() {
		if iw.nmi != nil {
			require.Empty(t, iw.nmi.Calls(), "a PSP import never writes to NMI")
			require.Empty(t, iw.nmi.Unexpected())
		}
		if iw.stripe != nil {
			require.Equal(t, iw.stripeWrites, iw.stripe.Mutations(""), "a PSP import never writes to Stripe")
		}
		if iw.ccbill != nil {
			require.Empty(t, iw.ccbill.Mutations(), "a PSP import never writes to CCBill")
			require.Empty(t, iw.ccbill.Unexpected())
		}
	})
	iw.fleet = hostFleet(t, iw.world, 2)
	return iw
}

// newImportWorld is a booted import world whose fleet runs. No PSP has an
// import until one is created.
func newImportWorld(t *testing.T, psps ...string) *importWorld {
	t.Helper()
	iw := bootImportWorld(t, psps...)
	iw.start(t)
	return iw
}

// start runs the world's fleet.
func (iw *importWorld) start(t *testing.T) {
	t.Helper()
	require.NoError(t, iw.engine.Start(t.Context()))
	require.NoError(t, iw.fleet.Start(t.Context()))
}

// restart stops the fleet and the engine, lets change redeclare PSPs, and
// boots a new engine and fleet on the same database: a new process loading
// the configuration first.
func (iw *importWorld) restart(t *testing.T, change func(billing.PSPs)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, iw.fleet.StopAndCancel(ctx))
	require.NoError(t, iw.engine.Close(ctx))
	if change != nil {
		change(cfgMerchant(iw.cfg, "alpha").PSPs)
	}
	var err error
	iw.engine, err = openrails.New(t.Context(), iw.cfg, iw.deps)
	require.NoError(t, err)
	iw.applyLimits()
	iw.alpha, err = declaredMerchant(iw.engine, "alpha")
	require.NoError(t, err)
	iw.api = iw.alpha
	iw.fleet = hostFleet(t, iw.world, 2)
	iw.start(t)
}

// started creates an import of the PSP, as a person does, and returns it
// while its pull runs.
func (iw *importWorld) started(t *testing.T, key string) *billing.PSPImport {
	t.Helper()
	imp, err := invoke[*billing.PSPImport](t.Context(), iw.api, "CreatePSPImport", billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: key}})
	require.NoError(t, err)
	return imp
}

// noImports asserts that no import appears: OpenRails pulls nothing by
// itself.
func (iw *importWorld) noImports(t *testing.T) {
	t.Helper()
	require.Never(t, func() bool {
		page, err := invoke[*billing.ListPage[billing.PSPImport]](t.Context(), iw.api, "ListPSPImports", billing.PSPImportListParams{})
		return err != nil || len(page.Items) > 0
	}, 2*time.Second, 100*time.Millisecond, "no PSP is pulled by itself")
}

// imports are the merchant's imports by PSP id.
func (iw *importWorld) imports(t *testing.T) map[billing.PSPID][]billing.PSPImport {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.PSPImport]](t.Context(), iw.api, "ListPSPImports", billing.PSPImportListParams{PageRequest: billing.PageRequest{Limit: 100}})
	require.NoError(t, err)
	out := map[billing.PSPID][]billing.PSPImport{}
	for _, imp := range page.Items {
		out[imp.PSP] = append(out[imp.PSP], imp)
	}
	return out
}

// jobs are the River jobs that ran or will run steps of the import.
func (iw *importWorld) jobs(t *testing.T, id billing.PSPImportID) []*rivertype.JobRow {
	t.Helper()
	all, err := iw.fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.import").First(1000))
	require.NoError(t, err)
	var out []*rivertype.JobRow
	for _, job := range all.Jobs {
		var args struct {
			ImportID uuid.UUID `json:"import_id"`
		}
		require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
		if args.ImportID == id.UUID() {
			out = append(out, job)
		}
	}
	return out
}

// await is the import once its job reached status.
func (iw *importWorld) await(t *testing.T, id billing.PSPImportID, status billing.PSPImportStatus) *billing.PSPImport {
	t.Helper()
	var got *billing.PSPImport
	require.Eventually(t, func() bool {
		imp, err := invoke[*billing.PSPImport](t.Context(), iw.api, "GetPSPImport", id)
		if err != nil {
			return false
		}
		got = imp
		return imp.Status == status || imp.Status == billing.PSPImportFailed
	}, 60*time.Second, 50*time.Millisecond)
	var why, code string
	if got.Error != nil {
		why = *got.Error
	}
	if got.ErrorCode != nil {
		code = string(*got.ErrorCode)
	}
	require.Equal(t, status, got.Status, "import error %s: %s", code, why)
	return got
}

func (iw *importWorld) pull(t *testing.T, params billing.CreatePSPImportParams) *billing.PSPImport {
	t.Helper()
	imp, err := invoke[*billing.PSPImport](t.Context(), iw.api, "CreatePSPImport", params)
	require.NoError(t, err)
	return iw.await(t, imp.ID, billing.PSPImportPulled)
}

// apply lands the import as the in-process host: only a person or the host
// applies.
func (iw *importWorld) apply(t *testing.T, id billing.PSPImportID) map[string]billing.PSPImportRecord {
	t.Helper()
	_, err := invoke[*billing.PSPImport](t.Context(), iw.alpha, "ApplyPSPImport", id)
	require.NoError(t, err)
	iw.await(t, id, billing.PSPImportApplied)
	return iw.records(t, id)
}

// link stores links and picks and waits for the relink.
func (iw *importWorld) link(t *testing.T, id billing.PSPImportID, params billing.LinkPSPImportParams) error {
	t.Helper()
	if _, err := invoke[*billing.PSPImport](t.Context(), iw.api, "LinkPSPImport", id, params); err != nil {
		return err
	}
	iw.await(t, id, billing.PSPImportPulled)
	return nil
}

// records are the import's staged records by provider ref.
func (iw *importWorld) records(t *testing.T, id billing.PSPImportID) map[string]billing.PSPImportRecord {
	t.Helper()
	out := map[string]billing.PSPImportRecord{}
	page := billing.PSPImportRecordListParams{PageRequest: billing.PageRequest{Limit: 100}}
	for {
		got, err := invoke[*billing.ListPage[billing.PSPImportRecord]](t.Context(), iw.api, "ListPSPImportRecords", id, page)
		require.NoError(t, err)
		for _, r := range got.Items {
			out[r.Ref] = r
		}
		if got.Next == "" {
			return out
		}
		page.Cursor = got.Next
	}
}

// settled waits until a read of its provider settled each subscription the
// import landed, and returns the import's records.
func (iw *importWorld) settled(t *testing.T, id billing.PSPImportID, refs ...string) map[string]billing.PSPImportRecord {
	t.Helper()
	var recs map[string]billing.PSPImportRecord
	require.Eventually(t, func() bool {
		recs = iw.records(t, id)
		for _, ref := range refs {
			if recs[ref].State != billing.PSPImportRead {
				return false
			}
		}
		return true
	}, time.Minute, 100*time.Millisecond, "a read of the provider settles each landed subscription")
	return recs
}

// requireLanded: the record's subscription landed, awaiting or settled by a
// read of its provider.
func requireLanded(t *testing.T, r billing.PSPImportRecord) {
	t.Helper()
	require.Contains(t, []billing.PSPImportRecordState{billing.PSPImportAwaitingRead, billing.PSPImportRead}, r.State, "%s %s: %v", r.Kind, r.Ref, deref(r.Reason))
}

// converge has Stripe announce a subscription, as its webhook does, and waits
// until OpenRails holds it active.
func (iw *importWorld) converge(t *testing.T, customer billing.CustomerID, sub string) {
	t.Helper()
	body := stripeNotice(t, "evt_converge_"+sub, "customer.subscription.updated", stripemock.Object{"id": sub, "object": "subscription"})
	status, raw := callback(t, iw.authorityWorld, "acct_import", body, stripeSignature(body, "whsec_import"))
	require.Equal(t, http.StatusOK, status, raw)
	require.Eventually(t, func() bool {
		for _, s := range iw.subscriptions(t, customer) {
			if s.RailSubscriptionID != nil && *s.RailSubscriptionID == sub {
				return s.Status == billing.SubscriptionActive
			}
		}
		return false
	}, 30*time.Second, 50*time.Millisecond, "Stripe's read of %s settles it", sub)
}

// catalog is the PSP's prices as its provider lists them now, by ref.
func (iw *importWorld) catalog(t *testing.T, params billing.ProviderCatalogListParams) map[string]billing.ProviderCatalogPrice {
	t.Helper()
	params.Limit = 100
	got, err := invoke[*billing.ListPage[billing.ProviderCatalogPrice]](t.Context(), iw.api, "ListProviderCatalog", params)
	require.NoError(t, err)
	require.Empty(t, got.Next)
	out := map[string]billing.ProviderCatalogPrice{}
	for _, o := range got.Items {
		out[o.Ref] = o
	}
	return out
}

// retiredAt is when the binding of a plan or price was first seen retired;
// nil while it is sold.
func (iw *importWorld) retiredAt(t *testing.T, ref string) *time.Time {
	t.Helper()
	var at *time.Time
	require.NoError(t, iw.pool.QueryRow(t.Context(), "SELECT provider_retired_at FROM "+iw.table("price_psp_bindings")+" WHERE COALESCE(plan_id, price_ref) = $1", ref).Scan(&at))
	return at
}

// plans are the plans an import's staged subscriptions name, by ref.
func (iw *importWorld) plans(t *testing.T, id billing.PSPImportID, mapped *bool) map[string]billing.PSPImportPlan {
	t.Helper()
	got, err := invoke[*billing.ListPage[billing.PSPImportPlan]](t.Context(), iw.api, "ListPSPImportPlans", id, billing.PSPImportPlanListParams{PageRequest: billing.PageRequest{Limit: 100}, Mapped: mapped})
	require.NoError(t, err)
	require.Empty(t, got.Next)
	out := map[string]billing.PSPImportPlan{}
	for _, p := range got.Items {
		out[p.Ref] = p
	}
	return out
}

func (iw *importWorld) psp(t *testing.T, key string) billing.PSPID {
	t.Helper()
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), iw.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	for _, p := range psps.Items {
		if p.Key == key {
			return p.ID
		}
	}
	t.Fatalf("PSP %s is not declared", key)
	return billing.PSPID{}
}

func (iw *importWorld) subscriptions(t *testing.T, customer billing.CustomerID) []billing.Subscription {
	t.Helper()
	subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), iw.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
	require.NoError(t, err)
	return subs.Items
}

func (iw *importWorld) entitled(t *testing.T, customer billing.CustomerID, entitlement string) bool {
	t.Helper()
	access, err := iw.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{entitlement}})
	require.NoError(t, err)
	return access.Entitlements[entitlement]
}

func customerOf(u authtest.User) billing.CustomerID { return billing.CustomerID(uuid.MustParse(u.ID)) }

// nmiMember is a vault holding one schedule on plan, paid once at start.
func (iw *importWorld) nmiMember(t *testing.T, email, plan, amount string, start time.Time) string {
	t.Helper()
	vault := iw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	iw.nmi.EditVault(vault, func(v *nmimock.Vault) { v.Email = email })
	schedule := iw.nmi.AddSchedule(nmimock.Schedule{Vault: vault, Plan: plan, Amount: amount, Days: 30, Created: start, NextBilling: start.AddDate(0, 0, 30), Order: "invoice-" + plan + "-" + vault})
	iw.nmi.AddScheduleSale(schedule, start)
	return schedule
}

// answer is a provider's reply to r.
func answer(r *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

// refuseNMI makes the gateway refuse key as NMI does: v5 answers 401, the
// Query API an authentication error.
func refuseNMI(m *nmimock.Mock, key string) {
	keyOf := func(r *http.Request) (string, bool) {
		if header := r.Header.Get("Authorization"); header != "" {
			return header, true
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		form, _ := url.ParseQuery(string(body))
		return form.Get("security_key"), false
	}
	m.Intercept(func(r *http.Request) bool { k, _ := keyOf(r); return k == key }, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
		if _, v5 := keyOf(r); v5 {
			return answer(r, http.StatusUnauthorized, `{"type":"error","error_code":"unauthorized","message":"Authentication failed"}`), nil
		}
		return answer(r, http.StatusOK, `<?xml version="1.0" encoding="UTF-8"?><nm_response><error_response>Authentication Failed</error_response></nm_response>`), nil
	})
}

func refusalCode(t *testing.T, err error) (int, billing.ErrorCode) {
	t.Helper()
	require.Error(t, err)
	var refusal *billing.StatusError
	require.ErrorAs(t, err, &refusal)
	return refusal.Status, refusal.Code
}

func TestPSPImport(t *testing.T) {
	t.Run("OR-J38-S01/unmapped-plan-blocks-until-mapped-and-lands-once", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		gold := iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		silver := iw.nmiMember(t, iw.bob.Email, "silver", "10.00", start)
		since := start.Add(-24 * time.Hour)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})

		plans := iw.plans(t, imp.ID, nil)
		require.Len(t, plans, 2)
		for ref, amount := range map[string]string{"gold": "20.00", "silver": "10.00"} {
			p := plans[ref]
			require.Nil(t, p.Price, "%s is unmapped", ref)
			require.Equal(t, amount, *p.Terms.StatedAmount, "NMI's own terms")
			require.Nil(t, p.Terms.Currency, "NMI names no currency")
			require.Equal(t, 720, *p.Terms.BillingIntervalHours)
			require.Equal(t, 1, p.Subscriptions)
		}

		recs := iw.apply(t, imp.ID)
		require.Equal(t, billing.PSPImportBlocked, recs[gold].State)
		require.Contains(t, *recs[gold].Reason, `plan "gold" is unmapped`)
		require.Contains(t, *recs[silver].Reason, `plan "silver" is unmapped`)
		prices, err := invoke[*billing.ListPage[billing.Price]](t.Context(), iw.alpha, "ListPrices", billing.PriceListParams{})
		require.NoError(t, err)
		require.Empty(t, prices.Items, "nothing creates a provider price by itself")
		require.Empty(t, iw.subscriptions(t, customerOf(iw.alice)))

		product, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "gold", DisplayName: "Gold", Entitlements: []string{"member:gold"}})
		require.NoError(t, err)
		require.False(t, iw.entitled(t, customerOf(iw.alice), "member:gold"))
		reads := iw.nmi.Reads()["v5:plans/{id}"]
		price, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-gold", PSP: "nmi", PlanID: "gold"})
		require.NoError(t, err)
		require.EqualValues(t, 20_000_000, price.UnitAmount)
		require.Equal(t, catalog.Currency("USD"), price.Currency)
		require.Equal(t, 720, *price.BillingIntervalHours)
		require.False(t, price.Archived)
		require.Equal(t, reads+1, iw.nmi.Reads()["v5:plans/{id}"], "mapping reads the plan at NMI once")

		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		recs = iw.apply(t, imp.ID)
		requireLanded(t, recs[gold])
		require.Equal(t, billing.PSPImportBlocked, recs[silver].State)
		iw.settled(t, imp.ID, gold)
		subs := iw.subscriptions(t, customerOf(iw.alice))
		require.Len(t, subs, 1)
		require.NotEqual(t, billing.SubscriptionCanceled, subs[0].Status, "NMI holds it live")
		require.Equal(t, price.ID, *subs[0].PriceID)
		require.Equal(t, gold, *subs[0].RailSubscriptionID)

		recs = iw.apply(t, imp.ID)
		require.Equal(t, billing.PSPImportRead, recs[gold].State)
		require.Len(t, iw.subscriptions(t, customerOf(iw.alice)), 1, "applying again lands nothing twice")

		iw.nmi.AddPlan(nmimock.Plan{ID: "bronze", Name: "Bronze", Amount: "5.00", Months: 1})
		reads = iw.nmi.Reads()["v5:plans/{id}"]
		bronze, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-bronze", PSP: "nmi", PlanID: "bronze", Archived: true})
		require.NoError(t, err)
		require.Equal(t, reads+1, iw.nmi.Reads()["v5:plans/{id}"], "a plan the pull never named is read once by id")
		require.Equal(t, 1, *bronze.BillingIntervalMonths)
		mapped := iw.catalog(t, billing.ProviderCatalogListParams{PSP: imp.PSP.String(), Mapped: new(true)})
		require.Len(t, mapped, 2)
		require.Equal(t, bronze.ID, *mapped["bronze"].Price)
		require.Equal(t, price.ID, *mapped["gold"].Price)
	})

	t.Run("OR-J38-S02/provider-inactive-price-is-not-a-change-target", func(t *testing.T) {
		iw := newImportWorld(t, "stripe")
		for _, p := range []struct {
			product, price string
			amount         int64
			inactive       bool
		}{{"prod_basic", "price_basic", 999, false}, {"prod_pro", "price_pro", 1999, false}, {"prod_old", "price_old", 1499, true}} {
			iw.stripe.AddProduct(p.product, p.product)
			iw.stripe.AddPrice(stripemock.Price{ID: p.price, Product: p.product, Amount: p.amount, Interval: "month", Inactive: p.inactive})
		}
		start := iw.clock.Now().Add(-10 * 24 * time.Hour)
		customer := iw.stripe.AddCustomer(iw.alice.Email, "Alice", nil)
		sub := iw.stripe.AddSubscription(customer, "pm_alice", "price_basic", 999, start, start.AddDate(0, 1, 0))
		since := start.Add(-24 * time.Hour)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}, HistorySince: &since})
		all := iw.catalog(t, billing.ProviderCatalogListParams{PSP: imp.PSP.String()})
		require.Len(t, all, 3)
		require.True(t, all["price_old"].Retired)
		require.False(t, all["price_basic"].Retired)
		require.Equal(t, "prod_old", *all["price_old"].ProductRef)

		prices := map[string]*billing.Price{}
		for rank, key := range []string{"basic", "pro", "old"} {
			product, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, TierGroup: new("membership"), TierRank: rank + 1, Entitlements: []string{"member:" + key}})
			require.NoError(t, err)
			prices[key], err = invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "stripe-" + key, PSP: "stripe", PriceID: "price_" + key})
			require.NoError(t, err)
		}
		require.Equal(t, 3, iw.stripe.Reads("/v1/prices/"), "each mapping reads its price by id")
		require.EqualValues(t, 14_990_000, prices["old"].UnitAmount)
		require.True(t, prices["old"].Provider.Retired)
		require.False(t, prices["pro"].Provider.Retired)

		recs := iw.apply(t, imp.ID)
		requireLanded(t, recs[sub])
		iw.converge(t, customerOf(iw.alice), sub)
		subs := iw.subscriptions(t, customerOf(iw.alice))
		require.Len(t, subs, 1, "%+v", recs)
		require.Equal(t, prices["basic"].ID, *subs[0].PriceID)
		_, err := invoke[*billing.PSPImport](t.Context(), iw.alphaRemote, "LinkPSPImport", imp.ID, billing.LinkPSPImportParams{Prices: []billing.PSPImportPriceLink{{Record: recs[*subs[0].RailSubscriptionID].ID, Price: &prices["pro"].ID}}})
		status, code := refusalCode(t, err)
		require.Equal(t, http.StatusBadRequest, status, "a Stripe subscription lands on its own price, never a pick")
		require.Equal(t, billing.CodeInvalidParam, code)

		options := func() []billing.PriceID {
			var page billing.ListPage[billing.SubscriptionChangeOption]
			status, raw := iw.request(t, http.MethodGet, "/v1/me/subscriptions/"+subs[0].ID.String()+"/change/options", iw.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.NoError(t, json.Unmarshal(raw, &page))
			var out []billing.PriceID
			for _, o := range page.Items {
				out = append(out, o.Price.ID)
			}
			return out
		}
		require.Equal(t, []billing.PriceID{prices["pro"].ID}, options())
		_, err = invoke[*billing.SubscriptionChange](t.Context(), iw.alpha, "ChangeSubscription", "retired-target", subs[0].ID, billing.ChangeSubscriptionParams{PriceID: &prices["old"].ID, Reason: "retired target"})
		_, code = refusalCode(t, err)
		require.Equal(t, billing.CodeSubscriptionChangeTargetInactive, code)
		old, err := invoke[*billing.Price](t.Context(), iw.alpha, "GetPrice", prices["old"].ID)
		require.NoError(t, err)
		require.True(t, old.Provider.Retired)
		require.False(t, old.Archived, "retired is the provider's; archived stays ours")

		iw.stripe.SetPriceActive("price_pro", false)
		reads := iw.stripe.Reads("/v1/prices/")
		pro, err := invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", prices["pro"].ID)
		require.NoError(t, err)
		require.Equal(t, reads+1, iw.stripe.Reads("/v1/prices/"), "verify reads the price once by id")
		require.True(t, pro.Provider.Retired)
		require.Equal(t, billing.SyncStatusInSync, pro.Provider.SyncStatus)
		require.Empty(t, options())
		require.True(t, iw.entitled(t, customerOf(iw.alice), "member:basic"), "retired never revokes access")
	})

	t.Run("OR-J38-S03/plan-less-ccbill-lands-on-one-exact-match-or-a-persons-pick", func(t *testing.T) {
		iw := newImportWorld(t, "ccbill", "ccbill-two", "nmi")
		flex := "681cb38f-afb9-4665-931f-2b896072178a"
		ccbillPrice := func(product, key, psp, rbo string, amount int64, archived bool, hours int, oneOff bool) *billing.Price {
			t.Helper()
			price, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: product, Key: key, PSP: psp, FlexID: flex, RecurringBillingOptionID: rbo,
				UnitAmount: &amount, Currency: "USD", BillingIntervalHours: new(hours), Archived: archived, OneOff: oneOff})
			require.NoError(t, err)
			return price
		}
		for _, key := range []string{"premium", "premium-legacy", "basic", "lite"} {
			_, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{"member:" + key}})
			require.NoError(t, err)
		}
		premium := ccbillPrice("premium", "ccbill-23", "ccbill", "0000000023", 23_000_000, false, 720, false)
		ccbillPrice("premium", "ccbill-23-weekly", "ccbill", "0000002023", 23_000_000, false, 168, false)
		legacy := ccbillPrice("premium-legacy", "ccbill-19", "ccbill", "0000000019", 19_000_000, true, 720, false)
		ccbillPrice("basic", "ccbill-999-a", "ccbill", "0000000999", 9_990_000, false, 720, false)
		ccbillPrice("basic", "ccbill-999-b", "ccbill", "0000001999", 9_990_000, true, 720, false)
		lite := ccbillPrice("lite", "ccbill-lite", "ccbill", "0000000005", 5_000_000, false, 720, false)
		once := ccbillPrice("lite", "ccbill-lite-once", "ccbill", "0000001005", 5_000_000, false, 720, true)
		require.Nil(t, once.BillingIntervalHours, "a one-off price does not recur")
		elsewhere := ccbillPrice("premium", "ccbill-two-23", "ccbill-two", "0000000023", 23_000_000, false, 720, false)
		iw.nmi.AddPlan(nmimock.Plan{ID: "nmi-premium", Name: "NMI premium", Amount: "23.00", Days: 30})
		nmiPrice, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "premium", Key: "nmi-23", PSP: "nmi", PlanID: "nmi-premium"})
		require.NoError(t, err)

		carol, dave, erin, frank := authtest.NewUser(t, iw.auth), authtest.NewUser(t, iw.auth), authtest.NewUser(t, iw.auth), authtest.NewUser(t, iw.auth)
		signup := iw.clock.Now().Add(-40 * 24 * time.Hour)
		// CCBill states its next rebill as a date: rebilling in the afternoon
		// (UTC) must not make the 30-day cadence 29 days.
		rebilled := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour).Add(18 * time.Hour)
		next := rebilled.Add(30 * 24 * time.Hour)
		member := func(u authtest.User, rebill string) string {
			id := iw.ccbill.AddMember(ccbillmock.Member{Username: u.Username, Email: u.Email, Signup: signup, Rebill: &next})
			if rebill != "" {
				iw.ccbill.AddRebill(ccbillmock.Rebill{SubscriptionID: "0" + id, At: rebilled, Amount: rebill})
			}
			return id
		}
		m23, m19, m999, none, m5, m14 := member(iw.alice, "23.00"), member(iw.bob, "19.00"), member(carol, "9.99"), member(dave, ""), member(erin, "5.00"), member(frank, "14.00")
		// DataLink states no next date for this member: its cadence is unknown.
		gina := authtest.NewUser(t, iw.auth)
		undated := iw.ccbill.AddMember(ccbillmock.Member{Username: gina.Username, Email: gina.Email, Signup: signup})
		iw.ccbill.AddRebill(ccbillmock.Rebill{SubscriptionID: undated, At: rebilled, Amount: "5.00"})
		since := rebilled.Add(-24 * time.Hour)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "ccbill"}, HistorySince: &since})
		_, err = invoke[*billing.ListPage[billing.ProviderCatalogPrice]](t.Context(), iw.api, "ListProviderCatalog", billing.ProviderCatalogListParams{PSP: imp.PSP.String()})
		requireCode(t, err, billing.CodeInvalidParam)
		require.ErrorContains(t, err, "no catalog to read", "CCBill has no catalog")

		recs := iw.apply(t, imp.ID)
		requireLanded(t, recs[m23])
		require.Equal(t, premium.ID, *iw.subscriptions(t, customerOf(iw.alice))[0].PriceID, "the weekly 23.00 price does not rebill every 30 days")
		requireLanded(t, recs[m19])
		require.Equal(t, legacy.ID, *iw.subscriptions(t, customerOf(iw.bob))[0].PriceID, "an archived price of another product still matches")
		requireLanded(t, recs[m5])
		require.Equal(t, lite.ID, *iw.subscriptions(t, customerOf(erin))[0].PriceID, "a one-off price at the same amount never matches a rebill")
		requireLanded(t, recs[undated])
		require.Equal(t, lite.ID, *iw.subscriptions(t, customerOf(gina))[0].PriceID, "only recurring prices match, whatever the cadence")
		require.Equal(t, billing.PSPImportBlocked, recs[m999].State)
		require.Contains(t, *recs[m999].Reason, "2 match")
		require.Equal(t, billing.PSPImportBlocked, recs[m14].State)
		require.Contains(t, *recs[m14].Reason, "latest rebill 14.00 every 30 days: 0 match")
		require.Equal(t, billing.PSPImportBlocked, recs[none].State)
		require.Contains(t, *recs[none].Reason, "no rebill: 0 match")
		require.Empty(t, iw.subscriptions(t, customerOf(dave)))

		pick := func(id billing.PSPImportID, record billing.PSPImportRecordID, price *billing.PriceID) error {
			return iw.link(t, id, billing.LinkPSPImportParams{Prices: []billing.PSPImportPriceLink{{Record: record, Price: price}}})
		}
		refused := func(err error) {
			t.Helper()
			status, code := refusalCode(t, err)
			require.Equal(t, http.StatusBadRequest, status)
			require.Equal(t, billing.CodeInvalidParam, code)
		}
		for _, wrong := range []billing.PriceID{nmiPrice.ID, elsewhere.ID, once.ID} {
			refused(pick(imp.ID, recs[none].ID, &wrong))
		}
		var rebill billing.PSPImportRecord
		for _, r := range recs {
			if r.Kind == billing.PSPImportTransaction && r.SubscriptionRef != nil && *r.SubscriptionRef == "0"+m23 {
				rebill = r
			}
		}
		require.False(t, rebill.ID.IsZero())
		refused(pick(imp.ID, rebill.ID, &premium.ID))
		nmiImport := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		refused(pick(nmiImport.ID, recs[none].ID, &premium.ID))

		require.NoError(t, pick(imp.ID, recs[m14].ID, &premium.ID))
		require.Equal(t, premium.ID, *iw.records(t, imp.ID)[m14].ManualPrice)
		require.NoError(t, pick(imp.ID, recs[m14].ID, nil))
		require.Nil(t, iw.records(t, imp.ID)[m14].ManualPrice, "a null price clears the pick")
		require.NoError(t, pick(imp.ID, recs[none].ID, &legacy.ID))
		recs = iw.apply(t, imp.ID)
		requireLanded(t, recs[none])
		require.Equal(t, legacy.ID, *recs[none].ManualPrice)
		subs := iw.subscriptions(t, customerOf(dave))
		require.Len(t, subs, 1)
		require.Equal(t, legacy.ID, *subs[0].PriceID)
		require.Equal(t, billing.PSPImportBlocked, recs[m14].State, "a cleared pick lands nothing")
		require.Empty(t, iw.subscriptions(t, customerOf(frank)))
		require.Equal(t, billing.PSPImportBlocked, recs[m999].State)
		require.Len(t, iw.subscriptions(t, customerOf(iw.alice)), 1)
	})

	t.Run("OR-J56-S10/a-datalink-usd-accounting-amount-names-no-price-in-another-currency-and-books-as-none", func(t *testing.T) {
		iw := newImportWorld(t, "ccbill")
		_, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "premium", DisplayName: "premium", Entitlements: []string{"member:premium"}})
		require.NoError(t, err)
		price := func(key, rbo, currency string) *billing.Price {
			t.Helper()
			p, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "premium", Key: key, PSP: "ccbill",
				FlexID: "681cb38f-afb9-4665-931f-2b896072178a", RecurringBillingOptionID: rbo, UnitAmount: new(int64(23_000_000)), Currency: catalog.Currency(currency), BillingIntervalHours: new(720)})
			require.NoError(t, err)
			return p
		}
		price("ccbill-usd", "0000000023", "USD")
		eur := price("ccbill-eur", "0000000123", "EUR")
		rebilled := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		next := rebilled.Add(30 * 24 * time.Hour)
		id := iw.ccbill.AddMember(ccbillmock.Member{Username: iw.alice.Username, Email: iw.alice.Email, Signup: rebilled.Add(-30 * 24 * time.Hour), Rebill: &next})
		iw.ccbill.AddRebill(ccbillmock.Rebill{SubscriptionID: id, At: rebilled, Amount: "23.00"})
		since := rebilled.Add(-24 * time.Hour)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "ccbill"}, HistorySince: &since})

		recs := iw.apply(t, imp.ID)
		require.Equal(t, billing.PSPImportBlocked, recs[id].State)
		require.Contains(t, *recs[id].Reason, "USD accounting amount, not a billed amount in EUR", "USD digits match no price beside one in EUR")
		require.Empty(t, iw.subscriptions(t, customerOf(iw.alice)))

		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{Prices: []billing.PSPImportPriceLink{{Record: recs[id].ID, Price: &eur.ID}}}))
		recs = iw.apply(t, imp.ID)
		requireLanded(t, recs[id])
		subs := iw.subscriptions(t, customerOf(iw.alice))
		require.Len(t, subs, 1)
		require.Equal(t, eur.ID, *subs[0].PriceID)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), iw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customerOf(iw.alice)})
		require.NoError(t, err)
		require.Empty(t, payments.Items, "a USD accounting amount is never booked as EUR")
	})

	t.Run("OR-J38-S06/a-person-pulls-each-rail", func(t *testing.T) {
		iw := bootImportWorld(t, "nmi", "nmi-archived", "stripe", "ccbill", "solana")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		nmiSub := iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		// Bob's Stripe customer is older than his subscription: history reads
		// from it.
		created := iw.clock.Now().Truncate(time.Second)
		cus := iw.stripe.AddCustomer(iw.bob.Email, "Bob", nil)
		iw.clock.Advance(2 * time.Hour)
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		stripeSub := iw.stripe.AddSubscription(cus, "pm_bob", "price_basic", 999, created.Add(time.Hour), created.Add(time.Hour).AddDate(0, 1, 0))
		carol := authtest.NewUser(t, iw.auth)
		next := iw.clock.Now().Add(20 * 24 * time.Hour)
		member := iw.ccbill.AddMember(ccbillmock.Member{Username: carol.Username, Email: carol.Email, Signup: start, Rebill: &next})
		rebill := iw.ccbill.AddRebill(ccbillmock.Rebill{SubscriptionID: member, At: start.Add(time.Hour), Amount: "23.00"})
		iw.clock.Advance(time.Minute)
		iw.start(t)
		// Loading the PSPs, here or in another process, pulls none of them.
		replica, err := openrails.New(t.Context(), iw.cfg, iw.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, replica.Close(context.Background())) })
		iw.noImports(t)

		imports := map[string]*billing.PSPImport{}
		for _, key := range []string{"nmi", "stripe", "ccbill"} {
			imports[key] = iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: key}})
			require.Nil(t, imports[key].ErrorCode)
		}
		_, err = invoke[*billing.PSPImport](t.Context(), iw.api, "CreatePSPImport", billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "solana"}})
		status, _ := refusalCode(t, err)
		require.Equal(t, http.StatusBadRequest, status, "Solana has no import")
		require.Len(t, iw.imports(t), 3)
		require.Equal(t, start, imports["nmi"].HistorySince.UTC())
		require.Equal(t, created, imports["stripe"].HistorySince.UTC(), "history starts at the earliest object listed, a customer included")
		require.Equal(t, start, imports["ccbill"].HistorySince.UTC())

		linked := func(recs map[string]billing.PSPImportRecord, ref string, who billing.CustomerID) {
			t.Helper()
			r, ok := recs[ref]
			require.True(t, ok, "%s is staged", ref)
			require.Equal(t, billing.PSPImportLinked, r.State, "%s: %v", ref, deref(r.Reason))
			require.Equal(t, who, *r.Customer)
		}
		nmiRecs := iw.records(t, imports["nmi"].ID)
		linked(nmiRecs, nmiSub, customerOf(iw.alice))
		var sales int
		for _, r := range nmiRecs {
			if r.Kind == billing.PSPImportTransaction {
				sales++
				require.Equal(t, customerOf(iw.alice), *r.Customer)
			}
		}
		require.Equal(t, 1, sales, "the schedule's sale is in the history read")
		stripeRecs := iw.records(t, imports["stripe"].ID)
		linked(stripeRecs, cus, customerOf(iw.bob))
		linked(stripeRecs, stripeSub, customerOf(iw.bob))
		ccbillRecs := iw.records(t, imports["ccbill"].ID)
		linked(ccbillRecs, member, customerOf(carol))
		linked(ccbillRecs, rebill, customerOf(carol))

		for _, who := range []billing.CustomerID{customerOf(iw.alice), customerOf(iw.bob), customerOf(carol)} {
			require.Empty(t, iw.subscriptions(t, who), "the pull lands nothing")
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), iw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: who})
			require.NoError(t, err)
			require.Empty(t, payments.Items)
			methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), iw.alpha, "ListPaymentMethods", who, billing.PaymentMethodListParams{})
			require.NoError(t, err)
			require.Empty(t, methods.Items)
		}
	})

	t.Run("OR-J38-S08/credentials-rejected-fail-the-import", func(t *testing.T) {
		iw := newImportWorld(t, "nmi", "stripe", "ccbill")
		refuseNMI(iw.nmi, "critical-import-key")
		iw.stripe.Intercept(func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bearer sk_test_import" },
			func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				return answer(r, http.StatusUnauthorized, `{"error":{"type":"invalid_request_error","message":"Invalid API Key provided"}}`), nil
			})
		iw.ccbill.RequireCredentials("critical-datalink", "rotated-datalink-password", false)

		keys := []string{"nmi", "stripe", "ccbill"}
		failed := map[string]*billing.PSPImport{}
		for _, key := range keys {
			failed[key] = iw.await(t, iw.started(t, key).ID, billing.PSPImportFailed)
			require.Equal(t, billing.PSPImportCredentialsRejected, *failed[key].ErrorCode, "%s: %v", key, failed[key].Error)
		}
		stays := func(why string) {
			t.Helper()
			require.Never(t, func() bool {
				for _, imp := range failed {
					got, err := invoke[*billing.PSPImport](t.Context(), iw.api, "GetPSPImport", imp.ID)
					if err != nil || got.Status != billing.PSPImportFailed {
						return true
					}
				}
				return false
			}, 2*time.Second, 100*time.Millisecond, why)
		}

		iw.restart(t, nil)
		stays("a process loading the same credentials restarts nothing")
		iw.restart(t, func(psps billing.PSPs) {
			psps["nmi"] = importNMIPSP("critical-import-gateway", "critical-import-key-rotated", false)
			psps["stripe"] = importStripePSP("sk_test_import_rotated")
			psps["ccbill"] = importCCBillPSP("0000", "rotated-datalink-password")
		})
		stays("replaced credentials restart nothing")
		for _, key := range keys {
			pulled := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: key}})
			require.NotEqual(t, failed[key].ID, pulled.ID, "%s: a person pulls again", key)
			require.Nil(t, pulled.ErrorCode)
		}
		require.Len(t, iw.imports(t), 3)
	})

	t.Run("OR-J38-S09/provider-unreachable-retries", func(t *testing.T) {
		iw := bootImportWorld(t, "nmi", "stripe")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		iw.stripe.AddSubscription(iw.stripe.AddCustomer(iw.bob.Email, "Bob", nil), "pm_bob", "price_basic", 999, start, start.AddDate(0, 1, 0))
		iw.clock.Advance(time.Minute)
		iw.nmi.QueryUnavailable(true)
		iw.stripe.ChargeListUnavailable(true)
		iw.start(t)

		imports := map[string]billing.PSPImportID{"nmi": iw.started(t, "nmi").ID, "stripe": iw.started(t, "stripe").ID}
		// failing is the import's job once an attempt numbered at least from
		// has failed and waits to retry.
		failing := func(id billing.PSPImportID, from int) *rivertype.JobRow {
			t.Helper()
			var job *rivertype.JobRow
			require.Eventually(t, func() bool {
				jobs, err := iw.fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.import").First(1000))
				if err != nil {
					return false
				}
				for _, j := range jobs.Jobs {
					if strings.Contains(string(j.EncodedArgs), id.UUID().String()) && j.State == rivertype.JobStateRetryable && j.Attempt >= from {
						job = j
					}
				}
				return job != nil
			}, 30*time.Second, 20*time.Millisecond, "attempt %d of %s failed and waits to retry", from, id)
			return job
		}
		// Past the five attempts that used to end an import: each retry is
		// driven at once instead of waiting attempt⁴ seconds.
		const attempts = 8
		for key, id := range imports {
			for from := 1; ; {
				job := failing(id, from)
				require.Equal(t, 10_000, job.MaxAttempts)
				imp, err := invoke[*billing.PSPImport](t.Context(), iw.api, "GetPSPImport", id)
				require.NoError(t, err)
				require.Equal(t, billing.PSPImportPulling, imp.Status, "%s attempt %d: an unreachable provider never fails the import", key, job.Attempt)
				require.Nil(t, imp.Error)
				if job.Attempt >= attempts {
					require.WithinDuration(t, time.Now().Add(time.Hour), job.ScheduledAt, 5*time.Minute, "%d⁴ s waits at most an hour", job.Attempt)
					break
				}
				_, err = iw.fleet.JobRetry(t.Context(), job.ID)
				require.NoError(t, err)
				from = job.Attempt + 1
			}
		}
		rosters, customers := iw.nmi.Reads()["v5:customers"], iw.stripe.Reads("/v1/customers")
		require.Equal(t, 1, rosters)
		iw.nmi.QueryUnavailable(false)
		iw.stripe.ChargeListUnavailable(false)
		for key, id := range imports {
			_, err := iw.fleet.JobRetry(t.Context(), failing(id, attempts).ID)
			require.NoError(t, err)
			imp := iw.await(t, id, billing.PSPImportPulled)
			require.Equal(t, imp.PulledAt, imp.HistoryThrough, key)
			var sales int
			for _, r := range iw.records(t, id) {
				if r.Kind == billing.PSPImportTransaction {
					sales++
				}
			}
			require.Equal(t, 1, sales, "%s: the history read once the provider answers", key)
		}
		require.Equal(t, rosters, iw.nmi.Reads()["v5:customers"], "the roster is not read again")
		require.Equal(t, customers, iw.stripe.Reads("/v1/customers"))
	})

	t.Run("OR-J38-S10/apply-lands-once-per-rail", func(t *testing.T) {
		iw := bootImportWorld(t, "nmi", "stripe", "ccbill")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		gold := iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		iw.stripe.AddProduct("prod_basic", "Basic")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"})
		iw.stripe.AddSubscription(iw.stripe.AddCustomer(iw.bob.Email, "Bob", nil), "pm_bob", "price_basic", 999, start, start.AddDate(0, 1, 0))
		carol := authtest.NewUser(t, iw.auth)
		next := iw.clock.Now().Add(20 * 24 * time.Hour)
		member := iw.ccbill.AddMember(ccbillmock.Member{Username: carol.Username, Email: carol.Email, Signup: start, Rebill: &next})
		iw.ccbill.AddRebill(ccbillmock.Rebill{SubscriptionID: member, At: start.Add(time.Hour), Amount: "23.00"})
		iw.clock.Advance(time.Minute)
		iw.start(t)
		keys := []string{"nmi", "stripe", "ccbill"}
		imports := map[string]billing.PSPImportID{}
		for _, key := range keys {
			imports[key] = iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: key}}).ID
		}

		for _, key := range []string{"gold", "basic", "premium"} {
			_, err := invoke[*billing.Product](t.Context(), iw.api, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{"member:" + key}})
			require.NoError(t, err)
		}
		prices := map[string]billing.PriceID{}
		for _, p := range []billing.CreateProviderPriceParams{
			{ProductKey: "gold", Key: "nmi-gold", PSP: "nmi", PlanID: "gold", Archived: true},
			{ProductKey: "basic", Key: "stripe-basic", PSP: "stripe", PriceID: "price_basic", Archived: true},
			{ProductKey: "premium", Key: "ccbill-23", PSP: "ccbill", FlexID: "681cb38f-afb9-4665-931f-2b896072178a", RecurringBillingOptionID: "0000000023",
				UnitAmount: ptr(int64(23_000_000)), Currency: "USD", BillingIntervalHours: ptr(720), Archived: true},
		} {
			price, err := invoke[*billing.Price](t.Context(), iw.api, "CreateProviderPrice", p)
			require.NoError(t, err)
			prices[p.PSP] = price.ID
		}
		type landed struct{ subscriptions, methods int }
		members := map[string]billing.CustomerID{"nmi": customerOf(iw.alice), "stripe": customerOf(iw.bob), "ccbill": customerOf(carol)}
		book := func() map[string]landed {
			t.Helper()
			out := map[string]landed{}
			for key, who := range members {
				methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), iw.alpha, "ListPaymentMethods", who, billing.PaymentMethodListParams{})
				require.NoError(t, err)
				out[key] = landed{len(iw.subscriptions(t, who)), len(methods.Items)}
			}
			return out
		}
		// Each customer lands with its cards, each subscription awaiting or
		// settled by its provider's read; no charge lands.
		applyAll := func(ids map[string]billing.PSPImportID) {
			t.Helper()
			for key, id := range ids {
				require.NoError(t, iw.link(t, id, billing.LinkPSPImportParams{}))
				for ref, r := range iw.apply(t, id) {
					switch r.Kind {
					case billing.PSPImportCustomer:
						require.Equal(t, billing.PSPImportLanded, r.State, "%s %s: %v", key, ref, deref(r.Reason))
					case billing.PSPImportSubscription:
						requireLanded(t, r)
					}
				}
			}
		}
		bookFirst, err := iw.api.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: iw.clock.Now(), Subscriptions: []billing.DeclaredSubscription{
			{SourceID: "host-first", Customer: members["nmi"], Price: prices["nmi"], Rail: billing.RailNMI,
				PSP: billing.PSPRef{Key: "nmi"}, RailSubscriptionID: gold},
		}})
		require.NoError(t, err)
		require.Equal(t, []string{"host-first"}, bookFirst.Imported)
		firstID := onlySubscription(t, iw.alpha, members["nmi"]).ID
		applyAll(imports)
		require.Equal(t, firstID, onlySubscription(t, iw.alpha, members["nmi"]).ID, "the roster takes the subscription the host book applied")
		want := map[string]landed{"nmi": {1, 1}, "stripe": {1, 1}, "ccbill": {1, 0}}
		require.Equal(t, want, book())
		iw.settled(t, imports["nmi"], gold)
		methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), iw.alpha, "ListPaymentMethods", customerOf(iw.alice), billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Equal(t, billing.RailNMI, methods.Items[0].Rail, "the NMI vault lands as the customer's card")
		require.NotNil(t, methods.Items[0].Card, "NMI's read states the card")
		require.Equal(t, "4242", *methods.Items[0].Card.Last4)
		for key, who := range members {
			payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), iw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: who})
			require.NoError(t, err)
			for _, p := range payments.Items {
				require.Equal(t, billing.Rail(key), *p.Rail, "a read records only its own provider's charges")
			}
		}

		// A host's source IDs and CCBill's alternate spelling are independent
		// of the provider key. The same subscriptions keep their staged rows.
		hostBook := billing.DeclaredBilling{AsOf: iw.clock.Now()}
		before := map[string]billing.SubscriptionID{}
		providerRefs := map[string]string{}
		for _, key := range keys {
			subscriptions := iw.subscriptions(t, members[key])
			require.Len(t, subscriptions, 1)
			sub := subscriptions[0]
			require.NotNil(t, sub.RailSubscriptionID)
			before[key] = sub.ID
			providerRefs[key] = *sub.RailSubscriptionID
			ref := *sub.RailSubscriptionID
			if key == "ccbill" {
				ref = "0" + ref
			}
			hostBook.Subscriptions = append(hostBook.Subscriptions, billing.DeclaredSubscription{
				SourceID: "host-" + key, Customer: members[key], Price: prices[key], Rail: billing.Rail(key),
				PSP: billing.PSPRef{Key: key}, RailSubscriptionID: ref,
			})
		}
		res, err := iw.api.Merchant().Import(t.Context(), hostBook)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"host-nmi", "host-stripe", "host-ccbill"}, res.Skipped)
		require.Empty(t, res.Imported)
		require.Empty(t, res.Blocked)
		assertReceipt := func(runs map[string]billing.PSPImportID) {
			t.Helper()
			for _, key := range keys {
				subs := iw.subscriptions(t, members[key])
				require.Len(t, subs, 1)
				require.Equal(t, before[key], subs[0].ID)
				require.Equal(t, providerRefs[key], *subs[0].RailSubscriptionID)
				var count, staged int
				require.NoError(t, iw.pool.QueryRow(t.Context(), "SELECT count(*), count(*) FILTER (WHERE import_id = $3 AND data IS NOT NULL) FROM "+
					pgx.Identifier{iw.schema, "import_records"}.Sanitize()+" WHERE merchant_id = $1 AND object_id = $2 AND kind = 'subscription'",
					iw.alpha.MerchantID().UUID(), before[key].UUID(), runs[key].UUID()).Scan(&count, &staged))
				require.Equal(t, 1, count, "%s has one exact import record", key)
				require.Equal(t, 1, staged, "%s row retains roster review data and ownership", key)
			}
		}
		assertReceipt(imports)

		applyAll(imports)
		require.Equal(t, want, book(), "relinking and applying again lands nothing twice")
		later := map[string]billing.PSPImportID{}
		for _, key := range keys {
			later[key] = iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: key}}).ID
		}
		applyAll(later)
		require.Equal(t, want, book(), "a later import of the same PSP lands nothing it holds")
		assertReceipt(later)
	})

	t.Run("OR-J38-S102/exact-ccbill-identities-stay-in-their-provider-accounts", func(t *testing.T) {
		iw := bootImportWorld(t, "ccbill", "ccbill-two")
		product, err := invoke[*billing.Product](t.Context(), iw.api, "CreateProduct", billing.CreateProductParams{Key: "legacy-access", DisplayName: "Legacy access"})
		require.NoError(t, err)
		rows := []billing.DeclaredSubscription{
			{SourceID: "first", Customer: customerOf(iw.alice), Product: product.ID,
				Rail: billing.RailCCBill, PSP: billing.PSPRef{Key: "ccbill"}, RailSubscriptionID: "00000456"},
			{SourceID: "second", Customer: customerOf(iw.bob), Product: product.ID,
				Rail: billing.RailCCBill, PSP: billing.PSPRef{Key: "ccbill-two"}, RailSubscriptionID: "0000456"},
		}
		book := billing.DeclaredBilling{AsOf: iw.clock.Now(), Subscriptions: rows}
		res, err := iw.api.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"first", "second"}, res.Imported)
		first := onlySubscription(t, iw.alpha, rows[0].Customer)
		second := onlySubscription(t, iw.alpha, rows[1].Customer)
		require.NotEqual(t, first.ID, second.ID)

		rows[0].SourceID, rows[1].SourceID = "again-first", "again-second"
		rows[0].RailSubscriptionID, rows[1].RailSubscriptionID = "456", "456"
		book.Subscriptions = []billing.DeclaredSubscription{rows[1], rows[0]}
		res, err = iw.api.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, res.Imported)
		require.ElementsMatch(t, []string{"again-first", "again-second"}, res.Skipped)
		require.Equal(t, first, onlySubscription(t, iw.alpha, rows[0].Customer))
		require.Equal(t, second, onlySubscription(t, iw.alpha, rows[1].Customer))
		var records int
		require.NoError(t, iw.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+
			pgx.Identifier{iw.schema, "import_records"}.Sanitize()+" WHERE merchant_id = $1 AND kind = 'subscription'",
			iw.alpha.MerchantID().UUID()).Scan(&records))
		require.Equal(t, 2, records)
	})

	t.Run("OR-J38-S11/stripe-customer-attribution", func(t *testing.T) {
		iw := bootImportWorld(t, "stripe")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(time.Second)
		for _, p := range []stripemock.Price{{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"}, {ID: "price_extra", Product: "prod_extra", Amount: 500, Interval: "month"}} {
			iw.stripe.AddProduct(p.Product, p.Product)
			iw.stripe.AddPrice(p)
		}
		carol, dave := authtest.NewUser(t, iw.auth), authtest.NewUser(t, iw.auth)
		customers := map[string]string{}
		for name, u := range map[string]authtest.User{"alice": iw.alice, "bob": iw.bob, "carol": carol} {
			customers[name] = iw.stripe.AddCustomer(u.Email, name, nil)
			iw.stripe.AddSubscription(customers[name], "pm_"+name, "price_basic", 999, start, start.AddDate(0, 1, 0))
		}
		// Bob already maps another Stripe customer (made by a checkout); Carol's
		// belongs to Dave.
		pspID := iw.psp(t, "stripe")
		held, err := iw.api.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: iw.clock.Now(), DefaultPSP: billing.PSPRef{ID: &pspID},
			Customers: []billing.DeclaredCustomer{{Customer: customerOf(iw.bob)}, {Customer: customerOf(dave)}},
			PSPCustomers: []billing.DeclaredPSPCustomer{{SourceID: "bob", Customer: customerOf(iw.bob), Rail: "stripe", RemoteCustomerRef: "cus_from_checkout"},
				{SourceID: "dave", Customer: customerOf(dave), Rail: "stripe", RemoteCustomerRef: customers["carol"]}}})
		require.NoError(t, err)
		require.Empty(t, held.Reasons)
		iw.clock.Advance(time.Minute)
		iw.start(t)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}})
		for _, p := range []billing.CreateProviderPriceParams{{Key: "basic", PSP: "stripe", PriceID: "price_basic"}, {Key: "extra", PSP: "stripe", PriceID: "price_extra"}} {
			_, err := invoke[*billing.Product](t.Context(), iw.api, "CreateProduct", billing.CreateProductParams{Key: p.Key, DisplayName: p.Key, Entitlements: []string{"member:" + p.Key}})
			require.NoError(t, err)
			p.ProductKey, p.Key = p.Key, "stripe-"+p.Key
			_, err = invoke[*billing.Price](t.Context(), iw.api, "CreateProviderPrice", p)
			require.NoError(t, err)
		}
		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		recs := iw.apply(t, imp.ID)
		require.Equal(t, billing.PSPImportLanded, recs[customers["alice"]].State)
		require.Nil(t, recs[customers["alice"]].Reason)
		require.Equal(t, billing.PSPImportLanded, recs[customers["bob"]].State, "a customer already mapping another keeps it")
		require.Equal(t, billing.PSPImportBlocked, recs[customers["carol"]].State, "a customer object another customer holds blocks only its customer")
		require.Contains(t, *recs[customers["carol"]].Reason, customerOf(dave).UUID().String())
		require.Len(t, iw.subscriptions(t, customerOf(iw.alice)), 1)
		require.Len(t, iw.subscriptions(t, customerOf(iw.bob)), 1)
		require.Empty(t, iw.subscriptions(t, customerOf(carol)))

		// Stripe bills Alice's customer for a subscription OpenRails never
		// sold: no user id names her; the landed link does.
		oob := iw.stripe.AddSubscription(customers["alice"], "pm_alice_extra", "price_extra", 500, iw.clock.Now().Add(-time.Hour), iw.clock.Now().AddDate(0, 1, 0))
		body := stripeNotice(t, "evt_out_of_band", "customer.subscription.updated", stripemock.Object{"id": oob, "object": "subscription"})
		status, raw := callback(t, iw.authorityWorld, "acct_import", body, stripeSignature(body, "whsec_import"))
		require.Equal(t, http.StatusOK, status, raw)
		require.Eventually(t, func() bool {
			subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), iw.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customerOf(iw.alice)})
			return err == nil && len(subs.Items) == 2
		}, 30*time.Second, 50*time.Millisecond, "the out-of-band subscription is Alice's")
		require.True(t, iw.entitled(t, customerOf(iw.alice), "member:extra"))
	})

	t.Run("OR-J38-S141/a-stripe-subscription-billing-several-prices-lands-on-none-and-seats-land-on-their-price", func(t *testing.T) {
		iw := newImportWorld(t, "stripe")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(time.Second)
		prices := map[string]*billing.Price{}
		for _, p := range []stripemock.Price{{ID: "price_basic", Product: "prod_basic", Amount: 999, Interval: "month"}, {ID: "price_addon", Product: "prod_addon", Amount: 300, Interval: "month"}} {
			iw.stripe.AddProduct(p.Product, p.Product)
			iw.stripe.AddPrice(p)
			key := strings.TrimPrefix(p.ID, "price_")
			product, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{"member:" + key}})
			require.NoError(t, err)
			prices[key], err = invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "stripe-" + key, PSP: "stripe", PriceID: p.ID})
			require.NoError(t, err)
		}
		// Alice's subscription bills the base and an add-on; Bob's bills
		// three seats of the base.
		alice := iw.stripe.AddCustomer(iw.alice.Email, "Alice", nil)
		bundle := iw.stripe.AddSubscription(alice, "pm_alice", "price_basic", 1299, start, start.AddDate(0, 1, 0))
		iw.stripe.AddSubscriptionItem(bundle, "price_addon", 300)
		bob := iw.stripe.AddCustomer(iw.bob.Email, "Bob", nil)
		seats := iw.stripe.AddSubscription(bob, "pm_bob", "price_basic", 2997, start, start.AddDate(0, 1, 0))
		iw.stripe.SetQuantity(seats, 3)

		since := start.Add(-24 * time.Hour)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}, HistorySince: &since})
		recs := iw.apply(t, imp.ID)
		require.Equal(t, billing.PSPImportBlocked, recs[bundle].State, "a subscription billing two prices lands on neither")
		require.Contains(t, deref(recs[bundle].Reason), "2 prices")
		requireLanded(t, recs[seats])
		require.Empty(t, iw.subscriptions(t, customerOf(iw.alice)))

		// The refresh's read of the roster and Stripe's own event of it place
		// it on no price either.
		refreshMerchant(t, iw.fleet, iw.alpha.MerchantID().UUID())
		body := stripeNotice(t, "evt_bundle", "customer.subscription.updated", stripemock.Object{"id": bundle, "object": "subscription"})
		status, raw := callback(t, iw.authorityWorld, "acct_import", body, stripeSignature(body, "whsec_import"))
		require.Equal(t, http.StatusOK, status, raw)
		settle(t, iw.fleet, "openrails.subscription_converge")
		require.Empty(t, iw.subscriptions(t, customerOf(iw.alice)), "nothing lands it on its first item's price")
		unattributed := onlyFinding(t, iw.world, "life.subscription.unattributed")
		require.Equal(t, "several_prices", unattributed.CauseKey)

		// Stripe's seats are its own: the subscription is its price's.
		iw.converge(t, customerOf(iw.bob), seats)
		held := iw.subscriptions(t, customerOf(iw.bob))
		require.Len(t, held, 1)
		require.Equal(t, prices["basic"].ID, *held[0].PriceID)
	})

	t.Run("OR-J38-S12/psp-added-and-rotated-at-runtime-pulls-only-when-asked", func(t *testing.T) {
		a, p := newPSPWorld(t)
		iw := &importWorld{authorityWorld: a, api: a.alphaRemote, fleet: startFleet(t, a.world)}
		// A restricted key the provider lets probe its account but not read
		// its customers.
		p.provider.core.Intercept(func(r *http.Request) bool { return r.URL.Path == "/v1/customers" }, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusForbidden, `{"error":{"type":"invalid_request_error","message":"The provided key does not have the required permissions"}}`), nil
		})
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		iw.noImports(t)
		imp := iw.await(t, iw.started(t, "stripe").ID, billing.PSPImportFailed)
		require.Equal(t, billing.PSPImportCredentialsRejected, *imp.ErrorCode)

		// The merchant rotates to a key that reads them: the failed
		// import stays failed until a person pulls again.
		p.provider.core.ClearIntercepts()
		_, err = invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{ExpectedRevision: &psp.Revision, Credentials: map[string]string{"secret_key": "sk_test_rotated"}})
		require.NoError(t, err)
		require.Never(t, func() bool {
			got, err := invoke[*billing.PSPImport](t.Context(), a.alphaRemote, "GetPSPImport", imp.ID)
			return err != nil || got.Status != billing.PSPImportFailed
		}, 2*time.Second, 100*time.Millisecond, "rotating restarts nothing")
		pulled := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}})
		require.NotEqual(t, imp.ID, pulled.ID)
		require.Empty(t, p.provider.effects(t), "the pull moves no money")
	})

	t.Run("OR-J38-S13/unreadable-answer-fails-visibly", func(t *testing.T) {
		iw := bootImportWorld(t, "stripe")
		// Stripe answers a customer list OpenRails cannot read: no later
		// attempt reads it either.
		iw.stripe.Intercept(func(r *http.Request) bool { return r.Method == http.MethodGet && r.URL.Path == "/v1/customers" },
			func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				return answer(r, http.StatusOK, `{"object":"list","url":"/v1/customers","has_more":false,"data":[{"object":"customer","email":"nobody@example.com"}]}`), nil
			})
		iw.start(t)
		id := iw.started(t, "stripe").ID
		var last *rivertype.JobRow
		require.Eventually(t, func() bool {
			imp, err := invoke[*billing.PSPImport](t.Context(), iw.api, "GetPSPImport", id)
			if err != nil {
				return false
			}
			if imp.Status == billing.PSPImportFailed {
				return true
			}
			jobs, err := iw.fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.import").First(1000))
			if err != nil {
				return false
			}
			for _, j := range jobs.Jobs {
				if strings.Contains(string(j.EncodedArgs), id.UUID().String()) && j.State == rivertype.JobStateRetryable {
					last = j
					_, _ = iw.fleet.JobRetry(t.Context(), j.ID)
				}
			}
			return false
		}, 60*time.Second, 50*time.Millisecond, "the import fails")
		require.NotNil(t, last)
		imp := iw.await(t, id, billing.PSPImportFailed)
		require.Contains(t, *imp.Error, "stripe customer is unreadable")
		require.Nil(t, imp.ErrorCode, "no configuration change fixes it")
		var job *rivertype.JobRow
		require.Eventually(t, func() bool {
			got, err := iw.fleet.JobGet(t.Context(), last.ID)
			job = got
			return err == nil && got.State == rivertype.JobStateCancelled
		}, 20*time.Second, 20*time.Millisecond, "the job ends with the import")
		require.Equal(t, 5, job.Attempt, "a failure no attempt outlives is tried 5 times")
		require.Len(t, iw.jobs(t, id), 1)
		require.NoError(t, invokeErr(t.Context(), iw.api, "DeletePSPImport", id), "a failed import can be deleted")
	})

	t.Run("OR-J38-S98/nmi-plan-declared-terms-stand-in-until-nmi-answers", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		var down atomic.Bool
		down.Store(true)
		iw.nmi.Intercept(func(r *http.Request) bool { return strings.Contains(r.URL.Path, "/plans/") }, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			if down.Load() {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			}
			return serve(), nil
		})
		apply := func(planTerms string) *billing.CatalogApplicationReceipt {
			document, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  gold:\n    display_name: Gold\n    entitlements: [member:gold]\n    provider_prices:\n" + planTerms))
			require.NoError(t, err)
			receipt, err := iw.alphaRemote.Catalog().Apply(t.Context(), document)
			require.NoError(t, err)
			return receipt
		}
		price := func(key string) billing.Price {
			prices, err := invoke[*billing.ListPage[billing.Price]](t.Context(), iw.alpha, "ListPrices", billing.PriceListParams{ProductKey: "gold", Key: key})
			require.NoError(t, err)
			require.Len(t, prices.Items, 1, key)
			return prices.Items[0]
		}

		// NMI does not answer: a plan declaring its terms takes them,
		// unconfirmed, with a warning.
		receipt := apply("      nmi-gold: {psp: nmi, plan_id: gold, amount: 20 USD, billing_interval: 30 days, archived: true}\n")
		require.Len(t, receipt.Warnings, 1)
		require.False(t, receipt.Warnings[0].Refused)
		require.Equal(t, "nmi-gold", receipt.Warnings[0].Key)
		require.Contains(t, receipt.Warnings[0].Message, "declared terms")
		gold := price("nmi-gold")
		require.EqualValues(t, 20_000_000, gold.UnitAmount)
		require.Equal(t, catalog.Currency("USD"), gold.Currency)
		require.Equal(t, 720, *gold.BillingIntervalHours)
		require.Equal(t, "gold", gold.Provider.IDs["plan_id"])
		verified, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "VerifyPrice", gold.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusUnknown, verified.Provider.SyncStatus, "unconfirmed until NMI answers")
		// A plan stating no terms is still refused.
		_, err = invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "gold", Key: "nmi-silver", PSP: "nmi", PlanID: "silver"})
		requireCode(t, err, billing.CodeProviderPriceUnreadable)

		// NMI answers: the declared terms are confirmed in place.
		down.Store(false)
		verified, err = invoke[*billing.Price](t.Context(), iw.alphaRemote, "VerifyPrice", gold.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusInSync, verified.Provider.SyncStatus)
		require.Empty(t, verified.Provider.Drift)

		// NMI's terms win over a declaration that differs, which is reported.
		receipt = apply("      nmi-gold: {psp: nmi, plan_id: gold, amount: 20 USD, billing_interval: 30 days, archived: true}\n" +
			"      nmi-silver: {psp: nmi, plan_id: silver, amount: 12 USD, billing_interval: 30 days, archived: true}\n")
		require.Len(t, receipt.Warnings, 1)
		require.False(t, receipt.Warnings[0].Refused)
		require.Equal(t, "nmi-silver", receipt.Warnings[0].Key)
		require.Contains(t, receipt.Warnings[0].Message, "12.00")
		silver := price("nmi-silver")
		require.EqualValues(t, 10_000_000, silver.UnitAmount)
		require.Equal(t, gold.ID, price("nmi-gold").ID, "confirmed terms keep the declared price")

		// An NMI plan states no trial.
		_, err = invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "gold", Key: "nmi-trial", PSP: "nmi", PlanID: "gold",
			UnitAmount: new(int64(20_000_000)), Currency: "USD", BillingIntervalHours: new(720), TrialUnitAmount: new(int64(1_000_000)), TrialDurationHours: new(168)})
		requireCode(t, err, billing.CodeInvalidParam)
		require.Empty(t, iw.nmi.Unexpected())
	})

	t.Run("OR-J38-S131/the-mapping-lists-read-the-provider-live-and-an-import-what-it-staged", func(t *testing.T) {
		iw := newImportWorld(t, "nmi", "stripe")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "legacy", Name: "Legacy", Amount: "15.00", Days: 30})
		gold := iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		legacy := iw.nmiMember(t, iw.bob.Email, "legacy", "15.00", start)
		iw.nmi.RemovePlan("legacy")
		since := start.Add(-24 * time.Hour)
		imp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		require.Zero(t, iw.nmi.Reads()["v5:plans"], "the pull lists no catalog")

		// The import's plans are what its subscriptions stated: NMI is not
		// read, and the plan it deleted is listed.
		reads := iw.nmi.Reads()
		plans := iw.plans(t, imp.ID, nil)
		for _, kind := range []string{"v5:plans", "v5:plans/{id}"} {
			require.Equal(t, reads[kind], iw.nmi.Reads()[kind], "an import's plans read no plan at NMI")
		}
		require.Len(t, plans, 2)
		require.Equal(t, "Gold", *plans["gold"].Name)
		require.Equal(t, "20.00", *plans["gold"].Terms.StatedAmount)
		require.Equal(t, "15.00", *plans["legacy"].Terms.StatedAmount, "the deleted plan's terms, as its subscription states them")
		require.Equal(t, 720, *plans["legacy"].Terms.BillingIntervalHours)
		require.Equal(t, 1, plans["legacy"].Subscriptions)
		require.Nil(t, plans["legacy"].Price)

		// NMI adds a plan and reprices another after the pull: the PSP's list
		// reads NMI on each call.
		iw.nmi.AddPlan(nmimock.Plan{ID: "bronze", Name: "Bronze", Amount: "5.00", Months: 1})
		iw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "12.00", Days: 30})
		listed := iw.catalog(t, billing.ProviderCatalogListParams{PSP: "nmi"})
		require.Equal(t, reads["v5:plans"]+1, iw.nmi.Reads()["v5:plans"], "the list reads NMI")
		require.ElementsMatch(t, []string{"bronze", "gold", "silver"}, slices.Collect(maps.Keys(listed)), "NMI lists no deleted plan")
		require.Equal(t, "12.00", *listed["silver"].Terms.StatedAmount, "NMI's current amount")
		require.Equal(t, 1, *listed["bronze"].Terms.BillingIntervalMonths)
		require.Nil(t, listed["gold"].Price)
		require.False(t, listed["gold"].Retired)

		// Mapping reads NMI now: the repriced amount, not what the pull saw.
		goldProduct, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "gold", DisplayName: "Gold", Entitlements: []string{"member:gold"}})
		require.NoError(t, err)
		silverPrice, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: goldProduct.ID, Key: "nmi-silver", PSP: "nmi", PlanID: "silver", Archived: true})
		require.NoError(t, err)
		require.EqualValues(t, 12_000_000, silverPrice.UnitAmount)
		goldPrice, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: goldProduct.ID, Key: "nmi-gold", PSP: "nmi", PlanID: "gold"})
		require.NoError(t, err)
		require.EqualValues(t, 20_000_000, goldPrice.UnitAmount)
		require.False(t, goldPrice.Provider.Retired)
		// The plan NMI deleted maps on its subscription's terms, retired.
		legacyProduct, err := invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "legacy", DisplayName: "Legacy", Entitlements: []string{"member:legacy"}})
		require.NoError(t, err)
		legacyPrice, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: legacyProduct.ID, Key: "nmi-legacy", PSP: "nmi", PlanID: "legacy", Archived: true})
		require.NoError(t, err, "a plan gone from the gateway still maps")
		require.EqualValues(t, 15_000_000, legacyPrice.UnitAmount)
		require.Equal(t, 720, *legacyPrice.BillingIntervalHours)
		require.False(t, legacyPrice.Provider.Retired, "NMI's lone not-found is no evidence: a plausible pull decides")
		// One neither NMI nor a staged subscription knows is refused.
		_, err = invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: legacyProduct.ID, Key: "nmi-nowhere", PSP: "nmi", PlanID: "nowhere"})
		requireCode(t, err, billing.CodeInvalidParam)
		require.Empty(t, iw.plans(t, imp.ID, new(false)), "both plans are mapped")
		require.Equal(t, legacyPrice.ID, *iw.plans(t, imp.ID, new(true))["legacy"].Price)
		require.Equal(t, []string{"bronze"}, slices.Collect(maps.Keys(iw.catalog(t, billing.ProviderCatalogListParams{PSP: "nmi", Mapped: new(false)}))))

		require.NoError(t, iw.link(t, imp.ID, billing.LinkPSPImportParams{}))
		recs := iw.apply(t, imp.ID)
		requireLanded(t, recs[gold])
		requireLanded(t, recs[legacy])
		iw.clock.Advance(time.Hour)
		// A re-pull takes the PSP's records into its import.
		imp = iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		legacyNow, err := invoke[*billing.Price](t.Context(), iw.alpha, "GetPrice", legacyPrice.ID)
		require.NoError(t, err)
		require.True(t, legacyNow.Provider.Retired, "the next pull, its roster plausible, finds the plan gone")

		// NMI does not answer: the list is a refusal to retry, never a stale
		// copy; the import's plans need no NMI.
		iw.nmi.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/plans")
		},
			func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				return answer(r, http.StatusServiceUnavailable, `{"type":"error","error_code":"unavailable","message":"unavailable"}`), nil
			})
		_, err = invoke[*billing.ListPage[billing.ProviderCatalogPrice]](t.Context(), iw.api, "ListProviderCatalog", billing.ProviderCatalogListParams{PSP: "nmi"})
		status, code := refusalCode(t, err)
		require.Equal(t, http.StatusBadGateway, status)
		require.Equal(t, billing.CodeProviderPriceUnreadable, code)
		require.Len(t, iw.plans(t, imp.ID, nil), 2)
		iw.nmi.ClearIntercepts()
		require.Len(t, iw.catalog(t, billing.ProviderCatalogListParams{PSP: "nmi"}), 3, "a retry reads NMI again")

		// Stripe never lists a price made inline on a subscription: the import
		// lists it from its subscription, and mapping reads it once.
		iw.stripe.AddProduct("prod_inline", "Inline")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_inline", Product: "prod_inline", Amount: 1500, Interval: "month", Inline: true})
		iw.stripe.AddSubscription(iw.stripe.AddCustomer("inline@example.invalid", "Inline", nil), "pm_inline", "price_inline", 1500, start, start.AddDate(0, 1, 0))
		stripeImp := iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "stripe"}, HistorySince: &since})
		require.Zero(t, iw.stripe.Reads("/v1/prices"), "the pull lists no Stripe catalog and reads no unbound price")
		inline := iw.plans(t, stripeImp.ID, nil)["price_inline"]
		require.Equal(t, "15.00", *inline.Terms.StatedAmount)
		require.Equal(t, catalog.Currency("USD"), *inline.Terms.Currency)
		require.Equal(t, 1, *inline.Terms.BillingIntervalMonths)
		require.Equal(t, 1, inline.Subscriptions)
		require.NotContains(t, iw.catalog(t, billing.ProviderCatalogListParams{PSP: "stripe"}), "price_inline")
		reads = map[string]int{"price": iw.stripe.Reads("/v1/prices/price_inline")}
		inlinePrice, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: legacyProduct.ID, Key: "stripe-inline", PSP: "stripe", PriceID: "price_inline", Archived: true})
		require.NoError(t, err)
		require.EqualValues(t, 15_000_000, inlinePrice.UnitAmount)
		require.Equal(t, reads["price"]+1, iw.stripe.Reads("/v1/prices/price_inline"))
		require.Empty(t, iw.nmi.Unexpected())
	})

	t.Run("OR-J38-S132/a-bound-plan-the-provider-retires-flags-its-binding", func(t *testing.T) {
		iw := newImportWorld(t, "nmi", "stripe")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		var gone *string
		require.NoError(t, iw.pool.QueryRow(t.Context(), "SELECT to_regclass($1)::text", pgx.Identifier{iw.schema, "provider_catalog_objects"}.Sanitize()).Scan(&gone))
		require.Nil(t, gone, "no copy of a provider's catalog is stored")
		retiredAt := func(ref string) *time.Time { return iw.retiredAt(t, ref) }
		retired := func(price *billing.Price) bool {
			t.Helper()
			got, err := invoke[*billing.Price](t.Context(), iw.alpha, "GetPrice", price.ID)
			require.NoError(t, err)
			return got.Provider.Retired
		}
		for _, p := range []nmimock.Plan{{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30}, {ID: "silver", Name: "Silver", Amount: "10.00", Days: 30}, {ID: "spare", Name: "Spare", Amount: "8.00", Days: 30}} {
			iw.nmi.AddPlan(p)
		}
		prices := iw.premium(t, "gold", "silver", "spare")
		require.False(t, retired(prices["silver"]))
		require.Nil(t, retiredAt("silver"))

		// NMI deletes silver: the next pull reads each bound plan by id, lists
		// no catalog, and flags silver's binding.
		iw.nmiMember(t, iw.alice.Email, "gold", "20.00", start)
		iw.nmi.RemovePlan("silver")
		byID := iw.nmi.Reads()["v5:plans/{id}"]
		since := start.Add(-24 * time.Hour)
		iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		require.Zero(t, iw.nmi.Reads()["v5:plans"], "the pull lists no catalog")
		require.Equal(t, byID+3, iw.nmi.Reads()["v5:plans/{id}"], "each bound plan is read once")
		require.True(t, retired(prices["silver"]))
		first := retiredAt("silver")
		require.NotNil(t, first)
		require.False(t, retired(prices["gold"]))
		require.Nil(t, retiredAt("gold"))
		gold, err := invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", prices["gold"].ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusInSync, gold.Provider.SyncStatus)

		// Seen gone again, it keeps when it was first seen gone; NMI restoring
		// it clears the flag at the next read.
		iw.clock.Advance(time.Hour)
		iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		require.Equal(t, first, retiredAt("silver"))
		verified, err := invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", prices["silver"].ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusMissing, verified.Provider.SyncStatus)
		require.True(t, verified.Provider.Retired)
		iw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		verified, err = invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", prices["silver"].ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusInSync, verified.Provider.SyncStatus)
		require.False(t, retired(prices["silver"]))
		require.Nil(t, retiredAt("silver"))

		// A 404 without NMI's own not-found answer (a proxy, a moved route) is
		// no evidence the plan is gone.
		iw.nmi.FailRequests(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/plans/spare") }, http.StatusNotFound, 1)
		unknown, err := invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", prices["spare"].ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusUnknown, unknown.Provider.SyncStatus)
		require.False(t, retired(prices["spare"]))

		// Stripe: a price read by id reads its product, whose archive or
		// deletion retires it; a price Stripe states no usable amount for is
		// refused at mapping.
		for _, product := range []string{"prod_a", "prod_c", "prod_odd"} {
			iw.stripe.AddProduct(product, product)
		}
		for _, p := range []stripemock.Price{
			{ID: "price_a", Product: "prod_a", Amount: 999, Interval: "month"},
			{ID: "price_c", Product: "prod_c", Amount: 1999, Interval: "month"},
			{ID: "price_xyz", Product: "prod_odd", Currency: "xyz", Amount: 500, Interval: "month"},
			{ID: "price_custom", Product: "prod_odd", Custom: true, Interval: "month"},
		} {
			iw.stripe.AddPrice(p)
		}
		_, err = invoke[*billing.Product](t.Context(), iw.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "odd", DisplayName: "odd", Entitlements: []string{"member:odd"}})
		require.NoError(t, err)
		for ref, reason := range map[string]string{"price_xyz": "XYZ, which OpenRails does not support", "price_custom": "no fixed amount"} {
			_, err := invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "odd", Key: ref, PSP: "stripe", PriceID: ref})
			requireCode(t, err, billing.CodeInvalidParam)
			require.ErrorContains(t, err, reason)
		}
		stripePrices := map[string]*billing.Price{}
		for _, key := range []string{"a", "c"} {
			stripePrices[key], err = invoke[*billing.Price](t.Context(), iw.alphaRemote, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductKey: "odd", Key: "stripe-" + key, PSP: "stripe", PriceID: "price_" + key, Archived: true})
			require.NoError(t, err)
			require.False(t, stripePrices[key].Provider.Retired)
		}
		iw.stripe.SetProductActive("prod_a", false)
		a, err := invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", stripePrices["a"].ID)
		require.NoError(t, err)
		require.True(t, a.Provider.Retired, "an archived product retires its price")
		require.NotNil(t, retiredAt("price_a"))
		iw.stripe.DeleteProduct("prod_c")
		c, err := invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", stripePrices["c"].ID)
		require.NoError(t, err)
		require.True(t, c.Provider.Retired, "a deleted product retires its price")
		iw.stripe.SetProductActive("prod_a", true)
		a, err = invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", stripePrices["a"].ID)
		require.NoError(t, err)
		require.False(t, a.Provider.Retired)
		require.Nil(t, retiredAt("price_a"))
		// A Stripe 404 that is not resource_missing (a moved route, a proxy)
		// is no evidence either.
		iw.stripe.Intercept(func(r *http.Request) bool { return r.URL.Path == "/v1/prices/price_a" }, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusNotFound, `{"error":{"type":"invalid_request_error","message":"Unrecognized request URL"}}`), nil
		})
		a, err = invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", stripePrices["a"].ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusUnknown, a.Provider.SyncStatus)
		require.False(t, a.Provider.Retired)
		require.Nil(t, retiredAt("price_a"))
		iw.stripe.ClearIntercepts()
		require.Empty(t, iw.nmi.Unexpected())
	})

	t.Run("OR-J38-S133/a-catalog-apply-keeps-a-provider-price-whose-plan-is-gone", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		start := iw.clock.Now().Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		iw.nmi.AddPlan(nmimock.Plan{ID: "silver", Name: "Silver", Amount: "10.00", Days: 30})
		apply := func(prices string) *billing.CatalogApplicationReceipt {
			t.Helper()
			document, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  gold:\n    display_name: Gold\n    entitlements: [member:gold]\n    provider_prices:\n" + prices))
			require.NoError(t, err)
			receipt, err := iw.alphaRemote.Catalog().Apply(t.Context(), document)
			require.NoError(t, err)
			return receipt
		}
		price := func(key string) billing.Price {
			t.Helper()
			prices, err := invoke[*billing.ListPage[billing.Price]](t.Context(), iw.alpha, "ListPrices", billing.PriceListParams{ProductKey: "gold", Key: key})
			require.NoError(t, err)
			require.Len(t, prices.Items, 1, key)
			return prices.Items[0]
		}
		require.Empty(t, apply("      nmi-gold: {psp: nmi, plan_id: gold, archived: true}\n").Warnings)
		gold := price("nmi-gold")

		// NMI deletes gold, which no import staged: an apply reading it again
		// (an unchanged declaration is read only at its revision) keeps its
		// price's terms with a warning and lands the rest.
		iw.nmi.RemovePlan("gold")
		receipt := apply(fmt.Sprintf("      nmi-gold: {psp: nmi, plan_id: gold, archived: true, expected_revision: %d}\n", gold.Revision) +
			"      nmi-silver: {psp: nmi, plan_id: silver, archived: true}\n")
		require.Len(t, receipt.Warnings, 1)
		require.Equal(t, "nmi-gold", receipt.Warnings[0].Key)
		require.False(t, receipt.Warnings[0].Refused)
		require.Contains(t, receipt.Warnings[0].Message, "keeps its terms")
		kept := price("nmi-gold")
		require.Equal(t, gold.ID, kept.ID)
		require.EqualValues(t, 20_000_000, kept.UnitAmount)
		require.False(t, kept.Provider.Retired, "NMI's lone not-found is no evidence")
		require.Nil(t, iw.retiredAt(t, "gold"))
		require.EqualValues(t, 10_000_000, price("nmi-silver").UnitAmount)

		// A pull whose roster is plausible finds it gone.
		iw.nmiMember(t, iw.alice.Email, "silver", "10.00", start)
		since := start.Add(-24 * time.Hour)
		iw.pull(t, billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}, HistorySince: &since})
		retired, err := invoke[*billing.Price](t.Context(), iw.alpha, "GetPrice", gold.ID)
		require.NoError(t, err)
		require.True(t, retired.Provider.Retired)
		require.NotNil(t, iw.retiredAt(t, "gold"))
		require.Empty(t, iw.nmi.Unexpected())
	})

	t.Run("OR-J38-S134/a-lone-nmi-not-found-flags-nothing", func(t *testing.T) {
		iw := newImportWorld(t, "nmi")
		iw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		prices := iw.premium(t, "gold")

		// The PSP's key now reads another account: NMI answers E_NOT_FOUND for
		// every plan, as it does for one deleted.
		iw.nmi.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/plans/")
		},
			func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				return answer(r, http.StatusNotFound, `{"type":"notFound","error_code":"E_NOT_FOUND","message":"not found"}`), nil
			})
		verified, err := invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", prices["gold"].ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusMissing, verified.Provider.SyncStatus)
		require.False(t, verified.Provider.Retired, "a lone not-found retires nothing")
		require.Nil(t, iw.retiredAt(t, "gold"))
		stored, err := invoke[*billing.Price](t.Context(), iw.alpha, "GetPrice", prices["gold"].ID)
		require.NoError(t, err)
		require.False(t, stored.Provider.Retired)

		iw.nmi.ClearIntercepts()
		verified, err = invoke[*billing.Price](t.Context(), iw.alpha, "VerifyPrice", prices["gold"].ID)
		require.NoError(t, err)
		require.Equal(t, billing.SyncStatusInSync, verified.Provider.SyncStatus)
		require.Empty(t, iw.nmi.Unexpected())
	})
}
