//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/user-intelligence/inbox"
	uinotify "github.com/open-rails/user-intelligence/notify"
	"github.com/open-rails/user-intelligence/outbox"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/notificationinbox"
	riverjobs "github.com/open-rails/openrails/internal/river"
)

// An incident that needs a person is told to the merchant's operators once
// per episode, and again when it grows graver.
func TestFindingAlerts(t *testing.T) {
	t.Run("OR-J06-S122/orphan-incidents-on-one-psp-are-one-notice-while-any-stays-open", func(t *testing.T) {
		check := func(t *testing.T, reopenFirst bool) {
			a, _ := newNMIWorld(t)
			fleet := hostFleet(t, a.world)
			database := incidentDB(t, a.world)
			psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
			require.NoError(t, err)
			require.Len(t, psps.Items, 1)
			psp := psps.Items[0].ID.UUID()

			operator, mail := uuid.NewString(), &alertMailbox{}
			schema := inboxSchema(t, a.world)
			require.NoError(t, outbox.Migrate(t.Context(), a.pool, schema))
			out, err := outbox.New(outbox.Config{Pool: a.pool, Schema: schema, Scope: "accounts", Email: mail})
			require.NoError(t, err)
			in, err := inbox.New(inbox.Config{
				Pool: a.pool, Schema: schema, Outbox: out, QuietUpdates: true,
				Producers: []inbox.Producer{{
					Name: "billing", Origin: uinotify.OriginScope{System: "openrails", Scope: "alpha"}, Visibility: uinotify.VisibilityTenant,
					Rules: map[string]inbox.Rule{incidents.NoticeKindOf: {Email: true, Severity: string(incidents.High)}},
				}},
				Contacts: message.ContactsFunc(func(_ context.Context, _ message.Scope, _ []string) (map[string]message.Recipient, error) {
					return map[string]message.Recipient{operator: {UserID: operator, Email: "operator@example.test"}}, nil
				}),
			})
			require.NoError(t, err)
			store, err := in.Store("accounts")
			require.NoError(t, err)
			pub, err := in.Publisher("accounts", "billing")
			require.NoError(t, err)
			ch := notificationinbox.HostChannel(pub, nil, func(context.Context) ([]string, error) { return []string{operator}, nil })
			worker := riverjobs.IncidentNoticeWorker{DB: database, Channels: notificationinbox.NewChannels(incidentTestChannel{ch}, nil, nil)}
			var deliveredThrough int64
			waiting := func() []*rivertype.JobRow {
				t.Helper()
				res, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(incidents.NoticeKind).
					Where("id > @delivered", river.NamedArgs{"delivered": deliveredThrough}).
					OrderBy(river.JobListOrderByID, river.SortOrderAsc))
				require.NoError(t, err)
				return res.Jobs
			}
			drain := func(jobs []*rivertype.JobRow) {
				t.Helper()
				for _, row := range jobs {
					var args incidents.NoticeArgs
					require.NoError(t, json.Unmarshal(row.EncodedArgs, &args))
					require.NoError(t, worker.Work(t.Context(), &river.Job[incidents.NoticeArgs]{JobRow: row, Args: args}))
					deliveredThrough = max(deliveredThrough, row.ID)
				}
				_, err := out.Process(t.Context())
				require.NoError(t, err)
			}
			unmapped := func(ref string) {
				t.Helper()
				raise(t, a.world, database, incidents.Incident{Type: incidents.OrphanUnplaced, PSP: &psp, Severity: incidents.High, Subject: "price.unmapped:" + psp.String() + ":" + ref},
					incidents.Item{Key: "subscription:sub_" + ref})
			}
			notice := func(open float64) uinotify.Item {
				t.Helper()
				notices := accountNotices(t, store, operator)
				require.Len(t, notices, 1)
				var data map[string]any
				require.NoError(t, json.Unmarshal(notices[0].Data, &data))
				require.Equal(t, open, data["open"])
				return notices[0]
			}

			unmapped("one")
			drain(waiting())
			first := notice(1)
			require.Len(t, mail.all(), 1, "the high incident pages once")
			_, err = store.SetRead(t.Context(), uinotify.User(operator), first.ID, true)
			require.NoError(t, err)

			unmapped("two")
			unmapped("three")
			require.Len(t, incidentsOf(t, a.alpha, incidents.OrphanUnplaced, "", ""), 3, "an incident per unmapped price")
			drain(waiting())
			require.Equal(t, first.ID, notice(3).ID)
			require.Len(t, mail.all(), 1, "overlapping causes share the notice and the page")
			clearItem(t, a.world, database, incidents.OrphanUnplaced, "subscription:sub_one")
			clearItem(t, a.world, database, incidents.OrphanUnplaced, "subscription:sub_two")
			drain(waiting())
			require.Equal(t, first.ID, notice(1).ID, "the notice stands while one stays open")

			// Hold the close job until another cause has opened on the same PSP.
			clearItem(t, a.world, database, incidents.OrphanUnplaced, "subscription:sub_three")
			require.Empty(t, incidentsOf(t, a.alpha, incidents.OrphanUnplaced, "", "open"))
			unmapped("four")
			jobs := waiting()
			require.Len(t, jobs, 2, "the closing and reopening transitions both queued")
			if reopenFirst {
				slices.Reverse(jobs)
			}
			drain(jobs)
			reopened := notice(1)
			assert.NotEqual(t, first.Origin.ID, reopened.Origin.ID, "reopening starts a new inbox cycle")
			assert.Nil(t, reopened.ReadAt, "the reopened notice is unread")
			assert.Len(t, mail.all(), 2, "the reopened group pages at its severity")
			_, err = store.Get(t.Context(), uinotify.User(operator), first.ID)
			assert.ErrorIs(t, err, uinotify.ErrNotFound, "the old notice was withdrawn")
			clearItem(t, a.world, database, incidents.OrphanUnplaced, "subscription:sub_four")
			drain(waiting())
			require.Empty(t, accountNotices(t, store, operator), "the group withdraws when it stays closed")
		}
		t.Run("close-first", func(t *testing.T) { check(t, false) })
		t.Run("reopen-first", func(t *testing.T) { check(t, true) })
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
		acknowledged, err := invoke[*billing.Incident](t.Context(), a.alpha, "AcknowledgeIncident", id)
		require.NoError(t, err)
		require.NotNil(t, acknowledged.AcknowledgedAt)
		require.NotNil(t, acknowledged.AcknowledgedBy)

		refused.Severity = incidents.Critical
		raise(t, a.world, database, refused, incidents.Item{Key: "sub-B"})
		graver, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", id)
		require.NoError(t, err)
		require.Equal(t, string(incidents.Critical), graver.Severity)
		require.EqualValues(t, 1, graver.Episode)
		require.Equal(t, 2, incidentNoticeJobs(t, fleet, id), "graver than it was told")
		require.Nil(t, graver.AcknowledgedAt)
		require.Nil(t, graver.AcknowledgedBy)
		raise(t, a.world, database, refused, incidents.Item{Key: "sub-D"})
		require.Equal(t, 2, incidentNoticeJobs(t, fleet, id), "told at critical already")
		events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{string(billing.HostEventIncidentOpened), string(billing.HostEventIncidentUpdated)}, Limit: 100})
		require.NoError(t, err)
		var types []string
		for _, e := range events.Data {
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
		fleet := quietFleet(t, a.world)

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
		fleet := quietFleet(t, a.world)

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
		eventually(t, func() bool {
			low = incidentsOf(t, s.alpha, incidents.SolanaCranker, incidents.CrankerLowGas, "")
			return len(low) == 1
		}, 20*time.Second, 20*time.Millisecond, "a pull signed with a low cranker raises its incident")
		settleOperations(t, fleet)
		require.True(t, low[0].NeedsPerson)
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, low[0].ID), "the operator is told once")
	})

	t.Run("OR-J06-S83/customer-cancels-and-card-removals-share-the-merchant-quota-and-a-trip-tells-staff-once", func(t *testing.T) {
		a, journal := newNMIWorld(t, merchantHourly(10))
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "membership", DisplayName: "Membership"})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "membership-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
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
			input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
				Payment: &billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")}}
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, input, map[string]string{"Idempotency-Key": fmt.Sprintf("wave-%d", i)})
			require.Equal(t, http.StatusCreated, status, string(raw))
			invoice := paidCheckoutInvoice(t, a, raw)
			require.Equal(t, billing.InvoicePaid, invoice.Status)
			require.NotNil(t, invoice.Lines[0].SubscriptionID)
			sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
			require.NoError(t, err)
			require.Equal(t, billing.CollectionPolicyEngine, sub.CollectionPolicy)
			subs = append(subs, sub)
		}
		cancel := func(i int) (int, []byte) {
			return a.request(t, http.MethodPost, "/v1/me/subscriptions/"+subs[i].ID.String()+"/cancel", tokens[i], map[string]any{})
		}
		for i := range 6 {
			code, raw := cancel(i)
			require.Equal(t, http.StatusOK, code, string(raw))
			got, err := a.alpha.Subscriptions().Get(t.Context(), subs[i].ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, got.Status)
			require.True(t, got.CancelAtPeriodEnd)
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
			require.Equal(t, http.StatusOK, code, string(raw))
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
		require.Equal(t, "delete_payment_method", trip.Evidence["kind"])
		require.EqualValues(t, 10, trip.Evidence["observed"])
		require.EqualValues(t, 10, trip.Evidence["limit"])
		require.NotNil(t, trip.ExpiresAt)
		require.Equal(t, 1, incidentNotices(t, a.world, trip.ID), "staff are told of the trip once")
		code, raw = remove(4)
		require.Equal(t, http.StatusTooManyRequests, code, string(raw))
		require.Equal(t, 1, incidentNotices(t, a.world, trip.ID), "a second refusal while tripped tells no one again")
		require.Len(t, trips(t, a.alpha), 1)
	})

	t.Run("OR-J06-S70/a-held-terminal-outcome-tells-the-operator-once", func(t *testing.T) {
		// The switch is off, as it ships: a terminal dunning ending applies
		// locally, while its external NMI schedule delete waits on destructive
		// arming and tells the operator once.
		a, p, sub := nmiMembership(t)
		schedule := *sub.RailSubscriptionID
		n := &nmiEnds{a: a, p: p, sub: sub, schedule: schedule, vault: p.core.Schedule(schedule).Vault, due: *sub.CurrentPeriodEndsAt}
		fleet := quietFleet(t, a.world)
		n.declineRenewal(t, fleet, "202")
		n.dunToEnd(t, fleet)
		require.Equal(t, 1, n.intents(t, "provider_cancel", ""), "ending it queues the NMI schedule's delete")
		a.clock.Advance(8 * 24 * time.Hour)
		// The external schedule delete waits on the merchant's destructive
		// arming, under that cause's incident.
		var held billing.Incident
		eventually(t, func() bool {
			wakeOperations(t, fleet)
			for _, f := range incidentsOf(t, a.alpha, incidents.HoldControls, "", "") {
				if f.Subject == incidents.ControlDisarmed {
					held = f
					return true
				}
			}
			return false
		}, 20*time.Second, 20*time.Millisecond, "the held outcome raises its cause's incident")
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, held.ID), "the operator is told")
		require.True(t, p.core.ScheduleLive(schedule), "disarmed: the NMI schedule stays live")
		a.clock.Advance(time.Hour)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.True(t, p.core.ScheduleLive(schedule), "still held after waking again")
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, held.ID), "once per case")
	})
}

type incidentTestChannel struct{ channel *config.NotificationChannel }

func (c incidentTestChannel) Channel(billing.MerchantID) *config.NotificationChannel {
	return c.channel
}
