//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

// scheduleReadByID is NMI's recurring report for named schedules: the
// verifier's read of rows it is told of.
func scheduleReadByID(r *http.Request) bool {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	form, _ := url.ParseQuery(string(body))
	for k, v := range r.URL.Query() {
		form[k] = v
	}
	return form.Get("report_type") == "recurring" && form.Get("subscription_id") != ""
}

// The bulk roster read resolves unverified NMI rows only from a whole roster:
// a page NMI cuts short is refused.
func TestNMIRoster(t *testing.T) {
	const members = 201 // one past the bulk threshold
	unverified := billing.SubscriptionStatus("unverified")
	t.Run("OR-J15-S71/a-truncated-roster-page-resolves-nothing", func(t *testing.T) {
		a, old, book, now := lapsedNMIBook(t, members)
		// The listener reads the imported rows by id when it connects; NMI
		// refuses those reads meanwhile, and periodic work is paused in the
		// fixture, so only the operator's job reads the outstanding rows.
		const truncated = 1 << 20
		old.TruncateRoster(truncated)
		old.Intercept(scheduleReadByID, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable", Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		})
		imported, err := a.alpha.ImportBilling(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
		require.Len(t, imported.Imported, members)
		fleet := quietFleet(t, a.world)
		job, err := fleet.Insert(t.Context(), refreshMerchantJob{MerchantID: a.alpha.MerchantID().UUID()}, &river.InsertOpts{Queue: "provider_refresh", MaxAttempts: 5})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			current, err := fleet.JobGet(t.Context(), job.Job.ID)
			return err == nil && current.State == rivertype.JobStateRetryable
		}, 30*time.Second, 20*time.Millisecond, "the truncated roster leaves the manual refresh retryable")
		require.Less(t, old.RosterTruncations(), truncated, "a roster read meets the cut-short page")
		paid := *book.Subscriptions[0].PaidThrough
		for _, i := range []int{0, members - 1} {
			customer := book.Customers[i].Customer
			require.Never(t, func() bool {
				subs, err := a.alpha.ListSubscriptions(t.Context(), billing.SubscriptionListParams{CustomerID: customer})
				return err != nil || len(subs.Items) != 1 || subs.Items[0].Status != unverified || !subs.Items[0].CurrentPeriodEndsAt.Equal(paid)
			}, 3*time.Second, 100*time.Millisecond, "a cut-short roster is no evidence: nothing is adopted or canceled")
		}
		old.TruncateRoster(0)
		old.ClearIntercepts()
		_, err = fleet.JobRetry(t.Context(), job.Job.ID)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			current, err := fleet.JobGet(t.Context(), job.Job.ID)
			return err == nil && current.State == rivertype.JobStateCompleted
		}, 2*time.Minute, 50*time.Millisecond, "the same refresh completes and backfills the account once the roster is readable")
		for _, i := range []int{0, members - 1} {
			customer := book.Customers[i].Customer
			require.Eventually(t, func() bool {
				subs, err := a.alpha.ListSubscriptions(t.Context(), billing.SubscriptionListParams{CustomerID: customer})
				return err == nil && len(subs.Items) == 1 && subs.Items[0].Status == billing.SubscriptionActive && subs.Items[0].CurrentPeriodEndsAt.After(now)
			}, 30*time.Second, 50*time.Millisecond, "the next pass reads the roster whole and resolves the rows")
		}
	})

	t.Run("OR-J55-S14/a-schedule-the-whole-roster-omits-ends-only-on-its-tombstone-never-on-nmis-not-found", func(t *testing.T) {
		a, old, book, now := lapsedNMIBook(t, members)
		imported, err := a.alpha.ImportBilling(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, imported.Blocked, "%+v", imported.Reasons)
		// NMI deleted one schedule; the key holds no record of another.
		gone, unheld, kept := book.Subscriptions[0], book.Subscriptions[1], book.Subscriptions[members-1]
		old.DeleteSchedule(gone.RailSubscriptionID)
		old.ForgetSchedule(unheld.RailSubscriptionID)
		fleet := quietFleet(t, a.world)
		job, err := fleet.Insert(t.Context(), refreshMerchantJob{MerchantID: a.alpha.MerchantID().UUID()}, &river.InsertOpts{Queue: "provider_refresh", MaxAttempts: 5})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			current, err := fleet.JobGet(t.Context(), job.Job.ID)
			return err == nil && current.State == rivertype.JobStateCompleted
		}, 2*time.Minute, 50*time.Millisecond, "the refresh reads the whole roster")
		only := func(customer billing.CustomerID) billing.Subscription {
			subs, err := a.alpha.ListSubscriptions(t.Context(), billing.SubscriptionListParams{CustomerID: customer})
			require.NoError(t, err)
			require.Len(t, subs.Items, 1)
			return subs.Items[0]
		}
		require.Eventually(t, func() bool {
			return only(kept.Customer).Status == billing.SubscriptionActive && only(gone.Customer).Status == billing.SubscriptionCanceled
		}, 30*time.Second, 50*time.Millisecond, "the roster resolves its members, and the tombstone ends its schedule")
		require.True(t, only(kept.Customer).CurrentPeriodEndsAt.After(now))

		sub := only(unheld.Customer)
		require.Equal(t, unverified, sub.Status, "a schedule NMI holds no record of is no ended schedule: its claim stands")
		require.True(t, sub.CurrentPeriodEndsAt.Equal(*unheld.PaidThrough))
		require.True(t, entitled(t, a.alpha, unheld.Customer, "nmi:member"), "and keeps its access")
		var absent int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "reconciliation_findings"}.Sanitize()+
			" WHERE merchant_id = $1 AND finding_type = 'pull.subscription.provider_absent' AND subject_key = $2", a.alpha.MerchantID().UUID(), "subscription:"+sub.ID.UUID().String()).Scan(&absent))
		require.NotZero(t, absent, "the merchant is told NMI holds no such schedule")
	})
}

// lapsedNMIBook prepares the archived account and a book whose members need
// verification. It leaves the fleet and listener off until the caller starts
// them, so the test controls what reads the book.
func lapsedNMIBook(t *testing.T, members int) (*authorityWorld, *nmimock.Mock, billing.DeclaredBilling, time.Time) {
	t.Helper()
	a, accounts := nmiAccountsWorld(t)
	old := accounts.cores["nmi-old-key"]
	old.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
	product, err := a.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
	require.NoError(t, err)
	price, err := a.alpha.CreateProviderPrice(t.Context(), billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly", PSP: "old", PlanID: "weekly", Currency: "USD"})
	require.NoError(t, err)
	require.NoError(t, a.engine.Close(context.Background()))
	m := cfgMerchant(a.cfg, "alpha")
	m.PSPs = billing.PSPs{"old": nmiPSP("old", true), "new": nmiPSP("new", false)}
	setCfgMerchant(&a.cfg, "alpha", m)
	// A refresh pass verifies unverified rows only for a merchant whose
	// provider writes are not held, so the next whole read can happen.
	setWritePosture(t, a.world, "full", a.alpha.MerchantID())
	a.engine, err = openrails.New(t.Context(), a.cfg, a.deps)
	require.NoError(t, err)
	a.alpha, err = declaredMerchant(a.engine, "alpha")
	require.NoError(t, err)
	armDestructive(t, a, true)

	now := a.clock.Now()
	started, paid := now.Add(-10*24*time.Hour), now.Add(-3*24*time.Hour)
	book := billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "old"}}
	for i := range members {
		customer := billing.CustomerID(uuid.New())
		vault := old.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		id := old.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: started, NextBilling: paid.Add(7 * 24 * time.Hour), Order: fmt.Sprintf("lapsed-%d", i)})
		old.AddScheduleSale(id, paid)
		ref := billing.PaymentMethodRef{Rail: "nmi", RailCustomerRef: vault, RailMethodRef: old.Vault(vault).BillingID}
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
		book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{Customer: customer, Rail: "nmi", RailCustomerRef: vault, RailMethodRef: ref.RailMethodRef, CreatedAt: started})
		book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: fmt.Sprintf("lapsed-%d", i), Customer: customer, Price: price.ID, Rail: "nmi", RailSubscriptionID: id,
			StartedAt: started, PaidThrough: &paid, PaymentMethod: &ref,
			AcceptedSchedule: &billing.DeclaredProviderSchedule{SourceReference: id, Amount: 10_000_000, Currency: "USD", IntervalHours: 168, FirstDueAt: paid}})
	}
	return a, old, book, now
}
