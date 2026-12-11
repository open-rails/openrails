//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// legacyNMIBook is a legacy NMI book imported as of asOf: one monthly member per
// due date, paid through it at NMI.
type legacyNMIBook struct {
	asOf      time.Time
	customers []billing.CustomerID
	schedules []string
	subs      []billing.SubscriptionID
	dues      []time.Time
	// seeded counts each row's moves to unverified the import and its reads
	// made.
	seeded []int
}

// unconnectedNMI declares alpha's NMI PSP without credentials, as an import
// of a legacy book leaves it: declared, never connected.
func unconnectedNMI(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.PSPs = billing.PSPs{"nmi": billing.NMIPSP{GatewayID: "critical-gateway", Environment: billing.EnvironmentTest}.PSPConfig()}
	setCfgMerchant(&w.cfg, "alpha", m)
}

// importNMIBook imports one monthly NMI member per offset, paid through now
// plus it, with its schedule and first sale at NMI.
func importNMIBook(t *testing.T, a *authorityWorld, p *nmiJournal, offsets ...time.Duration) legacyNMIBook {
	t.Helper()
	return importNMIBookAs(t, a, p, "nmi", offsets...)
}

// importNMIBookAs is importNMIBook into alpha's NMI PSP key.
func importNMIBookAs(t *testing.T, a *authorityWorld, p *nmiJournal, key string, offsets ...time.Duration) legacyNMIBook {
	t.Helper()
	return importNMIBookAttributing(t, a, p, key, 0, offsets...)
}

// importNMIBookAttributing is importNMIBookAs with, for each member,
// attributed earlier sales of its schedule NMI declined, which its read
// reads. A PSP that can be read settles the book as its workers do: each
// member is active, paid through its due date. One that cannot leaves each
// unverified, awaiting its read.
func importNMIBookAttributing(t *testing.T, a *authorityWorld, p *nmiJournal, key string, attributed int, offsets ...time.Duration) legacyNMIBook {
	t.Helper()
	p.core.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key + "-membership", DisplayName: "NMI membership", Entitlements: []string{key + ":member"}})
	require.NoError(t, err)
	// Declared terms stand in while NMI cannot be read.
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: key + "-monthly", PSP: key, PlanID: "monthly",
		Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(720)})
	require.NoError(t, err)
	b := legacyNMIBook{asOf: a.clock.Now().Truncate(time.Second)}
	book := billing.DeclaredBilling{AsOf: b.asOf, DefaultPSP: billing.PSPRef{Key: key}}
	for i, offset := range offsets {
		due := b.asOf.Add(offset)
		started := due.Add(-720 * time.Hour)
		vaultID := p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		vault := p.core.Vault(vaultID)
		source := fmt.Sprintf("legacy-%s-member-%d", key, i)
		schedule := p.core.AddSchedule(nmimock.Schedule{Vault: vaultID, Plan: "monthly", Amount: "10.00", Days: 30, Created: started, NextBilling: due, Order: source})
		p.core.AddScheduleSale(schedule, started)
		for j := range attributed {
			earlier := p.core.AddScheduleSale(schedule, started.Add(-time.Duration(j+1)*24*time.Hour))
			p.core.EditSale(earlier.TransactionID, func(s *nmimock.Sale) { s.Declined = "200" })
		}
		customer := billing.CustomerID(uuid.New())
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
		book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{SourceID: source + "-card", Customer: customer, Rail: "nmi", RailCustomerRef: vaultID, RailMethodRef: vault.BillingID})
		book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: source, Customer: customer, Price: price.ID, Rail: "nmi", RailSubscriptionID: schedule})
		b.customers, b.schedules, b.dues = append(b.customers, customer), append(b.schedules, schedule), append(b.dues, due)
	}
	require.NoError(t, p.persist(t.Context()))
	imported, err := a.alpha.Merchant().Import(t.Context(), book)
	require.NoError(t, err)
	require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
	readable := pspReadable(t, a.alpha, key)
	if readable {
		settleImport(t, a.world)
	}
	for i, customer := range b.customers {
		sub := onlySubscription(t, a.alpha, customer)
		if readable {
			require.Equal(t, billing.SubscriptionActive, sub.Status, "NMI's read settles member %d", i)
			require.Equal(t, "verified", subscriptionReadState(t, a.world, sub.ID), "NMI's read settles member %d", i)
			require.NotNil(t, sub.CurrentPeriodEndsAt)
			require.True(t, sub.CurrentPeriodEndsAt.Equal(b.dues[i]), "paid through NMI's next charge: %s", sub.CurrentPeriodEndsAt)
		} else {
			require.Equal(t, billing.SubscriptionActive, sub.Status, "member %d awaits its read", i)
			require.Equal(t, "unverified", subscriptionReadState(t, a.world, sub.ID), "member %d awaits its read", i)
		}
		b.subs = append(b.subs, sub.ID)
		b.seeded = append(b.seeded, statusTransitions(t, a.world, sub.ID))
	}
	return b
}

// pspReadable reports whether alpha's PSP key has the credentials to be read.
func pspReadable(t *testing.T, client *openrails.Client, key string) bool {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), client, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	for _, psp := range page.Items {
		if psp.Key == key {
			return psp.Armed
		}
	}
	t.Fatalf("no PSP %s", key)
	return false
}

// pspFreshness is the known-through of alpha's PSP key, as ListPSPs serves it.
func pspFreshness(t *testing.T, client *openrails.Client, key string) billing.PSPFreshness {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), client, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	for _, psp := range page.Items {
		if psp.Key == key {
			return psp.Freshness
		}
	}
	t.Fatalf("no PSP %s", key)
	return billing.PSPFreshness{}
}

// pspEvents counts the merchant's host events of kind.
func pspEvents(t *testing.T, client *openrails.Client, kind billing.HostEventType) []billing.Event {
	t.Helper()
	page, err := invoke[*billing.EventPage](t.Context(), client, "ListEvents", billing.EventListParams{Types: []string{string(kind)}, Limit: 100})
	require.NoError(t, err)
	return page.Data
}

// troubleNotices counts the facts that tell the customers of a payment
// problem or an ending.
func troubleNotices(t *testing.T, w *world, customers []billing.CustomerID) int {
	t.Helper()
	ids := make([]string, 0, len(customers))
	for _, c := range customers {
		ids = append(ids, c.UUID().String())
	}
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()+
		` WHERE source = 'notification' AND subject_id = ANY($1) AND event_type IN ('subscription_ended', 'subscription_canceled', 'payment_method_failed', 'payment_method_update_required', 'payment_authentication_required')`, ids).Scan(&n))
	return n
}

// statusTransitions counts the subscription's moves away from active.
func statusTransitions(t *testing.T, w *world, id billing.SubscriptionID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "subscription_changes"}.Sanitize()+
		" WHERE subscription_id = $1 AND kind = 'status' AND to_status <> 'active'", id.UUID()).Scan(&n))
	return n
}

// catchUpsSettled waits until no PSP catch-up is outstanding.
func catchUpsSettled(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	eventually(t, func() bool {
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.psp_catch_up").States(rivertype.JobStateAvailable,
			rivertype.JobStatePending, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled))
		return err == nil && len(jobs.Jobs) == 0
	}, 20*time.Second, 20*time.Millisecond, "every PSP catch-up settles")
}

// nmiStale waits until a failed read of NMI has opened alpha's NMI PSP's
// stale episode: the overdue detector holds its renewals, which keep their
// last known state, until a catch-up reads the gap.
func nmiStale(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	wakeJobs(t, fleet, "openrails.psp_history")
	eventually(t, func() bool { return pspFreshness(t, a.alpha, "nmi").Cause == billing.PSPUnreachable }, 20*time.Second, 20*time.Millisecond,
		"the failed read makes the PSP stale")
}

// nmiCaughtUp runs the billing pass an hour on, when a stale PSP is tried
// again, and waits for its catch-up to read the gap: NMI answers again.
func nmiCaughtUp(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	a.clock.Advance(time.Hour)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	eventually(t, func() bool { return pspFreshness(t, a.alpha, "nmi").Current }, 20*time.Second, 20*time.Millisecond, "the catch-up reads the gap")
	catchUpsSettled(t, fleet)
}

// connectNMI restarts alpha's engine with its NMI PSP's credentials, as an
// operator connecting it does, and starts a fleet on it.
func connectNMI(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx]) *river.Client[pgx.Tx] {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, fleet.StopAndCancel(ctx))
	require.NoError(t, a.engine.Close(t.Context()))
	m := cfgMerchant(a.cfg, "alpha")
	m.PSPs = billing.PSPs{"nmi": billing.NMIPSP{GatewayID: "critical-gateway", Environment: billing.EnvironmentTest, SecurityKey: "critical-nmi-key", WebhookSigningSecret: "critical-nmi-webhook", TokenizationKey: "critical-collect-key"}.PSPConfig()}
	setCfgMerchant(&a.cfg, "alpha", m)
	var err error
	a.engine, err = embedded.New(t.Context(), a.cfg, a.deps)
	require.NoError(t, err)
	a.applyAllowances()
	a.alpha, err = declaredMerchant(a.engine, "alpha")
	require.NoError(t, err)
	return quietFleet(t, a.world)
}

// staleImport is alpha's NMI book imported without NMI credentials, its
// members awaiting their reads, and passed 24 days after its as_of, NMI
// having renewed every member meanwhile.
func staleImport(t *testing.T) (*authorityWorld, *nmiJournal, legacyNMIBook, *river.Client[pgx.Tx]) {
	t.Helper()
	a, p := newNMIWorld(t, unconnectedNMI)
	b := importNMIBook(t, a, p, 3*24*time.Hour, 10*24*time.Hour)
	fleet := quietFleet(t, a.world)
	a.clock.Advance(24 * 24 * time.Hour)
	p.core.RunDue()
	require.NoError(t, p.persist(t.Context()))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	catchUpsSettled(t, fleet)
	return a, p, b, fleet
}

func TestKnownThrough(t *testing.T) {
	t.Run("OR-J15-S79/a-live-psp-whose-reads-fail-for-a-day-is-stale-then-caught-up", func(t *testing.T) {
		a, p := newNMIWorld(t)
		b := importNMIBook(t, a, p, 24*time.Hour, 3*24*time.Hour, 4*24*time.Hour)
		fleet := quietFleet(t, a.world)
		// The book's history read runs before business time jumps: run after,
		// it reads the first renewal as history and renews it itself, and the
		// read this scenario dates its known-through by never happens.
		workSettled(t, fleet)
		var down atomic.Bool
		p.core.FailRequests(func(r *http.Request) bool { return down.Load() && strings.HasSuffix(r.URL.Path, "/query.php") }, http.StatusServiceUnavailable, 1_000_000)

		// The first renewal is read: NMI renewed it.
		p.core.RenewSchedule(b.schedules[0], true)
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(b.dues[0].Add(25 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			sub, err := a.alpha.Subscriptions().Get(t.Context(), b.subs[0])
			return err == nil && sub.Status == billing.SubscriptionActive && sub.CurrentPeriodEndsAt.Equal(b.dues[0].Add(720*time.Hour))
		}, 20*time.Second, 20*time.Millisecond, "the read records the renewal")
		lastRead := a.clock.Now().UTC()
		require.True(t, pspFreshness(t, a.alpha, "nmi").Current)

		// NMI stops answering; it renews the other two members meanwhile.
		down.Store(true)
		p.core.RenewSchedule(b.schedules[1], true)
		p.core.RenewSchedule(b.schedules[2], true)
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(b.dues[1].Add(25 * time.Hour))
		failedAt := a.clock.Now().UTC()
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionSyncState(t, a, b.subs[1], "unverified")
		eventually(t, func() bool { return pspFreshness(t, a.alpha, "nmi").Cause == billing.PSPUnreachable }, 20*time.Second, 20*time.Millisecond,
			"the failed read makes the PSP stale")
		first, err := a.alpha.Subscriptions().Get(t.Context(), b.subs[1])
		require.NoError(t, err)
		require.Equal(t, "unverified", subscriptionReadState(t, a.world, first.ID))
		require.Nil(t, first.MRRRisk, "awaiting the provider is not at risk")
		f := pspFreshness(t, a.alpha, "nmi")
		require.False(t, f.Current)
		require.True(t, f.KnownThrough.Equal(lastRead), "known through its last successful read")
		require.Equal(t, billing.KnownThroughRead, f.Source)
		require.True(t, f.StaleSince.Equal(failedAt))
		require.Equal(t, billing.PSPSeverityInfo, f.Severity, "inside NMI's renewal deadline")
		require.Empty(t, pspEvents(t, a.alpha, billing.HostEventPSPStale))

		// The third renewal's deadline passes while the PSP is stale: it keeps
		// its last known state. A day unreadable with live subscriptions is a
		// warning, told once.
		a.clock.advanceTo(b.dues[2].Add(25 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		catchUpsSettled(t, fleet)
		third, err := a.alpha.Subscriptions().Get(t.Context(), b.subs[2])
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, third.Status)
		require.Equal(t, "verified", subscriptionReadState(t, a.world, third.ID))
		require.True(t, third.CurrentPeriodEndsAt.Equal(b.dues[2]))
		eventually(t, func() bool { return len(pspEvents(t, a.alpha, billing.HostEventPSPStale)) == 1 }, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, billing.PSPSeverityWarning, pspFreshness(t, a.alpha, "nmi").Severity)
		a.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		catchUpsSettled(t, fleet)
		require.Len(t, pspEvents(t, a.alpha, billing.HostEventPSPStale), 1, "never repeated")
		stale := onlyIncident(t, a.world, incidents.PSPStale)
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, stale.ID), "its incident is told once")

		// NMI answers again: the catch-up reads the gap first.
		down.Store(false)
		a.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool { return pspFreshness(t, a.alpha, "nmi").Current }, 20*time.Second, 20*time.Millisecond)
		catchUpsSettled(t, fleet)
		for i := 1; i < 3; i++ {
			sub, err := a.alpha.Subscriptions().Get(t.Context(), b.subs[i])
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, sub.Status)
			require.Equal(t, "verified", subscriptionReadState(t, a.world, sub.ID))
			require.True(t, sub.CurrentPeriodEndsAt.Equal(b.dues[i].Add(720*time.Hour)), "the renewal the gap hid is recorded")
		}
		require.Equal(t, b.seeded[2], statusTransitions(t, a.world, b.subs[2]), "the stale PSP's renewal was read, never inferred")
		require.Empty(t, riskCases(t, a.world, a.alpha, b.subs[1]), "its wait for the provider was never at risk")
		f = pspFreshness(t, a.alpha, "nmi")
		require.NotNil(t, f.CatchUp)
		require.True(t, f.CatchUp.From.Equal(lastRead))
		require.EqualValues(t, 2, f.CatchUp.Renewed)
		require.Zero(t, f.CatchUp.Failed)
		require.Zero(t, f.CatchUp.Canceled)
		require.Zero(t, f.CatchUp.Unconfirmed)
		eventually(t, func() bool { return len(pspEvents(t, a.alpha, billing.HostEventPSPRecovered)) == 1 }, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, billing.IncidentResolved, onlyIncidentOf(t, a.world, incidents.PSPStale).Status, "caught up, its incident resolves")
		require.Zero(t, troubleNotices(t, a.world, b.customers), "no payment-failed, past-due or cancellation notice")
		requireTypedHostFacts(t, eventLog(t, a.alpha))
	})
}
