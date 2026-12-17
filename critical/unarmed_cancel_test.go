//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/ccbillmock"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/stretchr/testify/require"
)

// The arming switch guards OpenRails' own destruction and staff cancels, never
// a customer's own cancel.
func TestUnarmedCancels(t *testing.T) {
	customerCancel := func(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) billing.Subscription {
		t.Helper()
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var canceled billing.Subscription
		require.NoError(t, json.Unmarshal(raw, &canceled))
		require.Equal(t, billing.SubscriptionActive, canceled.Status)
		require.True(t, canceled.CancelAtPeriodEnd)
		require.Equal(t, billing.EndReasonUser, *canceled.EndReason)
		return canceled
	}
	accessAt := func(t *testing.T, a *authorityWorld, customer billing.CustomerID, entitlement string, at time.Time) bool {
		t.Helper()
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{entitlement}, At: at})
		require.NoError(t, err)
		return access.Entitlements[entitlement]
	}
	// A customer's own cancel never waits on the arming.
	noHeldCancel := func(t *testing.T, a *authorityWorld) {
		t.Helper()
		require.Empty(t, incidentsOf(t, a.alpha, incidents.HoldControls, incidents.ControlDisarmed, ""))
	}

	t.Run("OR-J17-S13/a-customers-own-cancel-stops-the-provider-on-an-unarmed-merchant", func(t *testing.T) {
		t.Run("nmi", func(t *testing.T) {
			a, p, sub := nmiMembershipWithAccess(t, catalog.Value(168))
			schedule, due := *sub.RailSubscriptionID, *sub.CurrentPeriodEndsAt
			fleet := quietFleet(t, a.world)
			a.clock.Advance(time.Hour)
			canceled := customerCancel(t, a, sub.ID)
			require.True(t, canceled.Resumable, "the NMI delete waits inside the paid period")
			sameInstant(t, due, *canceled.CurrentPeriodEndsAt)
			deleteAt := due.Add(-subscriptions.NMIDeleteSafetyMargin)
			var scheduledDelete *time.Time
			require.NoError(t, a.pool.QueryRow(t.Context(),
				"SELECT deletion_scheduled_at FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				a.alpha.MerchantID().UUID(), sub.ID.UUID(),
			).Scan(&scheduledDelete))
			require.NotNil(t, scheduledDelete)
			sameInstant(t, deleteAt, *scheduledDelete)
			require.True(t, p.core.ScheduleLive(schedule))
			a.clock.advanceTo(deleteAt.Add(time.Minute))
			eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.provider_operation")
				return !p.core.ScheduleLive(schedule)
			}, 20*time.Second, 100*time.Millisecond, "the disarmed merchant's NMI schedule is deleted")
			require.Equal(t, 1, p.core.ScheduleDeletes(schedule))
			ended, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, ended.Status)
			require.True(t, ended.CancelAtPeriodEnd)
			sameInstant(t, due, *ended.CurrentPeriodEndsAt)
			require.True(t, accessAt(t, a, sub.CustomerID, "nmi:member", due.Add(-time.Microsecond)), "access runs to the paid boundary")
			require.False(t, accessAt(t, a, sub.CustomerID, "nmi:member", due), "and ends there")
			noHeldCancel(t, a)
			p.money(t, 1, 1000)
		})
		t.Run("nmi-stop-verification-requires-the-target-tombstone", func(t *testing.T) {
			a, p, sub := nmiMembershipWithAccess(t, catalog.Value(168))
			schedule := *sub.RailSubscriptionID
			customerCancel(t, a, sub.ID)
			var operation uuid.UUID
			require.NoError(t, a.pool.QueryRow(t.Context(),
				"SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE merchant_id=$1 AND subscription_id=$2 AND intent_type=$3",
				a.alpha.MerchantID().UUID(), sub.ID.UUID(), intents.TypeProviderCancel).Scan(&operation))
			path := "/api/v5/subscriptions/" + url.PathEscape(schedule)
			p.core.Intercept(func(r *http.Request) bool {
				return r.Method == http.MethodDelete && r.URL.EscapedPath() == path
			}, func(_ *http.Request, _ func() *http.Response) (*http.Response, error) {
				return nil, io.ErrUnexpectedEOF
			})
			a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(-subscriptions.NMIDeleteSafetyMargin).Add(time.Minute))
			runToEnd(t, a.world, operation, intents.StatusUnknownNeedsVerify)
			require.True(t, p.core.ScheduleLive(schedule), "the timed-out delete never acted")

			p.core.Intercept(func(r *http.Request) bool {
				return r.Method == http.MethodGet && r.URL.EscapedPath() == path
			}, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{"id":"different-schedule","delayed_condition":"inactive"}`)
				result := rec.Result()
				result.Request = r
				return result, nil
			})
			runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
			ctx := nmiint.WithOrderBatch(merchant.WithID(t.Context(), a.alpha.MerchantID()), &nmiint.OrderBatch{
				MerchantID: a.alpha.MerchantID().UUID(), PSPID: sub.PSPID.UUID(), ScheduleIDs: map[string]bool{schedule: true},
			})
			verified, err := runner.VerifyByID(ctx, operation)
			require.NoError(t, err)
			require.Equal(t, intents.StatusUnknownNeedsVerify, verified.Status, "another schedule's tombstone cannot finalize this stop")
			require.NotNil(t, verified.LastFailureReason)
			require.Contains(t, *verified.LastFailureReason, "different-schedule")
			var pending *time.Time
			require.NoError(t, a.pool.QueryRow(t.Context(),
				"SELECT deletion_scheduled_at FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id=$1 AND id=$2",
				a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&pending))
			require.NotNil(t, pending)

			p.core.ClearIntercepts()
			p.core.DeleteSchedule(schedule)
			runToEnd(t, a.world, operation, intents.StatusSucceeded)
		})
		t.Run("ccbill", func(t *testing.T) {
			dataLink := ccbillmock.New()
			t.Cleanup(dataLink.Close)
			t.Cleanup(func() { require.Empty(t, dataLink.Unexpected()) })
			a := newAuthorityWorld(t, func(w *world) {
				declareCCBill(w, dataLink.URL())
				dataLink.SetClock(w.clock.Now)
				ccbillWebhooksFromLoopback(w)
				fullWrites(w)
			})
			price := ccbillMemberPrice(t, a.alpha)
			alice := customerOf(a.alice)
			now := a.clock.Now().UTC().Truncate(time.Second)
			const ref, sale = "556677889900117788", "0812233445566770011"
			paid := now.Add(5 * 24 * time.Hour)
			importLegacyCCBill(t, a, now)(legacyCCBillMember(alice, price, ref, sale, paid))
			dataLink.AddMember(ccbillmock.Member{SubscriptionID: ref, Username: "alice-ccbill", Email: "alice-ccbill@critical.invalid", Signup: paid.Add(-720 * time.Hour), Rebill: &paid})
			sub := onlySubscription(t, a.alpha, alice)
			require.Equal(t, billing.SubscriptionActive, sub.Status, "CCBill's renewal pays the period")
			require.NotNil(t, sub.CurrentPeriodEndsAt)
			paid = *sub.CurrentPeriodEndsAt
			fleet := quietFleet(t, a.world)
			canceled := customerCancel(t, a, sub.ID)
			require.False(t, canceled.Resumable, "CCBill has no resume")
			sameInstant(t, paid, *canceled.CurrentPeriodEndsAt)
			eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.provider_operation")
				return dataLink.Canceled(ref) == 1
			}, 20*time.Second, 100*time.Millisecond, "the disarmed merchant's CCBill rebilling is stopped")
			require.Len(t, dataLink.Mutations(), 1, "one cancel reaches CCBill")
			ended, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, ended.Status)
			require.True(t, ended.CancelAtPeriodEnd)
			sameInstant(t, paid, *ended.CurrentPeriodEndsAt)
			require.True(t, accessAt(t, a, alice, "ccbill:member", a.clock.Now()), "access runs to the paid boundary")
			require.False(t, accessAt(t, a, alice, "ccbill:member", paid), "and ends there")
			noHeldCancel(t, a)
		})
	})

	// Each of five other customers has a token and subscription of their own.
	others := func(t *testing.T, a *authorityWorld) ([]billing.CustomerID, []string) {
		t.Helper()
		var customers []billing.CustomerID
		var tokens []string
		for range 5 {
			user := authtest.NewUser(t, a.auth)
			customers, tokens = append(customers, customerOf(user)), append(tokens, signIn(t, a.auth, user).AccessToken)
		}
		return customers, tokens
	}
	acceptedCancel := func(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) {
		t.Helper()
		customerCancel(t, a, sub)
		var operations int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND origin = 'user'", a.alpha.MerchantID().UUID(), sub.UUID()).Scan(&operations))
		require.Equal(t, 1, operations, "the sixth cancel queues its provider stop")
		// Six cancels an hour are well under the merchant's quota.
		require.Empty(t, incidentsOf(t, a.alpha, incidents.HoldBreaker, "", ""))
		require.Empty(t, incidentsOf(t, a.alpha, incidents.HoldBreaker, "", billing.IncidentResolved))
	}

	t.Run("OR-J17-S15/six-customers-own-cancels-all-stop-the-provider-without-tripping-the-breaker", func(t *testing.T) {
		t.Run("nmi", func(t *testing.T) {
			a, p := newNMIWorld(t)
			customers, tokens := others(t, a)
			schedules := map[billing.CustomerID]string{}
			sub, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, func(book *billing.DeclaredBilling) {
				for i, customer := range customers {
					schedules[customer], _ = nmiMember(t, p, book, book.Subscriptions[0].Price, customer, fmt.Sprintf("other-nmi-membership-%d", i))
				}
			})
			for i, customer := range customers {
				page, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
				require.NoError(t, err)
				require.Len(t, page.Items, 1)
				status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+page.Items[0].ID.String()+"/cancel", tokens[i], map[string]any{})
				require.Equal(t, http.StatusOK, status, string(raw))
			}
			acceptedCancel(t, a, sub.ID)
			// Every accepted delete reaches NMI, including the sixth customer's.
			fleet := quietFleet(t, a.world)
			a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(-subscriptions.NMIDeleteSafetyMargin).Add(time.Minute))
			eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.provider_operation")
				for _, schedule := range schedules {
					if p.core.ScheduleLive(schedule) {
						return false
					}
				}
				return !p.core.ScheduleLive(*sub.RailSubscriptionID)
			}, 20*time.Second, 100*time.Millisecond, "all six cancels' schedules are deleted")
			require.Equal(t, 1, p.core.ScheduleDeletes(*sub.RailSubscriptionID))
			kept, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, kept.Status)
			require.True(t, kept.CancelAtPeriodEnd)
			p.money(t, 6, 6000)
		})
		t.Run("ccbill", func(t *testing.T) {
			dataLink := ccbillmock.New()
			t.Cleanup(dataLink.Close)
			t.Cleanup(func() { require.Empty(t, dataLink.Unexpected()) })
			a := newAuthorityWorld(t, func(w *world) {
				declareCCBill(w, dataLink.URL())
				dataLink.SetClock(w.clock.Now)
				ccbillWebhooksFromLoopback(w)
				fullWrites(w)
			})
			price := ccbillMemberPrice(t, a.alpha)
			customers, tokens := others(t, a)
			now := a.clock.Now().UTC().Truncate(time.Second)
			paid := now.Add(5 * 24 * time.Hour)
			land := importLegacyCCBill(t, a, now)
			member := func(customer billing.CustomerID, i int) billing.SubscriptionID {
				t.Helper()
				ref, sale := fmt.Sprintf("5566778899001188%02d", i), fmt.Sprintf("08122334455667700%02d", i)
				land(legacyCCBillMember(customer, price, ref, sale, paid))
				dataLink.AddMember(ccbillmock.Member{SubscriptionID: ref, Username: fmt.Sprintf("ccbill-member-%d", i), Email: fmt.Sprintf("ccbill-member-%d@critical.invalid", i), Signup: paid.Add(-720 * time.Hour), Rebill: &paid})
				sub := onlySubscription(t, a.alpha, customer)
				require.Equal(t, billing.SubscriptionActive, sub.Status, "CCBill's renewal pays member %d's period", i)
				return sub.ID
			}
			alice := member(customerOf(a.alice), 0)
			for i, customer := range customers {
				sub := member(customer, i+1)
				status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.String()+"/cancel", tokens[i], map[string]any{})
				require.Equal(t, http.StatusOK, status, string(raw))
			}
			acceptedCancel(t, a, alice)
			// Every accepted cancel reaches CCBill, including the sixth customer's.
			fleet := quietFleet(t, a.world)
			eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.provider_operation")
				return len(dataLink.Mutations()) == len(customers)+1
			}, 20*time.Second, 100*time.Millisecond, "the accepted cancels reach CCBill")
			require.Equal(t, 1, dataLink.Canceled("556677889900118800"))
			for i := range customers {
				require.Equal(t, 1, dataLink.Canceled(fmt.Sprintf("5566778899001188%02d", i+1)))
			}
			kept, err := a.alpha.Subscriptions().Get(t.Context(), alice)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, kept.Status)
			require.True(t, kept.CancelAtPeriodEnd)
		})
	})
}

// ccbillWebhooksFromLoopback admits CCBill's webhooks from loopback, as a
// world whose CCBill posts them there needs.
func ccbillWebhooksFromLoopback(w *world) {
	w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
}
