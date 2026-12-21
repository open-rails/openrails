//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/subscriptionlog"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type nmiJournal struct {
	core   *nmimock.Mock
	pool   *pgxpool.Pool
	schema string
	mu     sync.Mutex
	errors []error
}

// NMI's external account and its economic journal stay independent from the
// application's merchant schema and worker lifecycle. Reads report real
// provider transactions; they never synthesize an OpenRails renewal result.
func newNMIWorld(t *testing.T, configure ...func(*world)) (*authorityWorld, *nmiJournal) {
	t.Helper()
	return newNMIWorldWithAuth(t, nil, configure...)
}

// newNMIWorldWithAuth is newNMIWorld with configureAuth changing the host's
// AuthKit.
func newNMIWorldWithAuth(t *testing.T, configureAuth func(*authkit.Config), configure ...func(*world)) (*authorityWorld, *nmiJournal) {
	t.Helper()
	var p *nmiJournal
	a := newAuthorityWorldWithAuth(t, configureAuth, func(w *world) {
		// NMI schedules carry a calendar date, so start this weekly contract
		// at UTC midnight and keep its literal seven-day period unambiguous.
		w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC))
		p = &nmiJournal{core: nmimock.NewUnstarted(nmimock.Options{Clock: w.clock.Now}), pool: w.pool, schema: "nmi_" + strings.ReplaceAll(uuid.NewString(), "-", "")}
		_, err := p.pool.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{p.schema}.Sanitize()+"; CREATE TABLE "+pgx.Identifier{p.schema, "transactions"}.Sanitize()+" (id text PRIMARY KEY, cents bigint NOT NULL, refunded bigint NOT NULL, voided boolean NOT NULL DEFAULT false)")
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := p.pool.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{p.schema}.Sanitize()+" CASCADE")
			require.NoError(t, err)
		})
		server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, request *http.Request) {
			response := httptest.NewRecorder()
			p.core.ServeHTTP(response, request)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := p.persist(ctx)
			cancel()
			if err != nil {
				p.mu.Lock()
				p.errors = append(p.errors, err)
				p.mu.Unlock()
				http.Error(out, "provider journal failed", 503)
				return
			}
			for key, values := range response.Header() {
				out.Header()[key] = values
			}
			out.WriteHeader(response.Code)
			_, _ = out.Write(response.Body.Bytes())
		}))
		t.Cleanup(server.Close)
		t.Cleanup(func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			require.Empty(t, p.errors)
			require.Empty(t, p.core.Unexpected(), "every external provider request must be explicitly modeled")
		})
		target, err := url.Parse(server.URL)
		require.NoError(t, err)
		wire := http.DefaultTransport.(*http.Transport).Clone()
		t.Cleanup(wire.CloseIdleConnections)
		w.deps.NMITransport = loopbackWire{target: target, wire: wire}
		w.posture = "full"
		merchant := cfgMerchant(w.cfg, "alpha")
		merchant.PSPs = billing.PSPs{"nmi": billing.NMIPSP{GatewayID: "critical-gateway", Environment: billing.EnvironmentTest, SecurityKey: "critical-nmi-key", WebhookSigningSecret: "critical-nmi-webhook", TokenizationKey: "critical-collect-key"}.PSPConfig()}
		setCfgMerchant(&w.cfg, "alpha", merchant)
		for _, change := range configure {
			change(w)
		}
	})
	return a, p
}

func (p *nmiJournal) persist(ctx context.Context) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	table := pgx.Identifier{p.schema, "transactions"}.Sanitize()
	for _, entry := range p.core.Ledger("") {
		if _, err = tx.Exec(ctx, "INSERT INTO "+table+" (id,cents,refunded) VALUES($1,$2,$3) ON CONFLICT(id) DO UPDATE SET refunded=EXCLUDED.refunded", entry.TransactionID, entry.Cents, entry.RefundedCents); err != nil {
			return err
		}
	}
	for _, sale := range p.core.Sales() {
		if sale.Voided {
			if _, err = tx.Exec(ctx, "UPDATE "+table+" SET voided=true WHERE id=$1", sale.TransactionID); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

// charges are the Payment API requests that may charge: a schedule pause or
// resume, which a decline awaiting a new card queues at any time, charges
// nothing.
func (p *nmiJournal) charges() []nmimock.Call {
	return p.core.CallsTo(http.MethodPost, "transact.php", func(v url.Values) bool { return v.Get("recurring") != "update_subscription" })
}

func (p *nmiJournal) money(t *testing.T, transactions int, net int64) {
	t.Helper()
	var count int
	var amount int64
	err := p.pool.QueryRow(t.Context(), "SELECT count(*),COALESCE(sum(CASE WHEN voided THEN 0 ELSE cents-refunded END),0) FROM "+pgx.Identifier{p.schema, "transactions"}.Sanitize()).Scan(&count, &amount)
	require.NoError(t, err)
	require.Equal(t, transactions, count)
	require.Equal(t, net, amount)
}

func nmiMembership(t *testing.T, configure ...func(*nmimock.Schedule)) (*authorityWorld, *nmiJournal, *billing.Subscription) {
	t.Helper()
	return nmiMembershipWithAccess(t, catalog.Field[int]{}, configure...)
}

// nmiMembershipWithAccess is nmiMembership on a price with this access
// duration; unset keeps the provider's default.
func nmiMembershipWithAccess(t *testing.T, access catalog.Field[int], configure ...func(*nmimock.Schedule)) (*authorityWorld, *nmiJournal, *billing.Subscription) {
	t.Helper()
	a, p := newNMIWorld(t)
	return a, p, nmiMembershipOn(t, a, p, access, configure...)
}

// nmiMembershipOn imports alice's weekly NMI membership into a world.
func nmiMembershipOn(t *testing.T, a *authorityWorld, p *nmiJournal, access catalog.Field[int], configure ...func(*nmimock.Schedule)) *billing.Subscription {
	t.Helper()
	return nmiMembershipDeclared(t, a, p, access, nil, configure...)
}

// nmiMembershipDeclared is nmiMembershipOn with declare changing the book
// before its import.
func nmiMembershipDeclared(t *testing.T, a *authorityWorld, p *nmiJournal, access catalog.Field[int], declare func(*billing.DeclaredBilling), configure ...func(*nmimock.Schedule)) *billing.Subscription {
	t.Helper()
	sub, initial := importNMISchedule(t, a, p, access, declare, configure...)
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
	require.NoError(t, err)
	require.Len(t, payments.Items, 1)
	require.Equal(t, decUSD(10_000_000), payments.Items[0].Amount)
	require.Equal(t, initial, payments.Items[0].TransactionID)
	p.money(t, 1, 1000)
	return sub
}

// importNMISchedule imports alice's weekly NMI schedule, paid once, and
// settles it as the workers do: the book names the member, her card and
// the schedule, and NMI's read states its start, period, terms and charge.
// It returns the subscription and its initial sale's transaction id.
func importNMISchedule(t *testing.T, a *authorityWorld, p *nmiJournal, access catalog.Field[int], declare func(*billing.DeclaredBilling), configure ...func(*nmimock.Schedule)) (*billing.Subscription, string) {
	t.Helper()
	p.core.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly", PSP: "nmi", PlanID: "weekly", Currency: "USD", AccessDurationHours: access})
	require.NoError(t, err)
	// NMI-owned prices are retained legacy schedules, not new checkout
	// products: the schedule and its receipt exist at NMI before the import.
	// NMI states its next charge as a calendar date: the period ends at that
	// day's start.
	started, due := a.clock.Now(), a.clock.Now().Add(7*24*time.Hour).UTC().Truncate(24*time.Hour)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	book := billing.DeclaredBilling{AsOf: started, DefaultPSP: billing.PSPRef{Key: "nmi"}}
	scheduleID, initial := nmiMember(t, p, &book, price.ID, customer, "known-nmi-membership", configure...)
	if declare != nil {
		declare(&book)
	}
	imported, err := a.alpha.Merchant().Import(t.Context(), book)
	require.NoError(t, err)
	require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
	require.Contains(t, imported.Imported, "known-nmi-membership")
	settleImport(t, a.world)
	subscriptions, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
	require.NoError(t, err)
	i := slices.IndexFunc(subscriptions.Items, func(s billing.Subscription) bool {
		return s.RailSubscriptionID != nil && *s.RailSubscriptionID == scheduleID
	})
	require.GreaterOrEqual(t, i, 0, "the declared schedule is the customer's")
	sub, err := a.alpha.Subscriptions().Get(t.Context(), subscriptions.Items[i].ID)
	require.NoError(t, err)
	require.Equal(t, billing.SubscriptionActive, sub.Status, "NMI's read settles the schedule")
	require.NotNil(t, sub.MandateID, "NMI's read records the schedule's recurring agreement: its signup sale stored the card")
	require.Equal(t, billing.CollectionPolicyNMISchedule, sub.CollectionPolicy)
	require.NotNil(t, sub.RailSubscriptionID)
	require.Equal(t, scheduleID, *sub.RailSubscriptionID)
	require.NotNil(t, sub.CurrentPeriodStartsAt)
	require.NotNil(t, sub.CurrentPeriodEndsAt)
	sameInstant(t, started, *sub.CurrentPeriodStartsAt)
	sameInstant(t, due, *sub.CurrentPeriodEndsAt)
	return sub, initial
}

// nmiMember seeds a weekly NMI schedule on a card of its own for customer,
// first charged at the book's as_of, and adds what NMI cannot state to the
// book: the customer, a reference to the card and the schedule's price. It
// returns the schedule and its first sale.
func nmiMember(t *testing.T, p *nmiJournal, book *billing.DeclaredBilling, price billing.PriceID, customer billing.CustomerID, source string, configure ...func(*nmimock.Schedule)) (string, string) {
	t.Helper()
	started := book.AsOf
	vaultID := p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	vault := p.core.Vault(vaultID)
	schedule := nmimock.Schedule{Vault: vaultID, Plan: "weekly", Amount: "10.00", Days: 7, Created: started, NextBilling: started.Add(7 * 24 * time.Hour), Order: source}
	for _, change := range configure {
		change(&schedule)
	}
	id := p.core.AddSchedule(schedule)
	initial := p.core.AddScheduleSale(id, started)
	require.NoError(t, p.persist(t.Context()))
	book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
	book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{SourceID: source + "-card", Customer: customer, Rail: "nmi", RailCustomerRef: vaultID, RailMethodRef: vault.BillingID})
	book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: source, Customer: customer, Price: price, Rail: "nmi", RailSubscriptionID: id})
	return id, initial.TransactionID
}

// settleImport runs what alpha's book left its workers, with no fleet: each
// PSP's queued reads (its verifications too, the listener's work on the
// book's notifications), each stale PSP's catch-up, which ends the episode
// the book opened once its reads are done, then a provider refresh, which
// accepts each live schedule's terms from its provider's record, run again
// as River runs a job that snoozes until it has read through now (a long
// cycle's period reads back many windows). The verifications a refresh makes
// due are read as their PSP's job reads them.
func settleImport(t *testing.T, w *world) {
	t.Helper()
	rt := internalengine.Graph(w.engine).Runtime
	verifier := worldVerifier(w)
	mid := w.alpha.MerchantID()
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), w.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	for _, psp := range psps.Items {
		// Read until its queue drains (a roster gap it lands is read next);
		// then Phase 2a hot-window history settles any Phase 1 deferred rows
		// and CatchUp ends any remaining stale episode.
		wait := drainReads(t, verifier, mid, psp.ID.UUID())
		preparatoryPending := false
		if wait != nil && psp.Armed {
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
				_, err := rt.DB.Gen(ctx).NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: psp.ID.UUID()})
				if err == nil {
					preparatoryPending = true
					return nil
				}
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				return err
			}))
		}
		hasDeferred := false
		if !preparatoryPending && psp.Armed {
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
				var err error
				hasDeferred, err = rt.DB.Gen(ctx).HasHotWindowUnsettledSubscriptions(ctx, gen.HasHotWindowUnsettledSubscriptionsParams{
					MerchantID: mid.UUID(), PspID: psp.ID.UUID(),
				})
				return err
			}))
		}
		// A disarmed PSP (or one whose preparatory reads failed) runs no catch-up.
		if psp.Armed && (wait == nil || !preparatoryPending) {
			if hasDeferred {
				_, err := verifier.ReadHistory(t.Context(), mid, psp.ID.UUID())
				require.NoError(t, err)
			}
			require.NoError(t, verifier.CatchUp(t.Context(), mid, psp.ID.UUID()))
		}
	}
	require.NoError(t, verifier.Pass(t.Context(), mid))
	for _, psp := range psps.Items {
		drainReads(t, verifier, mid, psp.ID.UUID())
	}
	psps, err = invoke[*billing.ListPage[billing.PSP]](t.Context(), w.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	for _, psp := range psps.Items {
		if !psp.Freshness.Current {
			require.NoError(t, verifier.CatchUp(t.Context(), mid, psp.ID.UUID()))
		}
	}
	refresh := &riverjobs.ProviderRefreshWorker{Rails: rt.Rails, DB: rt.DB, Config: rt.Config, Clock: w.clock, Merchants: rt.Merchants, DeferDelete: rt.DeferredDeletes, Contacts: rt.Contacts,
		Verifier: verifier, Log: slog.Default()}
	job := &river.Job[riverjobs.ProviderRefreshRequestArgs]{JobRow: &rivertype.JobRow{}, Args: riverjobs.ProviderRefreshRequestArgs{MerchantID: mid.UUID()}}
	for range 60 {
		err := refresh.Work(t.Context(), job)
		var snooze *rivertype.JobSnoozeError
		if !errors.As(err, &snooze) {
			require.NoError(t, err)
			for _, psp := range psps.Items {
				drainReads(t, verifier, mid, psp.ID.UUID())
			}
			return
		}
	}
	t.Fatal("the provider refresh still snoozes after 60 runs")
}

// drainReads runs the PSP's reads as its job does until none is due now, and
// answers its last wait: nil when no row waits.
func drainReads(t *testing.T, v *reconcile.Verifier, mid billing.MerchantID, psp uuid.UUID) *time.Duration {
	t.Helper()
	for range 10 {
		wait, err := v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		if wait == nil || *wait > 0 {
			return wait
		}
	}
	t.Fatal("the PSP's reads still have rows due after 10 runs")
	return nil
}

// worldVerifier is the Verifier as the runtime's workers build it.
func worldVerifier(w *world) *reconcile.Verifier {
	rt := internalengine.Graph(w.engine).Runtime
	return &reconcile.Verifier{DB: rt.DB, Clock: w.clock, DeferDelete: rt.DeferredDeletes, Log: slog.Default(),
		Builder: reconcile.MerchantFetcherBuilder{Rails: rt.Rails, Config: rt.Config, Merchants: rt.Merchants, DB: rt.DB, Log: slog.Default()}}
}

// verifyLanded reads and decides alpha's unverified subscriptions as the
// Verifier does on the notice each one sends when it lands unverified: no
// fleet listens in a world that has not started one, and a refresh of a
// disarmed merchant verifies nothing.
func verifyLanded(t *testing.T, w *world) {
	t.Helper()
	mid := w.alpha.MerchantID()
	require.NoError(t, internalengine.Graph(w.engine).Runtime.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
		return worldVerifier(w).Pass(ctx, mid)
	}))
}

func nmiRenewalReadback(t *testing.T, a *authorityWorld, p *nmiJournal, sub *billing.Subscription) {
	t.Helper()
	eventually(t, func() bool {
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		return err == nil && current.CurrentPeriodEndsAt.Equal(sub.CurrentPeriodEndsAt.Add(7*24*time.Hour))
	}, 20*time.Second, 20*time.Millisecond)
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
	require.NoError(t, err)
	require.Len(t, payments.Items, 2)
	for _, payment := range payments.Items {
		require.Equal(t, decUSD(10_000_000), payment.Amount)
		require.Equal(t, billing.PaymentSucceeded, payment.Status)
	}
	access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:member"}})
	require.NoError(t, err)
	require.True(t, access.Entitlements["nmi:member"])
	events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled"}, Limit: 100})
	require.NoError(t, err)
	require.Len(t, events.Data, 2, "imported initial receipt and exactly one renewed receipt")
	p.money(t, 2, 2000)
}

// renewalMiss is why the subscription's one renewal was missed, empty while
// it is not.
func renewalMiss(t *testing.T, a *authorityWorld, id billing.SubscriptionID) string {
	t.Helper()
	cycles, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: id})
	require.NoError(t, err)
	if len(cycles.Items) != 1 {
		return ""
	}
	return cycles.Items[0].MissReason
}

// verificationRead is how often the verifier read the unverified
// subscription and its last read's error; zero and empty while none.
func verificationRead(t *testing.T, a *authorityWorld, id billing.SubscriptionID) (int, string) {
	t.Helper()
	var reads int
	var failed *string
	err := a.pool.QueryRow(t.Context(), "SELECT attempts, last_error FROM "+pgx.Identifier{a.schema, "psp_reads"}.Sanitize()+" WHERE subscription_id = $1 AND 'unverified' = ANY(reasons)", id.UUID()).Scan(&reads, &failed)
	if err == pgx.ErrNoRows {
		return 0, ""
	}
	require.NoError(t, err)
	if failed == nil {
		return reads, ""
	}
	return reads, *failed
}

func TestNMIRecovery(t *testing.T) {
	t.Run("OR-J12-S75/a-default-change-nmi-refuses-keeps-the-schedule-on-its-card", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, nil)
		require.NotNil(t, sub.PaymentMethodID)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		save := func(last4 string) billing.PaymentMethod {
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID,
				Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4, Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var method billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &method))
			return method
		}
		cardB := save("1881")
		setDefaultCard(t, a, a.aliceToken, cardB.ID)
		// The imported schedule owns its card; selecting the default moves it to B.
		status, raw := a.request(t, http.MethodPut, "/v1/me/subscriptions/"+sub.ID.String()+"/payment-method", a.aliceToken, billing.SetSubscriptionPaymentMethodParams{})
		require.Equal(t, http.StatusOK, status, string(raw))
		vaults := p.core.Vaults()
		bVault := slices.IndexFunc(vaults, func(v nmimock.Vault) bool { return v.Card.Last4 == "1881" })
		require.GreaterOrEqual(t, bVault, 0)
		vaultB := vaults[bVault].ID
		require.Equal(t, vaultB, p.core.Schedule(*sub.RailSubscriptionID).Vault)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.PaymentMethodID)

		cardC := save("1111")
		p.core.FailScheduleUpdates(1)
		status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: cardC.ID})
		require.Equal(t, http.StatusBadGateway, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_method_update_failed"`)
		require.Contains(t, string(raw), `"message":"Your default card was changed, but your subscription stays on its current card: the payment provider refused to move it."`)
		require.Equal(t, vaultB, p.core.Schedule(*sub.RailSubscriptionID).Vault)
		current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, &cardB.ID, current.PaymentMethodID)
		status, raw = a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var methods billing.ListPage[billing.PaymentMethod]
		require.NoError(t, json.Unmarshal(raw, &methods))
		b := slices.IndexFunc(methods.Items, func(m billing.PaymentMethod) bool { return m.ID == cardB.ID })
		c := slices.IndexFunc(methods.Items, func(m billing.PaymentMethod) bool { return m.ID == cardC.ID })
		require.GreaterOrEqual(t, b, 0)
		require.GreaterOrEqual(t, c, 0)
		require.Len(t, methods.Items[b].Subscriptions, 1)
		require.Equal(t, sub.ID, methods.Items[b].Subscriptions[0].ID)
		require.False(t, methods.Items[b].Default)
		require.True(t, methods.Items[c].Default)
		require.Empty(t, methods.Items[c].Subscriptions)
		recurring := slices.IndexFunc(methods.Items[b].Mandates, func(m billing.Mandate) bool { return m.Kind == billing.MandateRecurring })
		require.GreaterOrEqual(t, recurring, 0)
		require.Equal(t, &sub.ID, methods.Items[b].Mandates[recurring].SubscriptionID)
		require.Equal(t, billing.MandateActive, methods.Items[b].Mandates[recurring].Status)

		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+cardB.ID.String(), a.aliceToken, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))
		status, raw = a.request(t, http.MethodDelete, "/v1/customers/"+sub.CustomerID.String()+"/payment-methods/"+cardB.ID.String(), a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.NotNil(t, p.core.Vault(vaultB))
		updates := func() int {
			return len(p.core.CallsTo(http.MethodPost, "transact.php", func(v url.Values) bool { return v.Get("recurring") == "update_subscription" }))
		}
		before := updates()
		setDefaultCard(t, a, a.aliceToken, cardC.ID)
		require.Equal(t, before, updates(), "the subscription keeps its own card on a repeated default change")
	})
	t.Run("OR-J12-S79/a-default-change-nmi-never-received-is-retried-not-pinned", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, nil)
		require.NotNil(t, sub.PaymentMethodID)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		save := func(last4 string) billing.PaymentMethod {
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID,
				Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4, Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var method billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &method))
			return method
		}
		cardB := save("1881")
		setDefaultCard(t, a, a.aliceToken, cardB.ID)
		// The imported schedule owns its card; selecting the default moves it to B.
		status, raw := a.request(t, http.MethodPut, "/v1/me/subscriptions/"+sub.ID.String()+"/payment-method", a.aliceToken, billing.SetSubscriptionPaymentMethodParams{})
		require.Equal(t, http.StatusOK, status, string(raw))
		vaults := p.core.Vaults()
		bVault := slices.IndexFunc(vaults, func(v nmimock.Vault) bool { return v.Card.Last4 == "1881" })
		require.GreaterOrEqual(t, bVault, 0)
		vaultB := vaults[bVault].ID
		require.Equal(t, vaultB, p.core.Schedule(*sub.RailSubscriptionID).Vault)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.PaymentMethodID)

		cardC := save("1111")
		p.core.TooManyRequests(func(r *http.Request) bool {
			return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "transact.php") && r.FormValue("recurring") == "update_subscription"
		}, 1, 0)
		status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: cardC.ID})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NotContains(t, string(raw), `"code":"payment_method_update_failed"`)
		require.Equal(t, vaultB, p.core.Schedule(*sub.RailSubscriptionID).Vault)
		current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.PaymentMethodID)
		var intentStatus, reason string
		err = a.pool.QueryRow(t.Context(), "SELECT status, last_failure_reason FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE subscription_id = $1 AND intent_type = 'nmi_payment_source_update' AND payload->>'new_payment_method_id' = $2", sub.ID.UUID(), cardC.ID.UUID().String()).Scan(&intentStatus, &reason)
		require.NoError(t, err)
		require.Equal(t, "failed_retryable", intentStatus)
		require.Contains(t, reason, "payment-source update: nmi: financial request was not dispatched")
		require.Equal(t, 1, strings.Count(reason, "not dispatched"))
	})
	t.Run("OR-J12-S80/a-default-change-whose-schedule-is-gone-reports-the-failure-without-pinning", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, nil)
		require.NotNil(t, sub.PaymentMethodID)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		save := func(last4 string) billing.PaymentMethod {
			status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID,
				Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4, Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
			require.Equal(t, http.StatusCreated, status, string(raw))
			var method billing.PaymentMethod
			require.NoError(t, json.Unmarshal(raw, &method))
			return method
		}
		cardB := save("1881")
		setDefaultCard(t, a, a.aliceToken, cardB.ID)
		// The imported schedule owns its card; selecting the default moves it to B.
		status, raw := a.request(t, http.MethodPut, "/v1/me/subscriptions/"+sub.ID.String()+"/payment-method", a.aliceToken, billing.SetSubscriptionPaymentMethodParams{})
		require.Equal(t, http.StatusOK, status, string(raw))
		vaults := p.core.Vaults()
		bVault := slices.IndexFunc(vaults, func(v nmimock.Vault) bool { return v.Card.Last4 == "1881" })
		require.GreaterOrEqual(t, bVault, 0)
		vaultB := vaults[bVault].ID
		require.Equal(t, vaultB, p.core.Schedule(*sub.RailSubscriptionID).Vault)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.PaymentMethodID)

		cardC := save("1111")
		p.core.DeleteSchedule(*sub.RailSubscriptionID)
		status, raw = a.request(t, http.MethodPut, "/v1/me/default-payment-method", a.aliceToken, billing.SetDefaultPaymentMethodParams{PaymentMethodID: cardC.ID})
		require.Equal(t, http.StatusBadGateway, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_method_update_failed"`)
		require.Contains(t, string(raw), `"message":"Your default card was changed, but your subscription could not be moved to it."`)
		current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.PaymentMethodID)
		var intentStatus, reason string
		var evidence map[string]any
		err = a.pool.QueryRow(t.Context(), "SELECT status, last_failure_reason, result_evidence FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE subscription_id = $1 AND intent_type = 'nmi_payment_source_update' AND payload->>'new_payment_method_id' = $2", sub.ID.UUID(), cardC.ID.UUID().String()).Scan(&intentStatus, &reason, &evidence)
		require.NoError(t, err)
		require.Equal(t, "failed_terminal", intentStatus)
		require.Contains(t, reason, "gone at provider")
		require.NotEqual(t, "provider_refused", evidence["code"])
	})
	t.Run("OR-J15-S01/missing-callback-is-repaired-from-provider-query", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		due := *sub.CurrentPeriodEndsAt
		p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(due.Add(25 * time.Hour))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		nmiRenewalReadback(t, a, p, sub)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		nmiRenewalReadback(t, a, p, sub)
		// The renewal's attempt carries the card the provider's report names,
		// recorded with it: no later pass fills it.
		attempts, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.NotEmpty(t, attempts.Items)
		for _, attempt := range attempts.Items {
			require.Equal(t, "411111", attempt.CardBIN)
			require.NotNil(t, attempt.Card)
			require.Equal(t, "visa", *attempt.Card.Brand)
			require.Equal(t, "4242", *attempt.Card.Last4)
		}
	})
	t.Run("OR-J15-S02", func(t *testing.T) {
		for _, profile := range []string{"unavailable-query", "lagging-index"} {
			t.Run(profile, func(t *testing.T) {
				a, p, sub := nmiMembership(t)
				due := *sub.CurrentPeriodEndsAt
				sale := p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
				require.NoError(t, p.persist(t.Context()))
				if profile == "unavailable-query" {
					p.core.QueryUnavailable(true)
				} else {
					p.core.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Hidden = true })
				}
				a.clock.advanceTo(due.Add(25 * time.Hour))
				// Only the billing pass runs: a provider pull on start would record
				// the revealed charge itself.
				fleet := quietFleet(t, a.world)
				if profile == "unavailable-query" {
					nmiStale(t, a, fleet)
				}
				runRegistered(t, fleet, "openrails.billing_pass", 2)
				wantSync := "unconfirmed"
				if profile == "unavailable-query" {
					// The stale PSP's renewal keeps its last known state.
					wantSync = "verified"
				} else {
					eventually(t, func() bool { return renewalMiss(t, a, sub.ID) == "provider_stalled" }, 20*time.Second, 20*time.Millisecond,
						"the read found nothing: the cycle is missed, not collected")
				}
				p.money(t, 2, 2000)
				current := subscriptionSyncState(t, a, sub.ID, wantSync)
				require.Equal(t, billing.SubscriptionActive, current.Status)
				sameInstant(t, due, *current.CurrentPeriodEndsAt)
				require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"), "unverified keeps access")
				p.core.QueryUnavailable(false)
				p.core.Reveal()
				p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
				if profile == "unavailable-query" {
					// NMI answers again: the gap is read, and the charge in it.
					nmiCaughtUp(t, a, fleet)
				} else {
					// NMI's notice of the moved schedule is what reads the charge again.
					nmiScheduleNotice(t, a, "evt_lagging_index", *sub.RailSubscriptionID)
				}
				nmiRenewalReadback(t, a, p, sub)
			})
		}
	})
	t.Run("OR-J15-S03/provider-skipped-cycle-is-collected-after-authoritative-absence", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		due := *sub.CurrentPeriodEndsAt
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		a.clock.advanceTo(due.Add(25 * time.Hour))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		// The verifier read the unverified renewal: NMI holds nothing and moved
		// on, so OpenRails collects the period, with the miss's commit.
		eventually(t, func() bool { return renewalMiss(t, a, sub.ID) == "provider_skipped" }, 20*time.Second, 20*time.Millisecond)
		collecting, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionPastDue, collecting.Status)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		nmiRenewalReadback(t, a, p, sub)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		nmiRenewalReadback(t, a, p, sub)
	})
	t.Run("OR-J15-S04", func(t *testing.T) {
		for _, profile := range []string{"provider_reversed", "provider_unrecorded"} {
			t.Run(profile, func(t *testing.T) {
				a, p, sub := nmiMembership(t)
				// The import's history is read before the cycle comes due, as
				// it is once a book lands, and no daily read runs: what NMI
				// holds of the cycle is the verifier's to read.
				fleet := quietFleet(t, a.world)
				settle(t, fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.psp_catch_up")
				due := *sub.CurrentPeriodEndsAt
				net := int64(2000)
				if profile == "provider_reversed" {
					sale := p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
					require.NoError(t, p.persist(t.Context()))
					p.core.Void(sale.TransactionID)
					net = 1000
				} else {
					schedule := p.core.Schedule(*sub.RailSubscriptionID)
					p.core.NameSchedules()
					p.core.AddSale(nmimock.Sale{Vault: schedule.Vault, ScheduleID: "unrecorded-schedule", OrderID: "external-unrecorded-payment", Amount: "10.00", At: due.Add(time.Hour)})
				}
				require.NoError(t, p.persist(t.Context()))
				p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
				a.clock.advanceTo(due.Add(25 * time.Hour))
				runRegistered(t, fleet, "openrails.billing_pass", 2)
				eventually(t, func() bool { return renewalMiss(t, a, sub.ID) == profile }, 20*time.Second, 20*time.Millisecond)
				runRegistered(t, fleet, "openrails.billing_pass", 2)
				p.money(t, 2, net)
				// A day on, the renewal is unconfirmed with access kept, and stays so.
				current := subscriptionSyncState(t, a, sub.ID, "unconfirmed")
				require.Equal(t, billing.SubscriptionActive, current.Status)
				sameInstant(t, due, *current.CurrentPeriodEndsAt)
				require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"))
				cycles, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: sub.ID})
				require.NoError(t, err)
				require.Len(t, cycles.Items, 1)
				require.Equal(t, profile, cycles.Items[0].MissReason)
			})
		}
	})
	t.Run("OR-J15-S123/an-off-schedule-sale-is-attributed-by-either-reader-first", func(t *testing.T) {
		for _, first := range []string{"verification", "transactions"} {
			t.Run(first+"-first", func(t *testing.T) {
				a, p, sub := nmiMembership(t)
				fleet := quietFleet(t, a.world)
				settle(t, fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.psp_catch_up")
				due := *sub.CurrentPeriodEndsAt
				schedule := p.core.Schedule(*sub.RailSubscriptionID)
				sale := p.core.AddSale(nmimock.Sale{Vault: schedule.Vault, OrderID: "external-renewal", Amount: "10.00", At: due.Add(time.Hour)})
				p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
				require.NoError(t, p.persist(t.Context()))
				a.clock.advanceTo(due.Add(25 * time.Hour))

				read := func(path string) {
					t.Helper()
					switch path {
					case "verification":
						runRegistered(t, fleet, "openrails.billing_pass", 2)
					case "transactions":
						runRegistered(t, fleet, "openrails.psp_transactions", 1)
					}
				}
				attributed := func() bool {
					payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
					if err != nil {
						return false
					}
					var matched int
					for _, payment := range payments.Items {
						if payment.TransactionID == sale.TransactionID && payment.Status == billing.PaymentSucceeded {
							matched++
						}
					}
					return matched == 1
				}
				read(first)
				eventually(t, attributed, 20*time.Second, 20*time.Millisecond, "the first reader records the sole subscription's renewal")
				if first == "verification" {
					read("transactions")
				} else {
					read("verification")
				}
				require.True(t, attributed(), "the second reader records no duplicate")
				p.money(t, 2, 2000)
			})
		}
	})
	t.Run("OR-J15-S76/a-schedule-nmi-no-longer-holds-ends-and-its-cycle-is-missed-as-gone", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		armDestructive(t, a, true)
		due := *sub.CurrentPeriodEndsAt
		p.core.DeleteSchedule(*sub.RailSubscriptionID)
		a.clock.advanceTo(due.Add(25 * time.Hour))
		fleet := quietFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, a, sub.ID, "ended")
		eventually(t, func() bool { return renewalMiss(t, a, sub.ID) == "schedule_gone" }, 20*time.Second, 20*time.Millisecond)
		missed := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalMissed, "")
		require.Len(t, missed, 1)
		require.Equal(t, "schedule_gone", missed[0].Evidence["reason"])
		require.Equal(t, false, missed[0].Evidence["collected"])
		p.money(t, 1, 1000)
	})
}

// A charge a read of NMI records renews a live schedule only as a
// verification read would: dated from its period's end and paying past it.
// The due pass trusts only the period: a recorded payment is no renewal.
func TestRecordedRenewals(t *testing.T) {
	t.Run("OR-J60-S42/a-renewal-charge-a-read-records-renews-its-subscription-and-an-earlier-charge-renews-nothing", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		schedule, started, due := *sub.RailSubscriptionID, sub.CurrentPeriodStartsAt.UTC(), sub.CurrentPeriodEndsAt.UTC()
		next := due.Add(7 * 24 * time.Hour)
		mid, psp := a.alpha.MerchantID(), sub.PSPID.UUID()
		verifier := worldVerifier(a.world)

		// NMI renews the member at the period's end; its history is read after.
		renewal := p.core.AddScheduleSale(schedule, due)
		p.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.NextBilling = next })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(due.Add(2 * time.Hour))
		readHistory(t, verifier, mid, psp)

		renewed := readStateOf(t, a, sub.ID)
		same(t, readState{status: billing.SubscriptionActive, start: due, end: next, payments: 2, changes: renewed.changes}, renewed,
			"the renewal NMI charged pays the next weekly period")
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		i := slices.IndexFunc(payments.Items, func(p billing.Payment) bool { return p.TransactionID == renewal.TransactionID })
		require.GreaterOrEqual(t, i, 0, "the read records NMI's renewal")
		require.Equal(t, decUSD(10_000_000), payments.Items[i].Amount)
		require.Equal(t, billing.PaymentSucceeded, payments.Items[i].Status)
		grants, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{sub.CustomerID}})
		require.NoError(t, err)
		windows := 0
		for _, g := range grants.Items {
			if g.SourceType == billing.EntitlementGrantSourceSubscription && g.SourceID == sub.ID.String() &&
				!g.StartsAt.After(due) && g.EndsAt != nil && !g.EndsAt.Before(next) && g.RevokedAt == nil {
				windows++
			}
		}
		require.Positive(t, windows, "its access covers the renewed period")
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:member"}, At: next.Add(-time.Hour)})
		require.NoError(t, err)
		require.True(t, access.Entitlements["nmi:member"])
		ahead := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"renewals_due"}, Range: &billing.MetricsRange{Next: "168h"},
			Filters: map[string][]string{"currency": {"USD"}}}))
		require.EqualValues(t, 10_000_000, whole(t, ahead["renewals_due"]), "its next renewal is due when the renewed period ends")

		// Read again, the history and the same transactions, it changes nothing.
		readHistory(t, verifier, mid, psp)
		require.NoError(t, verifier.ReadTransactionsWindow(t.Context(), mid, psp, started.Add(-time.Hour), a.clock.Now()))
		same(t, renewed, readStateOf(t, a, sub.ID), "a second read changes nothing")

		// A charge NMI's index shows only now, dated before the paid period's
		// end, is the member's payment and renews nothing.
		p.core.AddScheduleSale(schedule, due.Add(-2*24*time.Hour))
		require.NoError(t, p.persist(t.Context()))
		require.NoError(t, verifier.ReadTransactionsWindow(t.Context(), mid, psp, started.Add(-time.Hour), a.clock.Now()))
		late := readStateOf(t, a, sub.ID)
		require.Equal(t, renewed.payments+1, late.payments, "the late charge is recorded")
		late.payments = renewed.payments
		same(t, renewed, late, "and renews nothing")
		require.Empty(t, p.charges(), "nothing is charged")

		// These receipts predate every accepted term. A contiguous handoff
		// keeps MRR, but the next cycle declined and NMI left the schedule live.
		week := 7 * 24 * time.Hour
		first := started.UTC().Truncate(24 * time.Hour).Add(-6 * week)
		gap := first.Add(2 * week)
		recovered := gap.Add(week)
		p.core.AddScheduleSale(schedule, first)
		p.core.AddScheduleSale(schedule, first.Add(week))
		decline := p.core.AddScheduleSale(schedule, gap)
		p.core.EditSale(decline.TransactionID, func(s *nmimock.Sale) { s.Declined = "200" })
		p.core.AddScheduleSale(schedule, recovered)
		require.NoError(t, p.persist(t.Context()))
		readWindow := func(from, to time.Time) {
			t.Helper()
			require.NoError(t, verifier.ReadTransactionsWindow(t.Context(), mid, psp, from, to))
		}
		readWindow(first.Add(-time.Hour), gap)
		readWindow(gap, recovered.Add(week))

		bills, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{
			SubscriptionID: sub.ID, Status: billing.InvoicePaid,
		})
		require.NoError(t, err)
		windowsByStart := map[string]string{}
		for _, bill := range bills.Items {
			if bill.Renewal != nil && bill.Renewal.PeriodStartsAt.Before(recovered.Add(week)) {
				windowsByStart[bill.Renewal.PeriodStartsAt.UTC().Format(time.RFC3339)] = bill.Renewal.PeriodEndsAt.UTC().Format(time.RFC3339)
			}
		}
		wantWindows := map[string]string{}
		for _, start := range []time.Time{first, first.Add(week), recovered} {
			wantWindows[start.Format(time.RFC3339)] = start.Add(week).Format(time.RFC3339)
		}
		require.Equal(t, wantWindows, windowsByStart)
		require.Equal(t, billing.SubscriptionActive, readStateOf(t, a, sub.ID).status)

		metrics := func() []map[string]any {
			return metricTable(t, a.alpha, billing.QueryMetricsParams{
				Measures: []string{"mrr", "subscribers", "subscribers_gained", "subscribers_lost"},
				By:       []string{"time"}, Grain: "day", Filters: map[string][]string{"currency": {"USD"}},
				Range: &billing.MetricsRange{From: first.Format(time.DateOnly), To: recovered.AddDate(0, 0, 1).Format(time.DateOnly)},
			})
		}
		rows := metrics()
		require.Len(t, rows, 23)
		for _, point := range []struct {
			day                            int
			mrr, subscribers, gained, lost int64
		}{
			{0, 43_333_333, 1, 1, 0},
			{7, 43_333_333, 1, 0, 0},
			{14, 0, 0, 0, 1},
			{21, 43_333_333, 1, 1, 0},
		} {
			row := rows[point.day]
			assert.EqualValues(t, point.mrr, whole(t, row["mrr"]), "MRR on day %d", point.day)
			assert.EqualValues(t, point.subscribers, whole(t, row["subscribers"]), "subscribers on day %d", point.day)
			assert.EqualValues(t, point.gained, whole(t, row["subscribers_gained"]), "gains on day %d", point.day)
			assert.EqualValues(t, point.lost, whole(t, row["subscribers_lost"]), "losses on day %d", point.day)
		}
		readWindow(first.Add(-time.Hour), a.clock.Now())
		same(t, rows, metrics(), "replaying the history produces the same report")

		// A confirmed decline also stops the last paid window while the
		// provider retries, without a subsequent receipt to bound the gap.
		decline = p.core.AddScheduleSale(schedule, next)
		p.core.EditSale(decline.TransactionID, func(s *nmimock.Sale) { s.Declined = "200" })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(next.Add(2 * time.Hour))
		readWindow(next.Add(-time.Hour), a.clock.Now())
		row := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{
			Measures: []string{"mrr", "subscribers_lost"}, Filters: map[string][]string{"currency": {"USD"}},
			Range: &billing.MetricsRange{From: next.Format(time.DateOnly), To: next.Format(time.DateOnly)},
		}))
		assert.Zero(t, whole(t, row["mrr"]), "the last paid window has expired")
		assert.EqualValues(t, 1, whole(t, row["subscribers_lost"]), "the decline counts while retries continue")
	})

	t.Run("OR-J60-S57/a-refund-of-an-nmi-renewal-keeps-its-cycle-and-refund-policy-decides-access", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		armDestructive(t, a, true)
		schedule, due := *sub.RailSubscriptionID, sub.CurrentPeriodEndsAt.UTC()
		next := due.Add(7 * 24 * time.Hour)
		mid, psp := a.alpha.MerchantID(), sub.PSPID.UUID()
		verifier := worldVerifier(a.world)

		renewal := p.core.AddScheduleSale(schedule, due)
		p.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.NextBilling = next })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(due.Add(2 * time.Hour))
		readHistory(t, verifier, mid, psp)

		renewed := readStateOf(t, a, sub.ID)
		sameInstant(t, due, renewed.start)
		sameInstant(t, next, renewed.end)
		require.Equal(t, billing.SubscriptionActive, renewed.status)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		i := slices.IndexFunc(payments.Items, func(p billing.Payment) bool { return p.TransactionID == renewal.TransactionID })
		require.GreaterOrEqual(t, i, 0, "the read records NMI's renewal")
		renewalID := payments.Items[i].ID

		_, err = a.alpha.Payments().Refund(t.Context(), renewalID, billing.RefundPaymentParams{
			Amount: decUSD(1_000_000), Reason: "Goodwill",
		}, openrails.WithIdempotencyKey("goodwill-"+renewalID.String()))
		require.NoError(t, err)
		parityHolds(t, a, sub.ID, "a $1 refund leaves the renewed cycle where it is")
		readHistory(t, verifier, mid, psp)
		require.NoError(t, verifier.ReadTransactionsWindow(t.Context(), mid, psp, due.Add(-time.Hour), a.clock.Now()))
		partial := readStateOf(t, a, sub.ID)
		sameInstant(t, renewed.start, partial.start, "the partial refund keeps the renewal period")
		sameInstant(t, renewed.end, partial.end)
		require.Equal(t, renewed.status, partial.status)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"))

		refundInFull(t, a, renewalID)
		parityHolds(t, a, sub.ID, "a full refund leaves the renewed cycle where it is")
		readHistory(t, verifier, mid, psp)
		require.NoError(t, verifier.ReadTransactionsWindow(t.Context(), mid, psp, due.Add(-time.Hour), a.clock.Now()))
		full := readStateOf(t, a, sub.ID)
		sameInstant(t, due, full.start, "the full refund keeps the renewal period")
		sameInstant(t, next, full.end)
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"))

		following := next.Add(7 * 24 * time.Hour)
		p.core.AddScheduleSale(schedule, next)
		p.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.NextBilling = following })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(next.Add(2 * time.Hour))
		readHistory(t, verifier, mid, psp)
		require.NoError(t, verifier.ReadTransactionsWindow(t.Context(), mid, psp, due.Add(-time.Hour), a.clock.Now()))
		current := readStateOf(t, a, sub.ID)
		sameInstant(t, next, current.start)
		sameInstant(t, following, current.end)
		require.Equal(t, billing.SubscriptionActive, current.status)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"))
		charges := slices.DeleteFunc(p.charges(), func(call nmimock.Call) bool { return call.Form.Get("type") == "refund" })
		require.Empty(t, charges, "OpenRails charges nothing itself")
	})

	t.Run("OR-J60-S54/an-nmi-rebill-a-read-repairs-after-a-full-refund-is-raised-for-review", func(t *testing.T) {
		for _, refund := range []string{refundedBeforeRenewal, notRefunded, refundedAfterRenewal} {
			t.Run(refund, func(t *testing.T) {
				a, p, sub := nmiMembership(t)
				armDestructive(t, a, true)
				first := onlyCharge(t, a, sub)
				due := *sub.CurrentPeriodEndsAt
				if refund == refundedBeforeRenewal {
					a.clock.Advance(time.Hour)
					refundInFull(t, a, first)
				}
				// NMI rebills at the period's end; its callback never arrives.
				p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
				p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
				require.NoError(t, p.persist(t.Context()))
				a.clock.advanceTo(due.Add(25 * time.Hour))
				if refund == refundedAfterRenewal {
					refundInFull(t, a, first)
				}
				runRegistered(t, startFleet(t, a.world), "openrails.billing_pass", 2)
				eventually(t, func() bool {
					current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
					return err == nil && current.CurrentPeriodStartsAt.Equal(due)
				}, 20*time.Second, 20*time.Millisecond, "a read accepts NMI's rebill")
				requireRenewalAfterRefund(t, a, sub, first, refund == refundedBeforeRenewal)
			})
		}
	})

	t.Run("OR-J60-S55/an-nmi-rebill-on-another-plan-starting-early-after-a-full-refund-is-raised-for-review", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		armDestructive(t, a, true)
		first := onlyCharge(t, a, sub)
		a.clock.Advance(time.Hour)
		refundInFull(t, a, first)

		p.core.AddPlan(nmimock.Plan{ID: "weekly-basic", Name: "Weekly basic", Amount: "9.00", Days: 7})
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{
			ProductID: sub.ProductID, Key: "nmi-weekly-basic", PSP: "nmi", PlanID: "weekly-basic", Currency: "USD",
		})
		require.NoError(t, err)
		due := *sub.CurrentPeriodEndsAt
		early := due.Add(-24 * time.Hour)
		next := early.Add(7 * 24 * time.Hour)
		schedule := *sub.RailSubscriptionID
		p.core.EditSchedule(schedule, func(s *nmimock.Schedule) {
			s.Plan, s.Amount, s.NextBilling = "weekly-basic", "9.00", early
		})

		// Seed the accepted schedule change. The decision read bills those terms
		// and applies the pending price when it accepts the rebill.
		database := internalengine.Graph(a.engine).Runtime.DB
		mid := a.alpha.MerchantID()
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), mid), func(ctx context.Context, tx pgx.Tx) error {
			q := database.NewWithPgxTx(tx).Gen(ctx)
			priceID, err := q.LookupPriceStorageID(ctx, gen.LookupPriceStorageIDParams{MerchantID: mid.UUID(), PublicID: price.ID.String()})
			if err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, "UPDATE "+booksTable(a.world, "subscriptions")+
				" SET terms_price_id = $3, terms_amount = 9000000, terms_anchor_at = $4, terms_due_at = $4 WHERE merchant_id = $1 AND id = $2",
				mid.UUID(), sub.ID.UUID(), priceID, early); err != nil {
				return err
			}
			_, err = q.SetPendingChange(ctx, gen.SetPendingChangeParams{MerchantID: mid.UUID(), SubscriptionID: sub.ID.UUID(),
				PriceID: &priceID, EffectiveAt: &early, Now: a.clock.Now(), Decision: "scheduled"})
			return err
		}))

		p.core.AddScheduleSale(schedule, early.Add(time.Hour))
		p.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.NextBilling = next })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(due.Add(25 * time.Hour))
		runRegistered(t, quietFleet(t, a.world), "openrails.billing_pass", 2)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(early) &&
				current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.Equal(next) && current.PriceID != nil && *current.PriceID == price.ID
		}, 20*time.Second, 20*time.Millisecond, "the read accepts the early rebill on the new price")
		requireRenewalAfterRefund(t, a, sub, first, true)
	})

	t.Run("OR-J15-S122/a-payment-recorded-since-the-period-end-is-no-renewal-the-due-pass-asks-nmi", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		fleet := quietFleet(t, a.world)
		settle(t, fleet, "openrails.psp_reads", "openrails.psp_history", "openrails.psp_catch_up")
		schedule, started, due := *sub.RailSubscriptionID, sub.CurrentPeriodStartsAt.UTC(), sub.CurrentPeriodEndsAt.UTC()
		next := due.Add(7 * 24 * time.Hour)
		const adjustmentAmount = 1_000_000
		adjustmentVault := p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		adjustment := p.core.AddSale(nmimock.Sale{Vault: adjustmentVault, Amount: "1.00", At: due.Add(time.Hour)})
		a.clock.advanceTo(adjustment.At)

		// A late payment for the old period gives reprojection no paid renewal to apply.
		id, psp, customer := sub.ID.UUID(), sub.PSPID.UUID(), sub.CustomerID.UUID()
		recorded := recordBill(t, a.world, observed.Bill{
			PSPID: psp, CustomerID: customer, SubscriptionID: &id, Owner: observed.OwnerNMISchedule, Kind: "adjustment",
			SourceKind: "provider_adjustment", SourceKey: adjustment.TransactionID, Currency: "USD", Total: adjustmentAmount,
			PeriodStart: started, PeriodEnd: due,
			Lines: []observed.Line{{Source: "provider_adjustment", Description: "Prior period adjustment", UnitAmount: adjustmentAmount, Amount: adjustmentAmount}},
			Payment: &gen.BillingPayment{CustomerID: customer, SubscriptionID: &id, Rail: ptr("nmi"), Currency: "USD",
				TransactionID: adjustment.TransactionID, Amount: adjustmentAmount, OccurredAt: adjustment.At},
			Settled: true, SettlementSource: "cash",
		}, a.clock.Now())
		require.True(t, recorded.PaymentCreated)
		settle(t, fleet, "openrails.customer_converge")
		renewal := p.core.AddScheduleSale(schedule, due)
		p.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.NextBilling = next })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(due.Add(25 * time.Hour))
		paid := readStateOf(t, a, sub.ID)
		same(t, readState{status: billing.SubscriptionActive, start: started, end: due, payments: 2, changes: paid.changes}, paid,
			"the payment is recorded and the period has not advanced")

		// Past NMI's deadline the due pass asks NMI, whose read renews it.
		var readBefore *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT provider_read_at FROM "+booksTable(a.world, "subscriptions")+
			" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), id).Scan(&readBefore))
		lastReadJob := lastJob(t, fleet, "openrails.psp_reads")
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status == billing.SubscriptionActive && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.Equal(next)
		}, 20*time.Second, 20*time.Millisecond, "the read renews the period the payment paid")
		require.Greater(t, lastJob(t, fleet, "openrails.psp_reads"), lastReadJob, "the due pass queued a provider read")
		var readAfter *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT provider_read_at FROM "+booksTable(a.world, "subscriptions")+
			" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), id).Scan(&readAfter))
		require.NotNil(t, readAfter, "the due pass asked NMI: a payment is no renewal")
		if readBefore != nil {
			require.True(t, readAfter.After(*readBefore), "the due pass asked NMI: a payment is no renewal")
		}
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 3, "the signup, adjustment and renewal are each recorded once")
		require.True(t, slices.ContainsFunc(payments.Items, func(payment billing.Payment) bool {
			return payment.TransactionID == renewal.TransactionID && payment.Status == billing.PaymentSucceeded
		}), "the read recorded NMI's renewal sale")
		var chargeQueued bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM "+booksTable(a.world, "actions")+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type IN ('manual_rebill', 'subscription_collection'))",
			a.alpha.MerchantID().UUID(), id).Scan(&chargeQueued))
		require.False(t, chargeQueued, "no charge action was admitted")
		require.Empty(t, p.charges(), "nothing is charged")
	})
}

// readState is what a read may change of a subscription: its status, its
// paid period, its payments and its recorded changes.
type readState struct {
	status            billing.SubscriptionStatus
	start, end        time.Time
	payments, changes int
}

func readStateOf(t *testing.T, a *authorityWorld, id billing.SubscriptionID) readState {
	t.Helper()
	sub, err := a.alpha.Subscriptions().Get(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, sub.CurrentPeriodStartsAt)
	require.NotNil(t, sub.CurrentPeriodEndsAt)
	s := readState{status: sub.Status, start: sub.CurrentPeriodStartsAt.UTC(), end: sub.CurrentPeriodEndsAt.UTC()}
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT (SELECT count(*) FROM "+booksTable(a.world, "payments")+" WHERE merchant_id = $1 AND subscription_id = $2), "+
		"(SELECT count(*) FROM "+booksTable(a.world, "subscription_changes")+" WHERE merchant_id = $1 AND subscription_id = $2)",
		a.alpha.MerchantID().UUID(), id.UUID()).Scan(&s.payments, &s.changes))
	return s
}

// readHistory reads the PSP's history back to its end, as its job does.
func readHistory(t *testing.T, v *reconcile.Verifier, mid billing.MerchantID, psp uuid.UUID) {
	t.Helper()
	for range 20 {
		wait, err := v.ReadHistory(t.Context(), mid, psp)
		require.NoError(t, err)
		if wait == 0 {
			return
		}
	}
	t.Fatal("the history read is not done after 20 runs")
}

// parityHolds is that a dry-run reprojection of sub changes nothing: what is
// stored is what its facts derive.
func parityHolds(t *testing.T, a *authorityWorld, sub billing.SubscriptionID, msg string) {
	t.Helper()
	results, err := subscriptionlog.Reproject(t.Context(), internalengine.Graph(a.engine).Runtime.DB, a.alpha.MerchantID().UUID(), []uuid.UUID{sub.UUID()}, a.clock.Now(), subscriptionlog.WithDryRun(true))
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.False(t, results[0].Changed, msg)
}
