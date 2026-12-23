//go:build integration

package critical_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/authkit/keys"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/notify"
	"github.com/open-rails/helpers/notify/webhook"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/notificationinbox"
	riverjobs "github.com/open-rails/openrails/internal/river"
	uinotify "github.com/open-rails/user-intelligence/notify"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
)

// signedEndpoint is a merchant application's User Intelligence producer
// route as OpenRails reaches it over HTTP, answering as User Intelligence
// does: a batch is kept only when its Standard Webhooks signature verifies
// with the endpoint's secret (else 401 invalid_signature) and it arrives on
// the default producer's path. failing answers that many more posts of a
// notice 503, by its key, and down every post; refuse answers 400
// invalid_request, the inbox's refusal of the batch.
type signedEndpoint struct {
	secret string

	mu      sync.Mutex
	failing map[string]int
	down    bool
	// poison answers 503 to every batch naming this recipient.
	poison string
	refuse bool
	// refuseOrigin answers 400 invalid_request to every batch naming this
	// notice.
	refuseOrigin string
	// deny answers every post with this status and error code.
	deny     int
	denyCode string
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
		inboxError(rw, http.StatusUnauthorized, "invalid_signature")
		return
	}
	var batch struct {
		Mutations []endpointChange `json:"mutations"`
	}
	if err := json.Unmarshal(body, &batch); err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	failing, refused := false, false
	for _, m := range batch.Mutations {
		refused = refused || e.refuseOrigin != "" && m.Origin.ID == e.refuseOrigin
		e.tries[m.Origin.ID] = append(e.tries[m.Origin.ID], id)
		if e.failing[m.Origin.ID] > 0 {
			e.failing[m.Origin.ID]--
			failing = true
		}
		failing = failing || e.poison != "" && m.Recipient.ID == e.poison
	}
	switch {
	case e.deny != 0:
		inboxError(rw, e.deny, e.denyCode)
	case failing || e.down:
		http.Error(rw, "unavailable", http.StatusServiceUnavailable)
	case e.refuse || refused:
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusBadRequest)
		_, _ = rw.Write([]byte(`{"error":{"code":"invalid_request","message":"no such user"}}`))
	default:
		e.kept = append(e.kept, batch.Mutations...)
		rw.WriteHeader(http.StatusNoContent)
	}
}

// inboxError answers as User Intelligence's producer route does.
func inboxError(rw http.ResponseWriter, status int, code string) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	_, _ = rw.Write([]byte(`{"error":{"code":"` + code + `","message":"refused"}}`))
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

func (h hostIssuers) Channel(merchant billing.MerchantID) *embedded.NotificationChannel {
	return embedded.Notifications(h.publisher, merchant, h.issuers...)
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

// issuedCustomer is a customer of issuer with the contact its import
// declares, kept when its notices are sent direct.
func issuedCustomer(t *testing.T, a *authorityWorld, name, issuer string) billing.CustomerID {
	t.Helper()
	id := issuerCustomer(t, a, issuer)
	declareContact(t, a.alpha, id, name, name+"@directory.invalid")
	return id
}

// issuerCustomer is a new customer of issuer with no contact: its import
// declares it, and its issuer is fixed before anything else is told of it.
func issuerCustomer(t *testing.T, a *authorityWorld, issuer string) billing.CustomerID {
	t.Helper()
	return issuerCustomerOf(t, a, billing.CustomerID(uuid.New()), issuer)
}

// issuerCustomerOf is issuerCustomer for the subject id.
func issuerCustomerOf(t *testing.T, a *authorityWorld, id billing.CustomerID, issuer string) billing.CustomerID {
	t.Helper()
	res, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: time.Now().UTC(), Customers: []billing.DeclaredCustomer{{Customer: id}}})
	require.NoError(t, err)
	require.Empty(t, res.Reasons)
	_, err = a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" SET issuer = $3 WHERE merchant_id = $1 AND id = $2",
		a.alpha.MerchantID().UUID(), id.UUID(), issuer)
	require.NoError(t, err)
	return id
}

// pushedCustomer is alpha's customer of a new trusted issuer that the
// issuer's application pushed, with email, into alpha's directory in the
// host's AuthKit over SCIM (/directory/scim/v2), as a remote merchant
// application does. OpenRails holds no contact for it.
func pushedCustomer(t *testing.T, a *authorityWorld, email string) billing.CustomerID {
	t.Helper()
	ctx := t.Context()
	issuer := "https://app-" + uuid.NewString() + ".example"
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := keys.SignerFromKey("pushing-app", "", private)
	require.NoError(t, err)
	jwk := keys.PublicJWK(signer.Public(), signer.KID(), signer.Algorithm())
	app, err := a.auth.RemoteApps().Upsert(ctx, iam.SystemIdentity(), a.alphaGroup, iam.RemoteApplication{Issuer: issuer, Enabled: true,
		Mode: iam.RemoteApplicationModeStatic, PublicKeys: []iam.RemoteApplicationKey{{KID: signer.KID(), JWK: &jwk}}})
	require.NoError(t, err)
	role, err := a.auth.Groups().CreateRole(ctx, iam.SystemIdentity(), a.alphaGroup, iam.NewGroupRole{Name: "provisioner",
		Permissions: []iam.Perm{a.merchant.Directory.Read, a.merchant.Directory.Manage}})
	require.NoError(t, err)
	key, err := a.auth.APIKeys().Create(ctx, iam.SystemIdentity(), a.alphaGroup, iam.NewAPIKey{Name: "directory", Role: role.Name, ProvisionsFor: app.ID})
	require.NoError(t, err)
	directory := httptest.NewServer(a.auth.Handler())
	t.Cleanup(directory.Close)
	subject := uuid.New()
	body, err := json.Marshal(map[string]any{"schemas": []string{hostSCIMUserSchema}, "externalId": subject.String(), "userName": "pushed-" + subject.String()[:8],
		"emails": []any{map[string]any{"value": email, "primary": true}}, "active": true})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, directory.URL+hostDirectoryPath+"/Users", strings.NewReader(string(body)))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+key.Secret)
	req.Header.Set("Content-Type", "application/scim+json")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	raw, _ := io.ReadAll(res.Body)
	require.NoError(t, res.Body.Close())
	require.Equal(t, http.StatusCreated, res.StatusCode, string(raw))
	return issuerCustomerOf(t, a, billing.CustomerID(subject), issuer)
}

// latestChanges is each notice's change with the highest sequence, as a
// receiver applies them.
func latestChanges(changes []endpointChange) map[string]endpointChange {
	out := map[string]endpointChange{}
	for _, c := range changes {
		if last, ok := out[c.Origin.ID]; !ok || c.Sequence > last.Sequence {
			out[c.Origin.ID] = c
		}
	}
	return out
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
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox), alphaProfile)
		fleet, held := heldFleet(t, a.world)
		held.send(t, fleet)

		// The purchase's confirmation is told once, under its fact's key.
		started := loggedFacts(t, a.world, "subscription_started")
		require.Len(t, started, 1)
		var receipts []uinotify.Item
		for _, item := range oneTimeNotices(t, inbox, a.alice.ID) {
			if item.Kind == "openrails.subscription_started" {
				receipts = append(receipts, item)
			}
		}
		require.Len(t, receipts, 1, "the subscription's start is published to the host's inbox")
		require.Equal(t, noticeOf(a.alpha, "event:"+strings.TrimPrefix(started[0].ID, "ntf_")), receipts[0].Origin.ID)
		require.Equal(t, "openrails.subscription_started", receipts[0].Kind)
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
		require.Equal(t, ptr(true), told.EmailEligible, "the first failure is eligible for email")
		require.Equal(t, sub.ID.String(), noticeField(t, item.Data, "subscription_id"))
		require.Equal(t, "Membership", noticeField(t, item.Data, "product_name"))
		require.Equal(t, "Alpha", noticeField(t, item.Data, "merchant_name"))
		require.NotEmpty(t, noticeField(t, item.Data, "retries_left"))
	})

	t.Run("OR-J39-S71/an-embedded-engine-publishes-to-the-endpoint-its-merchant-document-names-signed-before-the-hosts-publisher", func(t *testing.T) {
		var inbox *notifypg.Store
		var endpoint *signedEndpoint
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox), notificationsEndpoint(t, &endpoint), alphaProfile)
		gate := &noticeGate{}
		fleet := gatedFleet(t, a.world, gate)
		key := failedRenewal(t, a, p, sub, func() { runRegistered(t, fleet, "openrails.billing_pass", 2) })
		waiting := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, waiting.Dunning)
		require.NotNil(t, waiting.Dunning.NextRetryAt)
		a.clock.advanceTo(*waiting.Dunning.NextRetryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		var update loggedFact
		eventually(t, func() bool {
			updates := loggedFacts(t, a.world, notice.Updated)
			if len(updates) != 1 {
				return false
			}
			update = updates[0]
			return true
		}, 20*time.Second, 20*time.Millisecond, "the retry records an update")
		gate.allow(update.ID)
		eventually(t, func() bool {
			retryNotices(t, fleet, a.world)
			return len(endpoint.changes(key)) == 1
		}, 20*time.Second, 20*time.Millisecond, "the endpoint takes the update first")
		published := endpoint.changes(key)
		require.Len(t, published, 1, "the merchant document's endpoint takes the notice")
		require.Equal(t, "user", published[0].Recipient.Audience)
		require.Equal(t, a.alice.ID, published[0].Recipient.ID, "addressed by the customer's ID")
		require.Equal(t, "openrails.payment_method_failed", published[0].Kind)
		require.True(t, published[0].ActionRequested)
		require.Equal(t, "Your payment to Alpha didn't go through", noticeContent(t, published[0].Data).Title)
		require.Equal(t, "alpha", noticeContent(t, published[0].Data).Brand)
		require.False(t, noticeContent(t, published[0].Data).Livemode, "a fact on a test PSP is published as not live")
		require.Equal(t, update.Sequence, published[0].Sequence)
		assert.Equal(t, ptr(false), noticeContent(t, published[0].Data).EmailEligible, "the signed retry is explicitly ineligible for email")
		failed := loggedFacts(t, a.world, "payment_method_failed")
		require.Len(t, failed, 1)
		gate.allow(failed[0].ID)
		noticesRedelivered(t, fleet, a.world)
		published = endpoint.changes(key)
		require.Len(t, published, 2)
		require.Equal(t, failed[0].Sequence, published[1].Sequence, "the original change carries its earlier sequence")
		require.Equal(t, ptr(true), noticeContent(t, published[1].Data).EmailEligible, "the signed first failure is eligible for email")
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
		// delivered, once, by the same job, each try at the endpoint's next
		// call.
		eventually(t, func() bool {
			callDue(t, a.world)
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
		a.clock.advanceTo(scheduledRenewalRetry(t, a, sub.ID, 1))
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
		lines := messageSale(t, a)
		paidExternally(t, a, erased, lines, "erased-notice")
		paidExternally(t, a, alice, lines, "kept-notice")
		require.Len(t, messageArgs(t, a.world), 2, "each receipt queued its notice")

		// The customer is erased before the notices' jobs run.
		{
			_, err := a.alphaRemote.Customers().Delete(t.Context(), erased)
			require.NoError(t, err)
		}
		fleet := quietFleet(t, a.world)
		noticesDelivered(t, a.world)
		require.Len(t, endpoint.to(alice.String()), 1, "another customer's receipt is told")
		require.Equal(t, "openrails."+receiptEvent, endpoint.to(alice.String())[0].Kind)
		require.NotEmpty(t, endpoint.to(erased.String()), "its erasure withdraws the receipt it was never shown")
		for _, m := range endpoint.to(erased.String()) {
			require.True(t, m.Withdrawn, "an erased customer is published nothing")
		}

		withdrawals := endpoint.to(erased.String())
		paidExternally(t, a, erased, lines, "sale-after-erasure")
		noticesDelivered(t, a.world)
		require.Len(t, endpoint.to(erased.String()), len(withdrawals), "the first sale after erasure publishes nothing")

		erasure := loggedFacts(t, a.world, erasedEvent)
		require.Len(t, erasure, 1)
		a.clock.advanceTo(time.UnixMicro(erasure[0].Sequence).Add(91 * 24 * time.Hour))
		runRegistered(t, fleet, riverjobs.KindCleanupExpiredData, 1)
		require.Empty(t, loggedFacts(t, a.world, erasedEvent), "cleanup pruned the erasure event")

		paidExternally(t, a, erased, lines, "sale-after-prune")
		paidExternally(t, a, alice, lines, "control-sale-after-prune")
		noticesDelivered(t, a.world)
		require.Len(t, endpoint.to(alice.String()), 2, "the control customer's new receipt is told once")
		require.Len(t, endpoint.to(erased.String()), len(withdrawals), "the second sale after erasure publishes nothing after cleanup")
	})

	t.Run("OR-J39-S89/an-erasure-withdraws-at-its-endpoint-every-notice-the-customers-facts-made", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, p, sub := purchasedMembershipWith(t, 7*24, notificationsEndpoint(t, &endpoint))
		fleet := startFleet(t, a.world)
		key := failedRenewal(t, a, p, sub, func() { runRegistered(t, fleet, "openrails.billing_pass", 2) })
		other := keptCustomer(t, a, "kept-notices")
		paidExternally(t, a, other, messageSale(t, a), "kept-notice")
		noticesDelivered(t, a.world)
		alice := a.alice.ID
		shown := latestChanges(endpoint.to(alice))
		require.Contains(t, shown, key)
		require.False(t, shown[key].Withdrawn, "its payment notice is shown")
		require.Greater(t, len(shown), 1, "with its purchase's notices")
		require.Len(t, endpoint.to(other.String()), 1)

		// Customer support erases the customer.
		{
			_, err := a.alphaRemote.Customers().Delete(t.Context(), customerOf(a.alice))
			require.NoError(t, err)
		}
		noticesDelivered(t, a.world)
		erasure := loggedFacts(t, a.world, erasedEvent)
		require.Len(t, erasure, 1)
		after := latestChanges(endpoint.to(alice))
		for id := range shown {
			require.True(t, after[id].Withdrawn, "notice %s is withdrawn", id)
			require.Equal(t, erasure[0].Sequence, after[id].Sequence, "by the erasure, past every change of it")
		}
		for _, m := range endpoint.to(alice) {
			require.True(t, m.Withdrawn || m.Sequence < erasure[0].Sequence, "nothing is published past the erasure")
		}
		require.Len(t, endpoint.to(other.String()), 1, "another customer's notices stay")
	})

	t.Run("OR-J39-S90/an-erasure-leaves-the-hosts-inbox-nothing-of-the-customers-notices", func(t *testing.T) {
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
		fleet := startFleet(t, a.world)
		failedRenewal(t, a, p, sub, func() { runRegistered(t, fleet, "openrails.billing_pass", 2) })
		noticesDelivered(t, a.world)
		require.NotEmpty(t, accountNotices(t, inbox, a.alice.ID), "its payment notice is shown")
		require.NotEmpty(t, oneTimeNotices(t, inbox, a.alice.ID), "and its purchase's")

		{
			_, err := a.alpha.Customers().Delete(t.Context(), customerOf(a.alice))
			require.NoError(t, err, "the host's own erasure, in process")
		}
		noticesDelivered(t, a.world)
		require.Empty(t, accountNotices(t, inbox, a.alice.ID))
		require.Empty(t, oneTimeNotices(t, inbox, a.alice.ID))
		var content int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema + "_inbox", "notifications"}.Sanitize()+
			" WHERE recipient = $1::uuid AND (NOT withdrawn OR kind <> '' OR data <> '{}'::jsonb)", a.alice.ID).Scan(&content))
		require.Zero(t, content, "the inbox keeps of them only each notice's withdrawal fence")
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
		stray := &strayPublisher{}
		var atOne, atTwo *signedEndpoint
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			atOne, atTwo = issuerEndpoint(t, w, one), issuerEndpoint(t, w, two)
			// The first host's own channel takes its users and the first
			// issuer's; the document's endpoints come before it.
			w.deps.Notifications = hostIssuers{publisher: stray, issuers: []string{one}}
		})
		// The second host runs an engine on the same merchant and queue, its
		// channel taking the second issuer's customers.
		set := newReplicaSet(t, a.world, 2, func(_ int, _ *embedded.Config, deps *embedded.Deps) {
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
				return len(atOne.to(customers[one].String())) == n && len(atTwo.to(customers[two].String())) == n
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

	t.Run("OR-J39-S77/a-misconfigured-endpoint-raises-its-incident-at-once-and-its-fix-delivers-its-notices", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &endpoint))
		endpoint.set(func(e *signedEndpoint) { e.deny, e.denyCode = http.StatusForbidden, "forbidden" })
		alice := customerOf(a.alice)
		lines := messageSale(t, a)
		paidExternally(t, a, alice, lines, "broken-one")
		paidExternally(t, a, alice, lines, "broken-two")
		fleet := startFleet(t, a.world)
		var broken []billing.Incident
		eventually(t, func() bool {
			broken = incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", "")
			return len(broken) == 1
		}, 20*time.Second, 20*time.Millisecond, "a refused credential raises the destination's incident at once")
		require.True(t, broken[0].NeedsPerson)
		require.Equal(t, "default", broken[0].ItemKey)
		require.Contains(t, deref(broken[0].Action), "the endpoint answered HTTP 403 forbidden", "the incident says what the endpoint answered")
		for _, job := range waitingNotices(t, a.world, 2) {
			require.Less(t, job.ScheduledAt.Sub(riverNow(fleet)), time.Hour+time.Minute, "each waits for the endpoint's next call, within the hour")
		}
		calls := endpoint.calls()
		holds(t, func() bool { return endpoint.calls() == calls }, time.Second, 50*time.Millisecond, "a waiting notice does not call it")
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

	t.Run("OR-J39-S99/retiring-an-issuer-endpoint-clears-its-incident-and-delivers-at-the-default", func(t *testing.T) {
		const issuer = "https://one.example"
		var fallback, retired *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &fallback), func(w *world) {
			w.deps.UserInfo = nil
			retired = issuerEndpoint(t, w, issuer)
		})
		retired.set(func(e *signedEndpoint) { e.deny = http.StatusNotFound })
		customer := issuedCustomer(t, a, "retired-route", issuer)
		paidExternally(t, a, customer, messageSale(t, a), "retired-route")
		fleet := startFleet(t, a.world)
		eventually(t, func() bool {
			return noticeCircuits(t, a.world) == 1 && len(customerNoticeJobs(t, a.world, rivertype.JobStateScheduled)) == 1
		}, 20*time.Second, 20*time.Millisecond, "the notice waits behind the issuer's circuit")
		broken := incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", billing.IncidentOpen)
		require.Len(t, broken, 1)
		require.Equal(t, "issuer:"+issuer, broken[0].ItemKey)
		require.Empty(t, fallback.to(customer.String()))
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		require.NoError(t, fleet.Stop(ctx))

		set := newReplicaSet(t, a.world, 2, func(_ int, cfg *embedded.Config, _ *embedded.Deps) {
			m := cfgMerchant(*cfg, "alpha")
			n := *m.Notifications
			n.Issuers = nil
			m.Notifications = &n
			setCfgMerchant(cfg, "alpha", m)
		})
		second := set.replicas[1]
		second.river = engineRiver(t, second.engine, billingWorkers(2))
		second.river.PeriodicJobs().Clear()
		require.NoError(t, second.engine.Start(t.Context()))
		mid := a.alpha.MerchantID()
		_, err := engine.Graph(second.engine).Runtime.MerchantConfig.Reload(merchant.WithID(t.Context(), mid), mid)
		require.NoError(t, err)
		eventually(t, func() bool {
			return len(fallback.to(customer.String())) == 1
		}, 20*time.Second, 20*time.Millisecond, "the default delivers the waiting notice")
		noticesDelivered(t, a.world)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", billing.IncidentOpen))
	})

	t.Run("OR-J39-S78/a-test-psp-fact-stays-not-live-after-its-psp-goes-live-and-is-never-emailed-direct", func(t *testing.T) {
		// An endpoint takes the notice of a fact on a test PSP, marked as
		// Stripe marks a test event, even when the PSP is live by the time
		// its job runs: its receiver decides.
		var endpoint *signedEndpoint
		a, p, sub := purchasedMembershipWith(t, 7*24, notificationsEndpoint(t, &endpoint))
		fleet, held := heldFleet(t, a.world)
		key := failedRenewal(t, a, p, sub, func() { runRegistered(t, fleet, "openrails.billing_pass", 2) })
		pspsGoLive(t, a.world)
		held.send(t, fleet)
		require.Len(t, endpoint.changes(key), 1, "the failure is published")
		told := noticeContent(t, endpoint.changes(key)[0].Data)
		require.False(t, told.Livemode, "its PSP moved no real money when the fact was recorded")
		require.Equal(t, "Your payment to Alpha didn't go through", told.Title)
		for _, args := range messageArgs(t, a.world) {
			require.False(t, args.Livemode, "the job carries the livemode of its fact's time")
		}

		// A customer told via User Intelligence DirectEmail is sent nothing of
		// a livemode=false notice, even if its PSP went live before the job ran.
		mail := &alertMailbox{}
		b, q, other := purchasedMembershipWith(t, 7*24, withDirectEmail(t, mail), alphaProfile)
		heldB, releaseB := heldFleet(t, b.world)
		failedRenewal(t, b, q, other, func() { runRegistered(t, heldB, "openrails.billing_pass", 2) })
		pspsGoLive(t, b.world)
		releaseB.send(t, heldB)
		require.Empty(t, mail.all(), "a notice not in livemode is never emailed direct")
		for _, job := range customerNoticeJobs(t, b.world) {
			require.Equal(t, rivertype.JobStateCompleted, job.State, "its jobs complete: %v", job.Errors)
		}
	})

	t.Run("OR-J39-S79/one-notice-probes-a-failing-endpoint-and-its-success-wakes-the-rest", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &endpoint))
		endpoint.set(func(e *signedEndpoint) { e.down = true })
		alice := customerOf(a.alice)
		lines := messageSale(t, a)
		for i := range 3 {
			paidExternally(t, a, alice, lines, fmt.Sprintf("circuit-%d", i))
		}
		fleet := startFleet(t, a.world)
		waiting := waitingNotices(t, a.world, 3)
		for _, job := range waiting {
			require.Less(t, job.ScheduledAt.Sub(riverNow(fleet)), time.Hour+time.Minute,
				"a waiting notice sleeps until the endpoint's next call, within the hour, so a wake it misses costs it an hour at most")
		}
		calls := endpoint.calls()
		holds(t, func() bool { return endpoint.calls() == calls }, time.Second, 50*time.Millisecond, "no notice calls the endpoint before its next call")
		require.Empty(t, incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", ""), "an endpoint failing for less than a day raises nothing")

		// The endpoint is back: the next call, by one notice, succeeds and
		// wakes the rest.
		endpoint.set(func(e *signedEndpoint) { e.down = false })
		callDue(t, a.world)
		_, err := fleet.JobRetry(t.Context(), waiting[0].ID)
		require.NoError(t, err)
		eventually(t, func() bool { return len(endpoint.to(alice.String())) == 3 }, 20*time.Second, 20*time.Millisecond,
			"the next call's success wakes the notices that waited")
		noticesDelivered(t, a.world)
		require.Len(t, endpoint.to(alice.String()), 3, "each delivered once")
		require.Zero(t, noticeCircuits(t, a.world), "the circuit closed")
	})

	t.Run("OR-J39-S80/dismissing-an-endpoints-incident-parks-no-notice", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &endpoint))
		endpoint.set(func(e *signedEndpoint) { e.deny, e.denyCode = http.StatusForbidden, "forbidden" })
		alice := customerOf(a.alice)
		lines := messageSale(t, a)
		paidExternally(t, a, alice, lines, "dismissed-one")
		fleet := startFleet(t, a.world)
		var broken []billing.Incident
		eventually(t, func() bool {
			broken = incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", "")
			return len(broken) == 1
		}, 20*time.Second, 20*time.Millisecond, "the refused credential raises the destination's incident")
		waitingNotices(t, a.world, 1)

		// The receiver is fixed and staff accept the incident: its notice
		// goes, and a later notice goes at once.
		endpoint.set(func(e *signedEndpoint) { e.deny = 0 })
		_, err := invoke[*billing.Incident](t.Context(), a.alphaRemote, "DismissIncident", broken[0].ID, billing.DismissIncidentParams{Reason: "the receiver is fixed"})
		require.NoError(t, err)
		eventually(t, func() bool {
			retryNotices(t, fleet, a.world)
			return len(endpoint.to(alice.String())) == 1
		}, 20*time.Second, 100*time.Millisecond, "a dismissed incident holds back no notice")
		paidExternally(t, a, alice, lines, "dismissed-two")
		eventually(t, func() bool { return len(endpoint.to(alice.String())) == 2 }, 20*time.Second, 20*time.Millisecond,
			"a notice after it goes at once")
		noticesDelivered(t, a.world)
	})

	t.Run("OR-J39-S81/a-retryable-refusal-backs-off-and-raises-its-incident-only-after-a-day", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &endpoint))
		// User Intelligence's answer to a skewed clock, which the sender retries.
		endpoint.set(func(e *signedEndpoint) { e.deny, e.denyCode = http.StatusUnauthorized, "stale_timestamp" })
		alice := customerOf(a.alice)
		paidExternally(t, a, alice, messageSale(t, a), "stale-timestamp")
		fleet := startFleet(t, a.world)
		probe := waitingNotices(t, a.world, 1)[0]
		require.Less(t, probe.ScheduledAt.Sub(riverNow(fleet)), time.Hour, "it is tried again within the hour, not parked")
		holds(t, func() bool { return len(incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", "")) == 0 }, time.Second, 50*time.Millisecond,
			"a retryable answer raises nothing at once")

		// A day of failures raises it. The circuit judges its age on the
		// database's clock, so its opening is moved back a day.
		_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "notice_circuits"}.Sanitize()+
			" SET opened_at = opened_at - interval '25 hours' WHERE merchant_id = $1", a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		callDue(t, a.world)
		_, err = fleet.JobRetry(t.Context(), probe.ID)
		require.NoError(t, err)
		var late []billing.Incident
		eventually(t, func() bool {
			late = incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", "")
			return len(late) == 1
		}, 20*time.Second, 20*time.Millisecond, "an endpoint failing for a day raises its incident")
		require.Contains(t, deref(late[0].Action), "has failed for a day")
		require.Contains(t, deref(late[0].Action), "the endpoint answered HTTP 401 stale_timestamp")

		// It takes the notice again: delivered, and the incident's item clears.
		endpoint.set(func(e *signedEndpoint) { e.deny = 0 })
		probe = waitingNotices(t, a.world, 1)[0]
		callDue(t, a.world)
		_, err = fleet.JobRetry(t.Context(), probe.ID)
		require.NoError(t, err)
		eventually(t, func() bool { return len(endpoint.to(alice.String())) == 1 }, 20*time.Second, 20*time.Millisecond, "delivered")
		eventually(t, func() bool {
			return len(incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", billing.IncidentResolved)) == 1
		}, 20*time.Second, 20*time.Millisecond, "the incident resolves with its delivery")
	})

	t.Run("OR-J39-S82/a-directory-outage-holds-a-direct-message-until-the-directory-answers", func(t *testing.T) {
		directory := &switchedDirectory{}
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail), func(w *world) {
			directory.Lookup = w.deps.UserInfo
			w.deps.UserInfo = directory
		})
		paidExternally(t, a, customerOf(a.alice), messageSale(t, a), "directory-outage")
		directory.down.Store(true)
		fleet := startFleet(t, a.world)
		// It is tried past the attempts a failed send has, and never given up.
		for range notice.Attempts + 2 {
			var job *rivertype.JobRow
			eventually(t, func() bool {
				jobs := customerNoticeJobs(t, a.world)
				require.Len(t, jobs, 1)
				job = jobs[0]
				return job.State == rivertype.JobStateScheduled || job.State == rivertype.JobStateRetryable || job.State == rivertype.JobStateDiscarded
			}, 20*time.Second, 20*time.Millisecond, "the notice waits")
			require.Equal(t, rivertype.JobStateScheduled, job.State, "held, not retried against its attempts: %v", job.Errors)
			_, err := fleet.JobRetry(t.Context(), job.ID)
			require.NoError(t, err)
		}
		require.Empty(t, mail.all())

		directory.down.Store(false)
		callDue(t, a.world)
		retryNotices(t, fleet, a.world)
		eventually(t, func() bool { return len(mail.to(a.alice.Email)) == 1 }, 20*time.Second, 20*time.Millisecond,
			"once the directory answers, the message is sent")
		noticesDelivered(t, a.world)
		require.Len(t, mail.all(), 1, "once")
	})

	t.Run("OR-J39-S83/an-endpoints-new-configuration-wakes-its-waiting-notices-on-a-replica-that-held-nothing-before", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &endpoint))
		// The receiver rotated its signing secret; the merchant's document
		// still names the old one.
		rotated := webhook.NewSecret()
		endpoint.set(func(e *signedEndpoint) { e.secret = rotated })
		alice := customerOf(a.alice)
		lines := messageSale(t, a)
		paidExternally(t, a, alice, lines, "rotated-one")
		paidExternally(t, a, alice, lines, "rotated-two")
		fleet := startFleet(t, a.world)
		waitingNotices(t, a.world, 2)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		require.NoError(t, fleet.Stop(ctx))

		// Another process starts on the merchant's new document, the secret
		// rotated, having served none before; its load wakes the notices.
		set := newReplicaSet(t, a.world, 2, func(_ int, cfg *embedded.Config, _ *embedded.Deps) {
			m := cfgMerchant(*cfg, "alpha")
			n := *m.Notifications
			n.Secrets.SigningSecret = rotated
			m.Notifications = &n
			setCfgMerchant(cfg, "alpha", m)
		})
		second := set.replicas[1]
		second.river = engineRiver(t, second.engine, billingWorkers(2))
		second.river.PeriodicJobs().Clear()
		require.NoError(t, second.engine.Start(t.Context()))
		mid := a.alpha.MerchantID()
		_, err := engine.Graph(second.engine).Runtime.MerchantConfig.Reload(merchant.WithID(t.Context(), mid), mid)
		require.NoError(t, err)
		eventually(t, func() bool { return len(endpoint.to(alice.String())) == 2 }, 20*time.Second, 20*time.Millisecond,
			"both notices are tried at the new configuration")
		noticesDelivered(t, a.world)
		require.Zero(t, noticeCircuits(t, a.world))
	})

	t.Run("OR-J39-S84/a-published-notice-names-its-customer-by-id-and-reads-no-contact", func(t *testing.T) {
		directory := &switchedDirectory{}
		var endpoint *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &endpoint), func(w *world) {
			directory.Lookup = w.deps.UserInfo
			w.deps.UserInfo = directory
		})
		alice := customerOf(a.alice)
		paidExternally(t, a, alice, messageSale(t, a), "no-contact")
		// Any contact lookup now fails: a publication makes none.
		directory.down.Store(true)
		startFleet(t, a.world)
		noticesDelivered(t, a.world)
		published := endpoint.to(alice.String())
		require.Len(t, published, 1)
		require.Equal(t, alice.String(), published[0].Recipient.ID, "addressed by the customer's id")
		told := noticeContent(t, published[0].Data)
		require.Equal(t, "Your receipt from Alpha", told.Title)
		require.False(t, strings.HasPrefix(told.Body, "Hi "), "the receiver greets the customer from its own contacts: %q", told.Body)
		require.Empty(t, noticeField(t, published[0].Data, "customer_name"))
		require.NotContains(t, string(published[0].Data), a.alice.Email)
	})

	t.Run("OR-J39-S85/a-notice-its-endpoint-keeps-failing-holds-back-no-other", func(t *testing.T) {
		// The receiver fails every batch naming Bob: a payload of his it
		// cannot take, whatever the endpoint's health.
		var endpoint *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &endpoint))
		bob := keptCustomer(t, a, "poison-bob")
		endpoint.set(func(e *signedEndpoint) { e.poison = bob.String() })
		lines := messageSale(t, a)
		paidExternally(t, a, bob, lines, "poison")
		fleet := startFleet(t, a.world)
		waitingNotices(t, a.world, 1)

		// Alice's notices come after the circuit opened on Bob's: the next
		// call is due, and Bob's notice, which called last, lets them go first.
		alice := customerOf(a.alice)
		paidExternally(t, a, alice, lines, "behind-poison-one")
		paidExternally(t, a, alice, lines, "behind-poison-two")
		eventually(t, func() bool {
			_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "notice_circuits"}.Sanitize()+
				" SET next_call_at = now() WHERE merchant_id = $1", a.alpha.MerchantID().UUID())
			require.NoError(t, err)
			retryNotices(t, fleet, a.world)
			return len(endpoint.to(alice.String())) == 2
		}, 30*time.Second, 200*time.Millisecond, "another customer's notices are delivered past the one that fails")
		require.Empty(t, endpoint.to(bob.String()))
		for _, job := range customerNoticeJobs(t, a.world) {
			require.NotContains(t, []rivertype.JobState{rivertype.JobStateCancelled, rivertype.JobStateDiscarded}, job.State,
				"the failing notice waits, never given up: %v", job.Errors)
		}
	})

	t.Run("OR-J39-S86/a-notice-held-a-day-raises-its-own-item-which-clears-when-it-is-sent", func(t *testing.T) {
		directory := &switchedDirectory{}
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail), func(w *world) {
			directory.Lookup = w.deps.UserInfo
			w.deps.UserInfo = directory
		})
		paidExternally(t, a, customerOf(a.alice), messageSale(t, a), "held-a-day")
		args, service := messageJob(t, a)
		directory.down.Store(true)
		require.Error(t, service.Deliver(t.Context(), args), "held while the directory is down")
		require.Empty(t, incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", ""), "not raised before a day")

		// A day later it is still held: its own item says why.
		callDue(t, a.world)
		agedFact(t, a.world, args.EventID, messages.HeldLate+time.Hour)
		require.Error(t, service.Deliver(t.Context(), args))
		held := incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", "")
		require.Len(t, held, 1)
		require.Equal(t, args.EventID, held[0].ItemKey, "the item names the notice's fact")

		// The directory answers: the message is sent and the item clears.
		directory.down.Store(false)
		callDue(t, a.world)
		require.NoError(t, service.Deliver(t.Context(), args))
		eventually(t, func() bool { return len(mail.to(a.alice.Email)) == 1 }, 20*time.Second, 20*time.Millisecond)
		eventually(t, func() bool {
			return len(incidentsOf(t, a.alpha, incidents.NoticesEndpoint, "", billing.IncidentResolved)) == 1
		},
			20*time.Second, 20*time.Millisecond, "its item clears, and the incident with it")
	})

	t.Run("OR-J39-S88/the-built-in-notifier-reaches-a-customer-through-the-hosts-lookup-by-its-issuer", func(t *testing.T) {
		mail := &alertMailbox{}
		var a *authorityWorld
		a, _ = newPaymentWorld(t, withDirectEmail(t, mail, withDirectEmailContacts(message.ContactsFunc(func(ctx context.Context, scope message.Scope, ids []string) (map[string]message.Recipient, error) {
			out, err := a.auth.Contacts().Recipients(ctx, scope, ids)
			if err != nil {
				return nil, err
			}
			// Look up pushed customers under their issuer in AuthKit.
			if len(out) < len(ids) {
				mid, perr := billing.ParseMerchantID(scope.Tenant)
				if perr == nil {
					for _, id := range ids {
						if _, ok := out[id]; ok {
							continue
						}
						var iss *string
						if qerr := a.pool.QueryRow(ctx, "SELECT issuer FROM "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2", mid.UUID(), id).Scan(&iss); qerr == nil && iss != nil && *iss != "" {
							if found, ferr := a.auth.Contacts().Recipients(ctx, message.Scope{Tenant: scope.Tenant, Issuer: *iss}, []string{id}); ferr == nil {
								if r, ok := found[id]; ok {
									out[id] = r
								}
							}
						}
					}
				}
			}
			return out, nil
		}))))
		// The merchant's application pushed its customer into the host's
		// AuthKit; Alice is the host's own. Neither is copied into OpenRails.
		pushed, alice := pushedCustomer(t, a, "pushed-dana@app.invalid"), customerOf(a.alice)
		lines := messageSale(t, a)
		paidExternally(t, a, pushed, lines, "pushed-receipt")
		paidExternally(t, a, alice, lines, "native-receipt")
		startFleet(t, a.world)
		messageJobsSettled(t, a.world, 2)
		eventually(t, func() bool {
			return len(mail.to("pushed-dana@app.invalid")) == 1 && len(mail.to(a.alice.Email)) == 1
		}, 20*time.Second, 20*time.Millisecond, "both pushed and native customers are emailed")
		require.Len(t, mail.all(), 2)
		require.Empty(t, notifierContacts(t, a.pool, a.schema, a.alpha.MerchantID()), "nothing is copied")
	})

	t.Run("OR-J39-S87/replicas-on-two-configurations-keep-one-circuit-and-its-age", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		mid := a.alpha.MerchantID()
		ctx := merchant.WithID(t.Context(), mid)
		q := engine.Graph(a.engine).Runtime.DB.Gen(ctx)
		older, newer := "digest-older", "digest-newer"
		open := func(digest *string, probe string) gen.OpenNoticeCircuitRow {
			t.Helper()
			row, err := q.OpenNoticeCircuit(ctx, gen.OpenNoticeCircuitParams{MerchantID: mid.UUID(), Endpoint: "default", Digest: digest, Probe: probe,
				FirstSeconds: notificationinbox.FirstRetry.Seconds(), CapSeconds: notificationinbox.RetryCap.Seconds(), LateSeconds: notificationinbox.CircuitLate.Seconds()})
			require.NoError(t, err)
			return row
		}
		// A replica on the older configuration has failed for a day.
		open(&older, "ntf_one")
		_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "notice_circuits"}.Sanitize()+
			" SET opened_at = opened_at - interval '25 hours' WHERE merchant_id = $1", mid.UUID())
		require.NoError(t, err)

		// One on the newer fails too: the circuit keeps its age, so it is late.
		require.True(t, open(&newer, "ntf_two").Late, "a configuration flip keeps the day the incident counts")

		// The older replica's call succeeds: it closes no circuit of the
		// newer configuration; the newer's success does.
		closed, err := q.CloseNoticeCircuit(ctx, gen.CloseNoticeCircuitParams{MerchantID: mid.UUID(), Endpoint: "default", Digest: &older})
		require.NoError(t, err)
		require.Zero(t, closed)
		require.Equal(t, 1, noticeCircuits(t, a.world))
		closed, err = q.CloseNoticeCircuit(ctx, gen.CloseNoticeCircuitParams{MerchantID: mid.UUID(), Endpoint: "default", Digest: &newer})
		require.NoError(t, err)
		require.EqualValues(t, 1, closed)
	})
}

// waitingNotices waits until n of alpha's notice jobs wait, scheduled,
// behind its default endpoint's open circuit, and returns them.
func waitingNotices(t *testing.T, w *world, n int) []*rivertype.JobRow {
	t.Helper()
	var jobs []*rivertype.JobRow
	eventually(t, func() bool {
		var open bool
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM "+pgx.Identifier{w.schema, "notice_circuits"}.Sanitize()+
			" WHERE merchant_id = $1 AND endpoint = 'default')", w.alpha.MerchantID().UUID()).Scan(&open))
		jobs = customerNoticeJobs(t, w, rivertype.JobStateScheduled)
		return open && len(jobs) == n
	}, 20*time.Second, 20*time.Millisecond, "the notices wait behind the endpoint's circuit")
	return jobs
}

// callDue makes alpha's circuits' next call due, as their backoff passing
// would: any notice may take it, the one that called last too.
func callDue(t *testing.T, w *world) {
	t.Helper()
	// The circuits judge on the database's clock.
	_, err := w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "notice_circuits"}.Sanitize()+
		" SET next_call_at = now() - interval '1 hour' WHERE merchant_id = $1", w.alpha.MerchantID().UUID())
	require.NoError(t, err)
}

// noticeCircuits counts alpha's open notice circuits.
func noticeCircuits(t *testing.T, w *world) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "notice_circuits"}.Sanitize()+
		" WHERE merchant_id = $1", w.alpha.MerchantID().UUID()).Scan(&n))
	return n
}

// calls counts the posts the endpoint was sent.
func (e *signedEndpoint) calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := e.unsigned
	for _, tries := range e.tries {
		n += len(tries)
	}
	return n
}
