//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/open-rails/openrails/internal/subscriptionlog"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// stripeAccounts is two independent Stripe accounts behind one wire, chosen by
// the request's secret key: what each provider account answers is its own.
type stripeAccounts struct {
	accounts map[string]*providerLedger
	mu       sync.Mutex
	reads    map[string][]string // secret -> GET paths
}

func newStripeAccounts(t *testing.T, w *world, secrets ...string) *stripeAccounts {
	t.Helper()
	s := &stripeAccounts{accounts: map[string]*providerLedger{}, reads: map[string][]string{}}
	for _, secret := range secrets {
		p := newProviderLedger(t, w)
		p.secret = secret
		s.accounts[secret] = p
	}
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		secret := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		p := s.accounts[secret]
		if p == nil {
			http.Error(out, "fixture rejects this credential", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet {
			s.mu.Lock()
			s.reads[secret] = append(s.reads[secret], r.URL.Path)
			s.mu.Unlock()
		}
		p.serve(out, r)
	}))
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	require.NoError(t, err)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(transport.CloseIdleConnections)
	w.deps.StripeTransport = loopbackWire{target: target, wire: transport}
	return s
}

func (s *stripeAccounts) read(secret, path string) bool { return s.count(secret, path) > 0 }

// count is how often the account was asked for path.
func (s *stripeAccounts) count(secret, path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.reads[secret] {
		if p == path {
			n++
		}
	}
	return n
}

// Owner decision (2026-12-06): Disabled (archived) PSPs stop all reads and
// writes immediately and can be re-enabled with automatic catch-up;
// takes_new_payments=false is the draining control.
func stripePSP(account, secret string, draining bool) billing.PSPConfig {
	return embedded.StripePSP{AccountID: account, Environment: billing.EnvironmentTest, SecretKey: secret,
		WebhookSigningSecret: "whsec_" + account, PublishableKey: "pk_test_" + account, TakesNewPayments: ptr(!draining)}.PSPConfig()
}

// armDestructive arms (or disarms) the world's merchants' destructive
// actions, as `openrails merchant destructive arm` would.
func armDestructive(t *testing.T, a *authorityWorld, on bool) {
	t.Helper()
	armWorldDestructive(t, a.world, on)
}

// armWorldDestructive is armDestructive for w.
func armWorldDestructive(t *testing.T, a *world, on bool) {
	t.Helper()
	setControl(t, a, "destructive_armed", on, declaredMerchants(a)...)
}

// stripeMembership imports a provider-owned Stripe subscription on account
// "old", the merchant's only Stripe PSP; configure changes the world after.
func stripeMembership(t *testing.T, configure ...func(*world)) (*authorityWorld, *stripeAccounts, *billing.Subscription) {
	t.Helper()
	var accounts *stripeAccounts
	a := newAuthorityWorld(t, func(w *world) {
		accounts = newStripeAccounts(t, w, "sk_test_old", "sk_test_new")
		w.posture = "full"
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs = billing.PSPs{"old": stripePSP("acct_old", "sk_test_old", false)}
		setCfgMerchant(&w.cfg, "alpha", m)
		for _, change := range configure {
			change(w)
		}
	})
	old := accounts.accounts["sk_test_old"].core
	old.AddProduct("prod_legacy", "Legacy membership")
	old.AddPrice(stripemock.Price{ID: "price_legacy_monthly", Product: "prod_legacy", Amount: 1000, Interval: "month"})
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "stripe-membership", DisplayName: "Stripe membership", Entitlements: []string{"stripe:member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "stripe-monthly", PSP: "old", PriceID: "price_legacy_monthly"})
	require.NoError(t, err)
	start := a.clock.Now().Truncate(time.Second)
	end := start.AddDate(0, 1, 0)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	stripeCustomer := old.AddCustomer(a.alice.Email, "Draining member", nil)
	remote := old.AddSubscription(stripeCustomer, "pm_draining", "price_legacy_monthly", 1000, start, end)
	sub := importStripeMember(t, a, "old", price.ID, customer, stripeCustomer, "pm_draining", remote)
	require.Equal(t, billing.SubscriptionActive, sub.Status, "Stripe's read settles it")
	return a, accounts, sub
}

// importStripeMember lands customer's Stripe subscription remote, on Stripe
// customer stripeCustomer and card method, under alpha's PSP key and price,
// and settles it as the workers do: the book links the customer and the
// card, and the Verifier's read of Stripe, on the notice the landing sends,
// states its period and the invoice that paid it.
func importStripeMember(t *testing.T, a *authorityWorld, key string, price billing.PriceID, customer billing.CustomerID, stripeCustomer, method, remote string) *billing.Subscription {
	t.Helper()
	landBook(t, a.alpha, billing.DeclaredBilling{AsOf: a.clock.Now(), DefaultPSP: billing.PSPRef{Key: key}, Customers: []billing.DeclaredCustomer{{Customer: customer}},
		PSPCustomers:   []billing.DeclaredPSPCustomer{{SourceID: remote + "-customer", Customer: customer, Rail: "stripe", RemoteCustomerRef: stripeCustomer}},
		PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: remote + "-card", Customer: customer, Rail: "stripe", RailCustomerRef: stripeCustomer, RailMethodRef: method}},
		Subscriptions:  []billing.DeclaredSubscription{{SourceID: remote, Customer: customer, Price: price, Rail: "stripe", RailSubscriptionID: remote}}})
	settleImport(t, a.world)
	verifyLanded(t, a.world)
	sub, err := a.alpha.Subscriptions().Get(t.Context(), onlySubscription(t, a.alpha, customer).ID)
	require.NoError(t, err)
	return sub
}

// drainingStripeMembership is stripeMembership restarted with "old" archived
// (draining) and a different active account "new" that has never heard of it.
func drainingStripeMembership(t *testing.T) (*authorityWorld, *stripeAccounts, *billing.Subscription) {
	t.Helper()
	a, accounts, sub := stripeMembership(t)
	require.NoError(t, a.engine.Close(context.Background()))
	m := cfgMerchant(a.cfg, "alpha")
	m.PSPs = billing.PSPs{"old": stripePSP("acct_old", "sk_test_old", true), "new": stripePSP("acct_new", "sk_test_new", false)}
	setCfgMerchant(&a.cfg, "alpha", m)
	var err error
	a.engine, err = embedded.New(t.Context(), a.cfg, a.deps)
	require.NoError(t, err)
	a.alpha, err = declaredMerchant(a.engine, "alpha")
	require.NoError(t, err)
	return a, accounts, sub
}

func TestVerificationBinding(t *testing.T) {
	t.Run("OR-J15-S06/draining-account-is-read-with-its-own-credentials", func(t *testing.T) {
		a, accounts, sub := drainingStripeMembership(t)
		armDestructive(t, a, true)
		old := accounts.accounts["sk_test_old"].core
		remote := *sub.RailSubscriptionID
		// The archived account keeps billing its member; the active account has
		// never heard of the subscription.
		old.RenewSubscription(remote, true)
		asked := accounts.count("sk_test_old", "/v1/subscriptions/"+remote)
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(49 * time.Hour))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool { return accounts.count("sk_test_old", "/v1/subscriptions/"+remote) > asked }, 20*time.Second, 20*time.Millisecond,
			"the unverified row must be read from the account that owns it")
		holds(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status != billing.SubscriptionCanceled
		}, 2*time.Second, 50*time.Millisecond, "another account's absence is no evidence about this subscription")
		require.False(t, accounts.read("sk_test_new", "/v1/subscriptions/"+remote), "a sibling account is never asked about a subscription it does not own")
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status == billing.SubscriptionActive && current.CurrentPeriodStartsAt.Equal(*sub.CurrentPeriodEndsAt)
		}, 20*time.Second, 20*time.Millisecond, "the owning account's renewal is the evidence the row converges on")
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"stripe:member"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["stripe:member"])
	})
	t.Run("OR-J34-S05/provider-confirmed-cancel-waits-for-the-kill-switch", func(t *testing.T) {
		a, accounts, sub := drainingStripeMembership(t)
		old := accounts.accounts["sk_test_old"].core
		remote := *sub.RailSubscriptionID
		// The owning account really ended the subscription, but the deployment
		// has not enabled destructive convergence.
		old.CancelSubscription(remote)
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(49 * time.Hour))
		// The flag commits while the fleet and its listener are stopped. The
		// next billing pass recovers the durable row even though it missed NOTIFY.
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		mid := a.alpha.MerchantID()
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), mid), func(ctx context.Context, tx pgx.Tx) error {
			_, err := subscriptionlog.WriteIDs(ctx, gen.New(tx), mid.UUID(), []uuid.UUID{sub.ID.UUID()}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]uuid.UUID, error) {
				var id uuid.UUID
				err := tx.QueryRow(ctx, "UPDATE billing.subscriptions SET status='unverified', unverified_reason='awaiting_provider', updated_at=$3,"+
					" row_version=row_version+1 WHERE merchant_id=$1 AND id=$2 RETURNING id", mid.UUID(), sub.ID.UUID(), a.clock.Now()).Scan(&id)
				return []uuid.UUID{id}, err
			})
			return err
		}))
		a.clock.Advance(time.Hour + time.Minute)
		asked := accounts.count("sk_test_old", "/v1/subscriptions/"+remote)
		fleet := quietFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool { return accounts.count("sk_test_old", "/v1/subscriptions/"+remote) > asked }, 20*time.Second, 20*time.Millisecond)
		holds(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status != billing.SubscriptionCanceled
		}, 2*time.Second, 50*time.Millisecond, "the kill switch holds every convergence cancel")
		held, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionStatus("unverified"), held.Status)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"stripe:member"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["stripe:member"], "a held cancel keeps access")
		armDestructive(t, a, true)
		a.clock.Advance(time.Hour + time.Minute)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status == billing.SubscriptionCanceled
		}, 20*time.Second, 50*time.Millisecond, "once enabled, the same subscription converges on targeted retry")
	})
	t.Run("OR-J34-S06/held-webhook-cancel-keeps-access-until-the-switch-allows-it", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t)
		old := accounts.accounts["sk_test_old"].core
		remote := *sub.RailSubscriptionID
		fleet := startFleet(t, a.world)
		old.CancelSubscription(remote)
		body := stripeNotice(t, "evt_held_cancel", "customer.subscription.deleted", old.Subscription(remote))
		status, raw := callback(t, a, "acct_old", body, stripeSignature(body, "whsec_acct_old"))
		require.Equal(t, http.StatusOK, status, raw)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status == billing.SubscriptionStatus("unverified")
		}, 30*time.Second, 50*time.Millisecond, "a cancel the switch holds parks the row for another read")
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"stripe:member"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["stripe:member"], "a held cancel keeps access")
		armDestructive(t, a, true)
		refreshMerchant(t, fleet, a.alpha.MerchantID().UUID())
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status == billing.SubscriptionCanceled
		}, 30*time.Second, 50*time.Millisecond, "once allowed, the held cancel converges without another webhook")
	})
	t.Run("OR-J15-S07/verification-burst-reads-only-flagged-subscriptions", func(t *testing.T) {
		const members = 101 // a bootstrap's burst, more than one NMI batch
		a, accounts := nmiAccountsWorld(t)
		old := accounts.cores["nmi-old-key"]
		old.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly", PSP: "old", PlanID: "weekly", Currency: "USD"})
		require.NoError(t, err)
		require.NoError(t, a.engine.Close(context.Background()))
		m := cfgMerchant(a.cfg, "alpha")
		m.PSPs = billing.PSPs{"old": nmiPSP("old", true), "new": nmiPSP("new", false)}
		setCfgMerchant(&a.cfg, "alpha", m)
		a.engine, err = embedded.New(t.Context(), a.cfg, a.deps)
		require.NoError(t, err)
		a.alpha, err = declaredMerchant(a.engine, "alpha")
		require.NoError(t, err)
		quietFleet(t, a.world)
		old.TruncateRoster(1)
		accounts.cores["nmi-new-key"].TruncateRoster(1)

		// A book on the archived account: every row lands unverified at once,
		// awaiting its read, and the account has since renewed each.
		now := a.clock.Now()
		started, paid := now.Add(-10*24*time.Hour), now.Add(-3*24*time.Hour)
		book := billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "old"}}
		for i := range members {
			customer := billing.CustomerID(uuid.New())
			vault := old.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			schedule := old.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: started, NextBilling: paid.Add(7 * 24 * time.Hour), Order: fmt.Sprintf("lapsed-%d", i)})
			old.AddScheduleSale(schedule, paid)
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
			book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{SourceID: fmt.Sprintf("lapsed-card-%d", i), Customer: customer, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: old.Vault(vault).BillingID})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: fmt.Sprintf("lapsed-%d", i), Customer: customer, Price: price.ID, Rail: "nmi", RailSubscriptionID: schedule})
		}
		imported, err := a.alpha.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
		require.Len(t, imported.Imported, members*2)
		// The archived account still bills each flagged schedule. Its individual
		// records suffice even when the flag arrives in a large import burst.
		for _, i := range []int{0, members - 1} {
			customer := book.Customers[i].Customer
			eventually(t, func() bool {
				subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
				return err == nil && len(subs.Items) == 1 && subs.Items[0].Status == billing.SubscriptionActive && subs.Items[0].CurrentPeriodEndsAt.After(now)
			}, 2*time.Minute, 50*time.Millisecond, "the archived account's flagged renewals are read with its own credentials")
		}
		// Bootstrap verification (>100 rows) pages the owning account's roster
		// and falls back cleanly to per-ID reads on a truncated roster page,
		// while never reading a sibling account's roster.
		require.Equal(t, 0, old.RosterTruncations(), "bootstrap verification attempted the owning account's roster and fell back on truncation")
		require.Equal(t, 1, accounts.cores["nmi-new-key"].RosterTruncations(), "the automatic verifier never reads a sibling account's roster")
	})
	t.Run("OR-J34-S30/switch-turned-off-during-a-pull-holds-the-pulls-retractions", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		customer, key := chargebackLiveAccess(t, a, sub)
		fleet := quietFleet(t, a.world)
		// The import's queued reads, and any pull they queued, finish first:
		// the request the hold catches is this pull's.
		settle(t, fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.psp_catch_up", "openrails.provider_refresh_requested")
		// The operator arms the running deployment, writes full: only the
		// switch then holds this pull's retractions.
		setWritePosture(t, a.world, "full", a.alpha.MerchantID())
		armDestructive(t, a, true)
		// NMI's recurring engine charged the renewal on its day and moved the
		// schedule's next charge on: the pull records it, which changes the
		// book, and converges.
		due := *sub.CurrentPeriodEndsAt
		renewal := p.core.RenewSchedule(*sub.RailSubscriptionID, true)
		require.True(t, renewal.At.Equal(due), "NMI bills the renewal at the period's end, not %s", renewal.At)
		a.clock.advanceTo(due.Add(time.Hour))
		// A pull reads in links, a run each, and each run reads the switch
		// as it starts. The run of the link holding the renewal reads it on,
		// then the operator turns it off while that run reads NMI's
		// transactions through the renewal; an earlier link's read ends
		// before it.
		pulling := func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			jobs, err := fleet.JobList(ctx, river.NewJobListParams().Kinds("openrails.provider_refresh_requested").States(rivertype.JobStateRunning))
			return err == nil && len(jobs.Jobs) > 0
		}
		readsRenewal := func(r *http.Request) bool {
			if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "query.php") {
				return false
			}
			body, err := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			form, perr := url.ParseQuery(string(body))
			if err != nil || perr != nil || form.Get("start_date") == "" || form.Get("action_type") != "" {
				return false
			}
			end := form.Get("end_date")
			return end == "" || end >= due.UTC().Format(nmi.QueryTimeFormat)
		}
		hold := p.core.Hold(func(r *http.Request) bool { return readsRenewal(r) && pulling() }, nmimock.HoldRequest)
		events, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
		defer unsubscribe()
		job, err := fleet.Insert(t.Context(), refreshMerchantJob{MerchantID: a.alpha.MerchantID().UUID()}, &river.InsertOpts{Queue: "provider_refresh"})
		require.NoError(t, err)
		select {
		case <-hold.Arrived():
		case <-time.After(30 * time.Second):
			t.Fatal("the pull never read the renewal")
		}
		armDestructive(t, a, false)
		hold.Release()
		deadline := time.After(3 * time.Minute)
		for done := false; !done; {
			select {
			case event := <-events:
				done = event != nil && event.Job.ID == job.Job.ID
			case <-deadline:
				t.Fatal("provider refresh did not finish")
			}
		}
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{key}})
		require.NoError(t, err)
		require.True(t, access.Entitlements[key], "a switch turned off before the pull's convergence holds its retractions")
		drift := incidentsOf(t, a.alpha, incidents.AccessUnjustified, converge.KindGrantEffect.Subject, "")
		require.Len(t, drift, 1, "the pull's convergence saw the drift")
		require.False(t, drift[0].NeedsPerson, "OpenRails repairs it once the switch allows")
	})
}

// chargebackLiveAccess is drift for convergence to retract: another
// customer's membership on sub's terms, canceled by a chargeback, whose window
// was left live.
func chargebackLiveAccess(t *testing.T, a *authorityWorld, sub *billing.Subscription) (billing.CustomerID, string) {
	t.Helper()
	const key = "nmi:member"
	customer := billing.CustomerID(uuid.New())
	now := a.clock.Now().UTC().Truncate(time.Microsecond)
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	// Drift no writer makes: rows written as found.
	require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)", a.alpha.MerchantID().UUID(), customer.UUID()); err != nil {
			return err
		}
		var id, product uuid.UUID
		if err := tx.QueryRow(ctx, "INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, card_subscription, rail_subscription_id, psp_id,"+
			" started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, cancel_type, created_at, updated_at)"+
			" SELECT merchant_id, $3, product_id, price_id, 'canceled', rail, collection_policy, card_subscription, 'chargeback-drift', psp_id, $4, $4, $5, $4, $4, 'chargeback', $4, $4"+
			" FROM billing.subscriptions WHERE merchant_id = $1 AND id = $2 RETURNING id, product_id",
			a.alpha.MerchantID().UUID(), sub.ID.UUID(), customer.UUID(), now.Add(-time.Hour), now.Add(30*24*time.Hour)).Scan(&id, &product); err != nil {
			return err
		}
		end := now.Add(30 * 24 * time.Hour)
		_, err := tx.Exec(ctx, "INSERT INTO billing.product_access (merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at, granted_ends_at, provisional)"+
			" VALUES ($1, $2, $3, 'subscription', $4, $5, $6, $6, false)", a.alpha.MerchantID().UUID(), customer.UUID(), product, id.String(), now.Add(-time.Hour), end)
		return err
	}))
	access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{key}})
	require.NoError(t, err)
	require.True(t, access.Entitlements[key])
	return customer, key
}

// nmiAccounts is two independent NMI gateways behind one wire, chosen by the
// request's security key.
type nmiAccounts struct {
	cores map[string]*nmimock.Mock
}

// Owner decision (2026-12-06): Disabled (archived) PSPs stop all reads and
// writes immediately and can be re-enabled with automatic catch-up;
// takes_new_payments=false is the draining control.
func nmiPSP(name string, draining bool) billing.PSPConfig {
	return embedded.NMIPSP{GatewayID: name + "-gateway", Environment: billing.EnvironmentTest, SecurityKey: "nmi-" + name + "-key",
		WebhookSigningSecret: "nmi-" + name + "-webhook", TokenizationKey: "nmi-" + name + "-collect", TakesNewPayments: ptr(!draining)}.PSPConfig()
}

// nmiAccountsWorld boots with only account "old" declared.
func nmiAccountsWorld(t *testing.T) (*authorityWorld, *nmiAccounts) {
	t.Helper()
	accounts := &nmiAccounts{cores: map[string]*nmimock.Mock{}}
	a := newAuthorityWorld(t, func(w *world) {
		w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC))
		for _, key := range []string{"nmi-old-key", "nmi-new-key"} {
			accounts.cores[key] = nmimock.NewUnstarted(nmimock.Options{Clock: w.clock.Now})
		}
		server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(out, err.Error(), http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			key := r.Header.Get("Authorization")
			if key == "" {
				form, _ := url.ParseQuery(string(body))
				key = form.Get("security_key")
			}
			if key == "" {
				key = r.URL.Query().Get("security_key")
			}
			core := accounts.cores[key]
			if core == nil {
				http.Error(out, "fixture rejects this credential", http.StatusUnauthorized)
				return
			}
			core.ServeHTTP(out, r)
		}))
		t.Cleanup(server.Close)
		target, err := url.Parse(server.URL)
		require.NoError(t, err)
		wire := http.DefaultTransport.(*http.Transport).Clone()
		t.Cleanup(wire.CloseIdleConnections)
		w.deps.NMITransport = loopbackWire{target: target, wire: wire}
		w.posture = "full"
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs = billing.PSPs{"old": nmiPSP("old", false)}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	return a, accounts
}
