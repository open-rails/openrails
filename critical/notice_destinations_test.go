//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/notify"
	"github.com/open-rails/helpers/notify/webhook"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	uinotify "github.com/open-rails/user-intelligence/notify"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
)

// signedEndpoint is a merchant application's User Intelligence producer
// route as OpenRails reaches it over HTTP: a batch is kept only when its
// Standard Webhooks signature verifies with the endpoint's secret and it
// arrives on the default producer's path. failing answers that many more
// posts of a notice 503, by its key; refuse answers 400 invalid_request, the
// inbox's refusal of the batch.
type signedEndpoint struct {
	secret string

	mu      sync.Mutex
	failing map[string]int
	refuse  bool
	// deny answers every post with this status: a credential or route the
	// receiver refuses.
	deny     int
	unsigned int
	tries    map[string][]string // origin id → each post's webhook-id
	kept     []endpointChange
}

// endpointChange is one mutation of a kept batch, as the producer route
// decodes it.
type endpointChange struct {
	Recipient struct {
		Audience string `json:"audience"`
		ID       string `json:"id"`
	} `json:"recipient"`
	Origin struct {
		ID string `json:"id"`
	} `json:"origin"`
	Kind            string          `json:"kind"`
	Data            json.RawMessage `json:"data"`
	ActionRequested bool            `json:"action_requested"`
	Sequence        int64           `json:"sequence"`
	Withdrawn       bool            `json:"withdrawn"`
}

// notificationsEndpoint names a signedEndpoint as alpha's notice endpoint in its
// merchant document, with no producer: OpenRails posts as "openrails".
func notificationsEndpoint(t *testing.T, ep **signedEndpoint) func(*world) {
	t.Helper()
	return func(w *world) {
		e := &signedEndpoint{secret: webhook.NewSecret(), tries: map[string][]string{}, failing: map[string]int{}}
		server := httptest.NewServer(e)
		t.Cleanup(server.Close)
		m := cfgMerchant(w.cfg, "alpha")
		m.Notifications = &billing.NotificationsConfig{URL: server.URL + "/inbox", Secrets: billing.NotificationsSecrets{SigningSecret: e.secret}}
		setCfgMerchant(&w.cfg, "alpha", m)
		*ep = e
	}
}

func (e *signedEndpoint) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	secret, err := webhook.ParseSecret(e.secret)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	id, err := webhook.Verify(r.Header, body, time.Now(), secret)
	if err != nil || r.Method != http.MethodPost || r.URL.Path != "/inbox/notifications/openrails" {
		e.unsigned++
		http.Error(rw, "unauthenticated", http.StatusUnauthorized)
		return
	}
	var batch struct {
		Mutations []endpointChange `json:"mutations"`
	}
	if err := json.Unmarshal(body, &batch); err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	failing := false
	for _, m := range batch.Mutations {
		e.tries[m.Origin.ID] = append(e.tries[m.Origin.ID], id)
		if e.failing[m.Origin.ID] > 0 {
			e.failing[m.Origin.ID]--
			failing = true
		}
	}
	switch {
	case e.deny != 0:
		http.Error(rw, "refused", e.deny)
	case failing:
		http.Error(rw, "unavailable", http.StatusServiceUnavailable)
	case e.refuse:
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusBadRequest)
		_, _ = rw.Write([]byte(`{"error":{"code":"invalid_request","message":"no such user"}}`))
	default:
		e.kept = append(e.kept, batch.Mutations...)
		rw.WriteHeader(http.StatusNoContent)
	}
}

// issuerEndpoint is a signedEndpoint named in alpha's merchant document for
// the customers of issuer.
func issuerEndpoint(t *testing.T, w *world, issuer string) *signedEndpoint {
	t.Helper()
	e := &signedEndpoint{secret: webhook.NewSecret(), tries: map[string][]string{}, failing: map[string]int{}}
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)
	m := cfgMerchant(w.cfg, "alpha")
	if m.Notifications == nil {
		m.Notifications = &billing.NotificationsConfig{}
	}
	m.Notifications.Issuers = append(m.Notifications.Issuers, billing.NotificationsIssuer{Issuer: issuer, URL: server.URL + "/inbox",
		Secrets: billing.NotificationsSecrets{SigningSecret: e.secret}})
	setCfgMerchant(&w.cfg, "alpha", m)
	return e
}

// hostIssuers are a host's in-process channels: its own users and issuers'
// customers into publisher.
type hostIssuers struct {
	publisher notify.Publisher
	issuers   []string
}

func (h hostIssuers) Channel(merchant billing.MerchantID) *openrails.NotificationChannel {
	return openrails.Notifications(h.publisher, merchant, h.issuers...)
}

// strayPublisher is a host's publisher no notice should reach.
type strayPublisher struct{ told atomic.Int64 }

func (p *strayPublisher) Publish(_ context.Context, batch []notify.Publication, _ ...pgx.Tx) error {
	p.told.Add(int64(len(batch)))
	return nil
}

func (p *strayPublisher) Withdraw(_ context.Context, batch []notify.Withdrawal, _ ...pgx.Tx) error {
	p.told.Add(int64(len(batch)))
	return nil
}

// issuedCustomer is a customer of issuer with a contact on file.
func issuedCustomer(t *testing.T, a *authorityWorld, name, issuer string) billing.CustomerID {
	t.Helper()
	id := keptCustomer(t, a, name)
	_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" SET issuer = $3 WHERE merchant_id = $1 AND id = $2",
		a.alpha.MerchantID().UUID(), id.UUID(), issuer)
	require.NoError(t, err)
	return id
}

// changes are the kept mutations of the notice keyed id, in arrival order.
func (e *signedEndpoint) changes(id string) []endpointChange {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []endpointChange
	for _, m := range e.kept {
		if m.Origin.ID == id {
			out = append(out, m)
		}
	}
	return out
}

// to are the kept mutations addressed to recipient.
func (e *signedEndpoint) to(recipient string) []endpointChange {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []endpointChange
	for _, m := range e.kept {
		if m.Recipient.ID == recipient {
			out = append(out, m)
		}
	}
	return out
}

func (e *signedEndpoint) set(change func(*signedEndpoint)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change(e)
}

func (e *signedEndpoint) attempts(id string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.tries[id]...)
}

// keys are the notice ids the endpoint was posted.
func (e *signedEndpoint) keys() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, 0, len(e.tries))
	for id := range e.tries {
		out = append(out, id)
	}
	return out
}

func (e *signedEndpoint) unverified() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.unsigned
}

// paymentNotice is the id of sub's payment notice at alpha's destination.
func paymentNotice(a *authorityWorld, sub *billing.Subscription) string {
	return noticeOf(a.alpha, "subscription:"+sub.ID.UUID().String()+":payment_method_failed")
}

// failedRenewal declines alice's membership renewal and waits until it is
// past due; it returns the payment notice's key.
func failedRenewal(t *testing.T, a *authorityWorld, p *providerLedger, sub *billing.Subscription, fleetRuns func()) string {
	t.Helper()
	p.core.SetDecline("4242", "insufficient_funds")
	a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
	fleetRuns()
	subscriptionState(t, a, sub.ID, "past_due")
	return paymentNotice(a, sub)
}

func TestNoticeDestinations(t *testing.T) {
	t.Run("OR-J39-S70/a-failed-payment-is-published-to-the-embedded-hosts-publisher-in-its-words-and-no-email-is-sent", func(t *testing.T) {
		var inbox *notifypg.Store
		mail := &alertMailbox{}
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox), func(w *world) { w.deps.Email = mail; alphaProfile(w) })
		fleet, held := heldFleet(t, a.world)
		held.send(t, fleet)

		// The purchase's confirmation is told once, under its fact's key.
		started := loggedFacts(t, a.world, "premium_started")
		require.Len(t, started, 1)
		var receipts []uinotify.Item
		for _, item := range oneTimeNotices(t, inbox, a.alice.ID) {
			if item.Kind == "openrails.premium_started" {
				receipts = append(receipts, item)
			}
		}
		require.Len(t, receipts, 1, "the subscription's start is published to the host's inbox")
		require.Equal(t, noticeOf(a.alpha, "event:"+strings.TrimPrefix(started[0].ID, "ntf_")), receipts[0].Origin.ID)
		require.Equal(t, "openrails.premium_started", receipts[0].Kind)
		require.False(t, receipts[0].ActionRequested)
		require.Equal(t, "Your subscription to Alpha has started", noticeContent(t, receipts[0].Data).Title)

		key := failedRenewal(t, a, p, sub, func() { runRegistered(t, fleet, "openrails.billing_pass", 2) })
		held.send(t, fleet)
		items := accountNotices(t, inbox, a.alice.ID)
		require.Len(t, items, 1)
		item := items[0]
		require.Equal(t, key, item.Origin.ID)
		require.Equal(t, "openrails.payment_method_failed", item.Kind)
		require.True(t, item.ActionRequested)
		told := noticeContent(t, item.Data)
		require.Equal(t, "Your payment to Alpha didn't go through", told.Title)
		require.Contains(t, told.Body, "We couldn't take your payment of 10.00 USD for Membership.")
		require.Equal(t, "en", told.Locale)
		require.NotNil(t, told.Link)
		require.Equal(t, "Update your payment method", told.Link.Label)
		require.Equal(t, "alpha", told.Brand, "rendered in the merchant's brand")
		require.Equal(t, sub.ID.String(), noticeField(t, item.Data, "subscription_id"))
		require.Equal(t, "Membership", noticeField(t, item.Data, "product_name"))
		require.Equal(t, "Alpha", noticeField(t, item.Data, "merchant_name"))
		require.NotEmpty(t, noticeField(t, item.Data, "retries_left"))
		require.Empty(t, mail.all(), "a merchant the host publishes for is emailed nothing by OpenRails")
	})

	t.Run("OR-J39-S71/an-embedded-engine-publishes-to-the-endpoint-its-merchant-document-names-signed-before-the-hosts-publisher", func(t *testing.T) {
		var inbox *notifypg.Store
		var endpoint *signedEndpoint
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox), notificationsEndpoint(t, &endpoint), alphaProfile)
		fleet := startFleet(t, a.world)
		key := failedRenewal(t, a, p, sub, func() { runRegistered(t, fleet, "openrails.billing_pass", 2) })
		noticesDelivered(t, a.world)
		published := endpoint.changes(key)
		require.Len(t, published, 1, "the merchant document's endpoint takes the notice")
		require.Equal(t, "user", published[0].Recipient.Audience)
		require.Equal(t, a.alice.ID, published[0].Recipient.ID, "addressed by the customer's ID")
		require.Equal(t, "openrails.payment_method_failed", published[0].Kind)
		require.True(t, published[0].ActionRequested)
		require.Equal(t, "Your payment to Alpha didn't go through", noticeContent(t, published[0].Data).Title)
		require.Equal(t, "alpha", noticeContent(t, published[0].Data).Brand)
		require.False(t, noticeContent(t, published[0].Data).Livemode, "a fact on a test PSP is published as not live")
		failed := loggedFacts(t, a.world, "payment_method_failed")
		require.Len(t, failed, 1)
		require.Equal(t, failed[0].Sequence, published[0].Sequence, "the change carries its fact's sequence")
		require.NotEmpty(t, endpoint.to(a.alice.ID), "and the purchase's notices")
		require.Zero(t, endpoint.unverified(), "every batch is signed with the endpoint's secret, to the default producer")
		require.Empty(t, accountNotices(t, inbox, a.alice.ID), "the host's publisher is not told")
		require.Empty(t, oneTimeNotices(t, inbox, a.alice.ID))
	})

	t.Run("OR-J39-S72/an-unreachable-endpoint-is-tried-again-and-delivers-the-notice-once", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, p, sub := purchasedMembershipWith(t, 7*24, notificationsEndpoint(t, &endpoint))
		fleet := startFleet(t, a.world)
		noticesDelivered(t, a.world)
		endpoint.set(func(e *signedEndpoint) { e.failing[paymentNotice(a, sub)] = 3 })
		key := failedRenewal(t, a, p, sub, func() { runRegistered(t, fleet, "openrails.billing_pass", 2) })
		eventually(t, func() bool {
			for _, job := range customerNoticeJobs(t, a.world, rivertype.JobStateScheduled) {
				var meta struct {
					Snoozes int `json:"snoozes"`
				}
				if json.Unmarshal(job.Metadata, &meta) == nil && meta.Snoozes > 0 {
					return true
				}
			}
			return false
		}, 20*time.Second, 20*time.Millisecond, "the notice the endpoint did not take waits, snoozed, to be tried again")
		require.Empty(t, endpoint.changes(key))

		// The endpoint comes back after three failed posts: the notice is
		// delivered, once, by the same job.
		eventually(t, func() bool {
			retryNotices(t, fleet, a.world)
			return len(endpoint.changes(key)) == 1
		}, 30*time.Second, 100*time.Millisecond, "tried again, the notice is delivered")
		noticesDelivered(t, a.world)
		require.Len(t, endpoint.changes(key), 1, "delivered once")
		tries := endpoint.attempts(key)
		require.Len(t, tries, 4, "three refused posts, then the one kept")
		for _, id := range tries {
			require.Equal(t, tries[0], id, "every attempt is the same signed message")
		}
		for _, job := range customerNoticeJobs(t, a.world) {
			require.Equal(t, rivertype.JobStateCompleted, job.State, "no notice is given up: %v", job.Errors)
		}
	})

	t.Run("OR-J39-S73/a-payment-notice-is-withdrawn-from-the-endpoint-when-the-payment-later-succeeds", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, p, sub := purchasedMembershipWith(t, 7*24, notificationsEndpoint(t, &endpoint))
		fleet := startFleet(t, a.world)
		due := *sub.CurrentPeriodEndsAt
		key := failedRenewal(t, a, p, sub, func() { runRegistered(t, fleet, "openrails.billing_pass", 2) })
		eventually(t, func() bool { return len(endpoint.changes(key)) == 1 }, 20*time.Second, 20*time.Millisecond, "the failure is published")

		p.core.SetDecline("4242", "")
		a.clock.Advance(24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewalSettled(t, a, p, sub, due)
		eventually(t, func() bool { return len(endpoint.changes(key)) == 2 }, 20*time.Second, 20*time.Millisecond, "the recovery withdraws it")
		changes := endpoint.changes(key)
		require.False(t, changes[0].Withdrawn)
		require.True(t, changes[1].Withdrawn)
		require.Equal(t, a.alice.ID, changes[1].Recipient.ID)
		require.Greater(t, changes[1].Sequence, changes[0].Sequence, "the withdrawal is the later change")
	})

	t.Run("OR-J39-S74/an-erased-customer-is-told-nothing", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &endpoint), func(w *world) { w.deps.UserInfo = nil })
		erased, alice := keptCustomer(t, a, "erased-notices"), customerOf(a.alice)
		paidExternally(t, a, erased, messageSale(t, a), "erased-notice")
		paidExternally(t, a, alice, messageSale(t, a), "kept-notice")
		require.Len(t, messageArgs(t, a.world), 2, "each receipt queued its notice")

		// The customer is erased before the notices' jobs run.
		require.NoError(t, a.alphaRemote.Customers().Delete(t.Context(), erased))
		startFleet(t, a.world)
		noticesDelivered(t, a.world)
		require.Len(t, endpoint.to(alice.String()), 1, "another customer's receipt is told")
		require.Equal(t, "openrails."+receiptEvent, endpoint.to(alice.String())[0].Kind)
		require.Empty(t, endpoint.to(erased.String()), "an erased customer is told nothing")
	})

	t.Run("OR-J39-S75/a-notice-its-endpoint-refuses-raises-an-incident-and-is-not-tried-again", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &endpoint))
		endpoint.set(func(e *signedEndpoint) { e.refuse = true })
		paidExternally(t, a, customerOf(a.alice), messageSale(t, a), "refused-notice")
		args := messageArgs(t, a.world)
		require.Len(t, args, 1)
		startFleet(t, a.world)
		eventually(t, func() bool { return len(customerNoticeJobs(t, a.world, rivertype.JobStateCancelled)) == 1 },
			20*time.Second, 20*time.Millisecond, "the refused notice's job is canceled")
		refused := incidentsOf(t, a.alpha, incidents.NoticesRefused, "", "")
		require.Len(t, refused, 1)
		require.Equal(t, args[0].EventID, refused[0].ItemKey, "the refused notice is its item")
		require.True(t, refused[0].NeedsPerson)
		require.Len(t, endpoint.attempts(noticeOf(a.alpha, "event:"+strings.TrimPrefix(args[0].EventID, "ntf_"))), 1, "a refusal is not tried again")
	})

	t.Run("OR-J39-S76/a-merchant-two-hosts-share-tells-each-customer-at-its-issuers-endpoint-whichever-engine-runs-it", func(t *testing.T) {
		const one, two, three = "https://one.example", "https://two.example", "https://three.example"
		mail := &alertMailbox{}
		stray := &strayPublisher{}
		var atOne, atTwo *signedEndpoint
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			w.deps.Email = mail
			atOne, atTwo = issuerEndpoint(t, w, one), issuerEndpoint(t, w, two)
			// The first host's own channel takes its users and the first
			// issuer's; the document's endpoints come before it.
			w.deps.Notifications = hostIssuers{publisher: stray, issuers: []string{one}}
		})
		// The second host runs an engine on the same merchant and queue, its
		// channel taking the second issuer's customers.
		set := newReplicaSet(t, a.world, 2, func(_ int, _ *openrails.Config, deps *openrails.Deps) {
			deps.Notifications = hostIssuers{publisher: stray, issuers: []string{two}}
		})
		customers := map[string]billing.CustomerID{one: issuedCustomer(t, a, "issuer-one", one), two: issuedCustomer(t, a, "issuer-two", two),
			three: issuedCustomer(t, a, "issuer-three", three)}
		lines := messageSale(t, a)
		receipts := func(round string) {
			for issuer, customer := range customers {
				paidExternally(t, a, customer, lines, round+"-"+strings.TrimPrefix(issuer, "https://"))
			}
		}
		told := func(n int) {
			t.Helper()
			eventually(t, func() bool {
				return len(atOne.to(customers[one].String())) == n && len(atTwo.to(customers[two].String())) == n &&
					len(mail.to("issuer-three@directory.invalid")) == n
			}, 30*time.Second, 20*time.Millisecond, "each customer is told %d receipts at its issuer's destination", n)
			noticesDelivered(t, a.world)
			require.Empty(t, atOne.to(customers[two].String()), "one issuer's endpoint hears nothing of another's customers")
			require.Empty(t, atTwo.to(customers[one].String()))
			require.Empty(t, atOne.to(customers[three].String()), "a customer no endpoint names is not published")
			require.Empty(t, atTwo.to(customers[three].String()))
			require.Zero(t, stray.told.Load(), "no host's own channel takes a customer the document's endpoints take, nor one it does not address")
			require.Zero(t, atOne.unverified()+atTwo.unverified())
		}

		// Only the second host's engine runs: each customer is told where its
		// issuer says, and the third issuer's customer, whom no destination
		// addresses, is emailed.
		receipts("first")
		second := set.replicas[1]
		second.river = engineRiver(t, second.engine, billingWorkers(2))
		second.river.PeriodicJobs().Clear()
		require.NoError(t, second.engine.Start(t.Context()))
		told(1)

		// Both engines run: whichever takes a job tells its customer alike.
		quietFleet(t, a.world)
		receipts("second")
		told(2)
	})

	t.Run("OR-J39-S77/a-broken-endpoint-raises-an-incident-at-once-and-its-notices-wait-until-it-is-fixed", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &endpoint))
		endpoint.set(func(e *signedEndpoint) { e.deny = http.StatusUnauthorized })
		alice := customerOf(a.alice)
		lines := messageSale(t, a)
		paidExternally(t, a, alice, lines, "broken-one")
		paidExternally(t, a, alice, lines, "broken-two")
		fleet := startFleet(t, a.world)
		var broken []billing.Incident
		eventually(t, func() bool {
			broken = incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", "")
			return len(broken) == 1
		}, 20*time.Second, 20*time.Millisecond, "the refusal raises the destination's incident at once")
		require.True(t, broken[0].NeedsPerson)
		require.Equal(t, "default", broken[0].ItemKey)
		var parked []*rivertype.JobRow
		eventually(t, func() bool {
			parked = customerNoticeJobs(t, a.world, rivertype.JobStateScheduled)
			return len(parked) == 2
		}, 20*time.Second, 20*time.Millisecond, "both notices wait")
		for _, job := range parked {
			require.Greater(t, job.ScheduledAt.Sub(riverNow(fleet)), 24*time.Hour, "a waiting notice does not poll its broken destination")
		}
		tries := 0
		for _, id := range endpoint.keys() {
			tries += len(endpoint.attempts(id))
		}
		require.LessOrEqual(t, tries, 2, "once broken, a destination is not called again")
		require.Empty(t, endpoint.to(alice.String()))

		// The receiver is fixed and the incident resolved: its notices go.
		endpoint.set(func(e *signedEndpoint) { e.deny = 0 })
		_, err := invoke[*billing.Incident](t.Context(), a.alphaRemote, "ResolveIncident", broken[0].ID, billing.ResolveIncidentParams{Reason: "receiver fixed"})
		require.NoError(t, err)
		eventually(t, func() bool { return len(endpoint.to(alice.String())) == 2 }, 20*time.Second, 20*time.Millisecond,
			"resolving the incident wakes its notices")
		noticesDelivered(t, a.world)
		for _, job := range customerNoticeJobs(t, a.world) {
			require.Equal(t, rivertype.JobStateCompleted, job.State, "no notice is given up: %v", job.Errors)
		}
	})

	t.Run("OR-J39-S78/a-test-psp-fact-is-published-not-live-and-never-emailed-direct", func(t *testing.T) {
		// An endpoint takes the notice of a fact on a test PSP, marked as
		// Stripe marks a test event: its receiver decides.
		var endpoint *signedEndpoint
		a, p, sub := purchasedMembershipWith(t, 7*24, notificationsEndpoint(t, &endpoint))
		fleet := startFleet(t, a.world)
		key := failedRenewal(t, a, p, sub, func() { runRegistered(t, fleet, "openrails.billing_pass", 2) })
		eventually(t, func() bool { return len(endpoint.changes(key)) == 1 }, 20*time.Second, 20*time.Millisecond, "the failure is published")
		told := noticeContent(t, endpoint.changes(key)[0].Data)
		require.False(t, told.Livemode, "its PSP moves no real money")
		require.Equal(t, "Your payment to Alpha didn't go through", told.Title)

		// A customer told direct is sent nothing of it, then or once the PSP
		// is live: the notice was not.
		mail := &alertMailbox{}
		b, q, other := purchasedMembershipWith(t, 7*24, func(w *world) { w.deps.Email = mail; alphaProfile(w) })
		held, release := heldFleet(t, b.world)
		failedRenewal(t, b, q, other, func() { runRegistered(t, held, "openrails.billing_pass", 2) })
		release.send(t, held)
		require.Empty(t, mail.all(), "a notice not in livemode is never emailed direct")
		liveMoney(t, b.world)
		release.send(t, held)
		require.Empty(t, mail.all())
		for _, job := range customerNoticeJobs(t, b.world) {
			require.Equal(t, rivertype.JobStateCompleted, job.State, "its jobs complete: %v", job.Errors)
		}
	})
}
