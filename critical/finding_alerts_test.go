//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/open-rails/authkit/authtest"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/nmimock"
)

// An incident that needs a person is told to the merchant's operators once
// per episode, and again when it grows graver.
func TestFindingAlerts(t *testing.T) {
	t.Run("OR-J06-S122/orphan-incidents-on-one-psp-are-one-notice-while-any-stays-open", func(t *testing.T) {
		var box *operatorInbox
		a, _ := newNMIWorld(t, withOperatorInbox(t, &box))
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		psp := psps.Items[0].ID.UUID()
		startFleet(t, a.world)
		database := incidentDB(t, a.world)
		unmapped := func(ref string) {
			t.Helper()
			raise(t, a.world, database, incidents.Incident{Type: incidents.OrphanUnplaced, PSP: &psp, Subject: "price.unmapped:" + psp.String() + ":" + ref},
				incidents.Item{Key: "subscription:sub_" + ref})
		}
		told := func(open float64) func() bool {
			return func() bool {
				notices := box.notices(t)
				if len(notices) != 1 || notices[0].Origin.ID != "incidents:"+incidents.OrphanUnplaced+":"+psp.String() {
					return false
				}
				var data map[string]any
				require.NoError(t, json.Unmarshal(notices[0].Data, &data))
				return data["open"] == open
			}
		}
		for _, ref := range []string{"one", "two", "three"} {
			unmapped(ref)
		}
		require.Len(t, incidentsOf(t, a.alpha, incidents.OrphanUnplaced, "", ""), 3, "an incident per unmapped price")
		require.Eventually(t, told(3), 20*time.Second, 20*time.Millisecond, "the three are one notice")

		clearItem(t, a.world, database, incidents.OrphanUnplaced, "subscription:sub_one")
		clearItem(t, a.world, database, incidents.OrphanUnplaced, "subscription:sub_two")
		require.Eventually(t, told(1), 20*time.Second, 20*time.Millisecond, "the notice stands while one stays open")
		clearItem(t, a.world, database, incidents.OrphanUnplaced, "subscription:sub_three")
		require.Eventually(t, func() bool { return len(box.notices(t)) == 0 }, 20*time.Second, 20*time.Millisecond,
			"with none open, the notice is withdrawn")

		unmapped("four")
		require.Eventually(t, told(1), 20*time.Second, 20*time.Millisecond, "a new one is told again")
	})

	t.Run("OR-J06-S129/an-incident-grown-graver-is-told-again", func(t *testing.T) {
		a := newAuthorityWorld(t)
		fleet := hostFleet(t, a.world)
		database := incidentDB(t, a.world)
		refused := incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused}
		raise(t, a.world, database, refused, incidents.Item{Key: "sub-A"})
		id := onlyIncident(t, a.world, incidents.RenewalStalled).ID
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, id))
		raise(t, a.world, database, refused, incidents.Item{Key: "sub-B"})
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, id), "as grave as it was told")

		refused.Severity = incidents.Critical
		raise(t, a.world, database, refused, incidents.Item{Key: "sub-C"})
		graver, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", id)
		require.NoError(t, err)
		require.Equal(t, string(incidents.Critical), graver.Severity)
		require.EqualValues(t, 1, graver.Episode)
		require.Equal(t, 2, incidentNoticeJobs(t, fleet, id), "graver than it was told")
		raise(t, a.world, database, refused, incidents.Item{Key: "sub-D"})
		require.Equal(t, 2, incidentNoticeJobs(t, fleet, id), "told at critical already")
		events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{string(billing.HostEventIncidentOpened), string(billing.HostEventIncidentUpdated)}, Limit: 100})
		require.NoError(t, err)
		var types []string
		for _, e := range events.Events {
			types = append(types, e.Type)
		}
		require.ElementsMatch(t, []string{string(billing.HostEventIncidentOpened), string(billing.HostEventIncidentUpdated)}, types, "opened, then graver")
	})

	t.Run("OR-J06-S66/a-refund-the-ledger-cannot-book-tells-the-operator", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)
		const ref, sale = "556677889900114455", "0812233445566779911"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customerOf(a.alice), price, ref, sale, now.Add(5*24*time.Hour)))
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))

		// CCBill refunds more than the sale: nothing is booked, a person repairs it.
		status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": ref, "transactionId": sale,
			"amount": "15.00", "currencyCode": "840", "reason": "customer request", "timestamp": now.Add(-time.Hour).Format(time.DateTime)})
		require.Equal(t, http.StatusOK, status, body)
		unbooked := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", "")
		require.Len(t, unbooked, 1)
		require.True(t, unbooked[0].NeedsPerson)
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, unbooked[0].ID), "the incident is told to its operators once")
	})

	t.Run("OR-J06-S71/repairs-of-one-cause-are-one-incident-told-once", func(t *testing.T) {
		a := ccbillWebhookWorld(t)
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)
		const ref, sale = "556677889900114466", "0812233445566779922"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customerOf(a.alice), price, ref, sale, now.Add(5*24*time.Hour)))
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))

		// Two refunds of the sale with no time to tell them apart: each is its
		// own item of the one cause, a provider event the ledger cannot book.
		for _, amount := range []string{"2.00", "3.00"} {
			status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": ref, "transactionId": sale,
				"amount": amount, "currencyCode": "840", "reason": "customer request", "timestamp": ""})
			require.Equal(t, http.StatusOK, status, body)
		}
		unbooked := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", "")
		require.Len(t, unbooked, 1, "one incident per cause")
		require.EqualValues(t, 2, unbooked[0].OpenItems, "each repair is an item of it")
		require.Len(t, incidentItems(t, a.alpha, unbooked[0].ID), 2)
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, unbooked[0].ID), "told once, naming both items")
	})

	t.Run("OR-J06-S67/a-low-cranker-tells-the-operator", func(t *testing.T) {
		s := newSolanaWorld(t, true, solanaFixtureOptions{})
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		s.node.SetSOLBalance(s.cranker.PublicKey(), 1_000)
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		s.clock.advanceTo(due.Add(pullMargin))
		wakeOperations(t, fleet)
		var low []billing.Incident
		require.Eventually(t, func() bool {
			low = incidentsOf(t, s.alpha, incidents.SolanaCranker, incidents.CrankerLowGas, "")
			return len(low) == 1
		}, 20*time.Second, 20*time.Millisecond, "a pull signed with a low cranker raises its incident")
		settleOperations(t, fleet)
		require.True(t, low[0].NeedsPerson)
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, low[0].ID), "the operator is told once")
	})

	t.Run("OR-J06-S69/a-rate-limited-customer-tells-the-operator-once", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		alice := customerOf(a.alice)
		lines := messageSale(t, a)
		for i := range 12 {
			paidExternally(t, a, alice, lines, fmt.Sprintf("alert-capped-%02d", i))
		}
		fleet := startFleet(t, a.world)
		require.Eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.customer_message").States(rivertype.JobStateScheduled))
			return err == nil && len(jobs.Jobs) == 2
		}, 30*time.Second, 20*time.Millisecond, "both messages past the cap wait")
		limited := incidentsOf(t, a.alpha, incidents.MessagesRateLimited, "", "")
		require.Len(t, limited, 1)
		require.Equal(t, []string{alice.String()}, incidentItems(t, a.alpha, limited[0].ID), "the customer is its item")
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, limited[0].ID), "two messages past the cap are told once")
	})

	t.Run("OR-J06-S83/customer-cancels-and-card-removals-share-the-merchant-quota-and-a-trip-tells-staff-once", func(t *testing.T) {
		a, journal := newNMIWorld(t, merchantHourly(10))
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "membership", DisplayName: "Membership"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "membership-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		tokens := []string{a.aliceToken, a.bobToken}
		for range 5 {
			tokens = append(tokens, signIn(t, a.auth, authtest.NewUser(t, a.auth)).AccessToken)
		}
		var subs []*billing.Subscription
		for i, token := range tokens {
			input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true),
				Payment: &billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, input, map[string]string{"Idempotency-Key": fmt.Sprintf("wave-%d", i)})
			require.Equal(t, http.StatusCreated, status, string(raw))
			invoice := paidCheckoutInvoice(t, a, raw)
			require.Equal(t, billing.InvoicePaid, invoice.Status)
			require.NotNil(t, invoice.Lines[0].SubscriptionID)
			sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
			require.NoError(t, err)
			require.Equal(t, "engine", sub.CollectionPolicy)
			subs = append(subs, sub)
		}
		cancel := func(i int) (int, []byte) {
			return a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subs[i].ID.String()+"/cancel", tokens[i], map[string]any{})
		}
		for i := range 6 {
			code, raw := cancel(i)
			require.Equal(t, http.StatusOK, code, string(raw))
			require.Equal(t, billing.SubscriptionCanceled, statusOf(t, a.alpha, subs[i].ID))
		}
		require.Empty(t, trips(t, a.alpha), "six cancels are under the merchant's quota")

		methods := make([]*billing.PaymentMethod, 6)
		for i := range methods {
			code, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", tokens[i], billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID,
				Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
			require.Equal(t, http.StatusCreated, code, string(raw))
			require.NoError(t, json.Unmarshal(raw, &methods[i]))
		}
		remove := func(i int) (int, []byte) {
			return a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+methods[i].ID.String(), tokens[i], nil)
		}
		// Four removals and the six cancels fill the hour's ten; the fifth
		// removal is refused and trips the merchant's breaker.
		for i := range 4 {
			code, raw := remove(i)
			require.Equal(t, http.StatusNoContent, code, string(raw))
		}
		code, raw := remove(4)
		require.Equal(t, http.StatusTooManyRequests, code, string(raw))
		require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
		require.Contains(t, string(raw), "try again")
		kept, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", methods[4].CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		index := slices.IndexFunc(kept.Items, func(method billing.PaymentMethod) bool { return method.ID == methods[4].ID })
		require.NotEqual(t, -1, index, "a refused removal preserves the card")
		require.Equal(t, billing.PaymentMethodActive, kept.Items[index].Status)

		// The trip refuses a customer's cancel too.
		code, raw = cancel(6)
		require.Equal(t, http.StatusTooManyRequests, code, string(raw))
		require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
		require.Equal(t, billing.SubscriptionActive, statusOf(t, a.alpha, subs[6].ID))
		found := trips(t, a.alpha)
		require.Len(t, found, 1)
		trip := found[0]
		require.Equal(t, "critical", trip.Severity)
		require.Equal(t, "merchant", trip.Evidence["scope"], "the incident names the trip: %v", trip.Evidence)
		require.Equal(t, "delete_payment_method", trip.Evidence["action"])
		require.EqualValues(t, 10, trip.Evidence["observed"])
		require.EqualValues(t, 10, trip.Evidence["ceiling"])
		holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Len(t, holds.Items, 1)
		require.Equal(t, 1, incidentNotices(t, a.world, trip.ID), "staff are told of the trip once")
		code, raw = remove(4)
		require.Equal(t, http.StatusTooManyRequests, code, string(raw))
		require.Equal(t, 1, incidentNotices(t, a.world, trip.ID), "a second refusal while tripped tells no one again")
		require.Len(t, trips(t, a.alpha), 1)
	})

	t.Run("OR-J06-S70/a-held-terminal-outcome-tells-the-operator-once", func(t *testing.T) {
		// The switch is off, as it ships: a lost card's final retry passing
		// keeps the member's access, and tells the operator once.
		a, p, sub := purchasedMembershipWith(t, 7*24)
		p.core.SetDecline("4242", "lost_card")
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		waiting := subscriptionState(t, a, sub.ID, "awaiting_method")
		a.clock.advanceTo(waiting.Dunning.FinalRetryAt.Add(2 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		// It waits on the merchant's destructive arming, under that cause's
		// incident.
		var held billing.Incident
		require.Eventually(t, func() bool {
			for _, f := range incidentsOf(t, a.alpha, incidents.HoldControls, "", "") {
				if f.Subject == "merchant.destructive" {
					held = f
					return true
				}
			}
			return false
		}, 20*time.Second, 20*time.Millisecond, "the held outcome raises its cause's incident")
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, held.ID), "the operator is told")
		subscriptionState(t, a, sub.ID, "awaiting_method")
		a.clock.Advance(time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, held.ID), "once per case")
	})
}
