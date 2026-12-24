//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/helpers/notify"
	"github.com/open-rails/helpers/notify/webhook"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/custodians/basistheory"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/open-rails/user-intelligence/inbox"
	uinotify "github.com/open-rails/user-intelligence/notify"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
	"github.com/open-rails/user-intelligence/outbox"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// accountInbox is the host's inbox in process, User Intelligence's store.
func accountInbox(t *testing.T, destination **notifypg.Store) func(*world) {
	t.Helper()
	return func(w *world) {
		schema := inboxSchema(t, w)
		var err error
		*destination, err = notifypg.New(w.pool, notifypg.Config{Schema: schema, Scope: "accounts"})
		require.NoError(t, err)
		w.deps.Notifications = inboxChannels{store: *destination}
	}
}

func inboxSchema(t *testing.T, w *world) string {
	t.Helper()
	schema := w.schema + "_inbox"
	_, err := w.pool.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		require.NoError(t, err)
	})
	require.NoError(t, notifypg.Migrate(t.Context(), w.pool, schema))
	return schema
}

// inboxChannels is the host's inbox in process (User Intelligence), each
// merchant its own producer, operators told of its incidents.
// Host/client authorization is the host's to test.
type inboxChannels struct {
	store     *notifypg.Store
	operators []string
}

func (c inboxChannels) Channel(merchant billing.MerchantID) *embedded.NotificationChannel {
	p, err := c.store.Publisher(uinotify.Producer{Origin: uinotify.OriginScope{System: "openrails", Scope: merchant.String()}, Visibility: uinotify.VisibilityTenant})
	if err != nil {
		return nil
	}
	ops := c.operators
	return &embedded.NotificationChannel{
		Merchant:  merchant,
		Publisher: p,
		Issuers:   []string{authtest.Issuer},
		Operators: func(context.Context) ([]string, error) { return ops, nil },
	}
}

// operatorInbox is the host's inbox in process with one operator, an inbox
// user told of every merchant's incidents.
type operatorInbox struct {
	store    *notifypg.Store
	operator string
}

func withOperatorInbox(t *testing.T, box **operatorInbox) func(*world) {
	t.Helper()
	return func(w *world) {
		store, err := notifypg.New(w.pool, notifypg.Config{Schema: inboxSchema(t, w), Scope: "accounts"})
		require.NoError(t, err)
		*box = &operatorInbox{store: store, operator: uuid.NewString()}
		w.deps.Notifications = inboxChannels{store: store, operators: []string{(*box).operator}}
	}
}

// notices are the operator's notices: published and not withdrawn.
func (b *operatorInbox) notices(t *testing.T) []uinotify.Item {
	t.Helper()
	return accountNotices(t, b.store, b.operator)
}

type changingOperatorChannel struct {
	atomic.Pointer[embedded.NotificationChannel]
}

func (c *changingOperatorChannel) Channel(merchant billing.MerchantID) *embedded.NotificationChannel {
	return c.Load().Channel(merchant)
}

// incidentNoticesDelivered waits until every incident notice job queued so
// far has completed. A cancelled or discarded job is a failure.
func incidentNoticesDelivered(t *testing.T, w *world) {
	t.Helper()
	client, err := river.NewClient(riverpgxv5.New(w.pool), &river.Config{Schema: w.schema + "_river"})
	require.NoError(t, err)
	eventually(t, func() bool {
		jobs, err := client.JobList(t.Context(), river.NewJobListParams().Kinds(incidents.NoticeKind).First(200))
		require.NoError(t, err)
		for _, job := range jobs.Jobs {
			require.NotContains(t, []rivertype.JobState{rivertype.JobStateCancelled, rivertype.JobStateDiscarded}, job.State, "incident notice job %d: %v", job.ID, job.Errors)
			if job.State != rivertype.JobStateCompleted {
				return false
			}
		}
		return true
	}, 30*time.Second, 20*time.Millisecond, "every incident notice job completes")
}

// remoteInbox is a User Intelligence inbox in another process: its producer
// route, signed per Standard Webhooks, named as alpha's notice endpoint in its
// merchant document.
type remoteInbox struct {
	store *notifypg.Store
}

func httpInbox(t *testing.T, box **remoteInbox) func(*world) {
	t.Helper()
	return func(w *world) {
		schema := inboxSchema(t, w)
		secret := webhook.NewSecret()
		in, err := inbox.New(inbox.Config{Pool: w.pool, Schema: schema, Producers: []inbox.Producer{{Name: "billing",
			Origin: uinotify.OriginScope{System: "openrails", Scope: "alpha"}, Visibility: uinotify.VisibilityTenant,
			Webhook: &inbox.Webhook{Scope: "accounts", Secrets: []string{secret}}}}})
		require.NoError(t, err)
		b := &remoteInbox{}
		b.store, err = notifypg.New(w.pool, notifypg.Config{Schema: schema, Scope: "accounts"})
		require.NoError(t, err)
		routes := in.Handler(func(*http.Request) (inbox.Viewer, error) { return inbox.Viewer{}, inbox.ErrUnauthenticated })
		server := httptest.NewServer(routes)
		t.Cleanup(server.Close)
		m := cfgMerchant(w.cfg, "alpha")
		m.Notifications = &billing.NotificationsConfig{URL: server.URL, Producer: "billing", Secrets: billing.NotificationsSecrets{SigningSecret: secret}}
		setCfgMerchant(&w.cfg, "alpha", m)
		*box = b
	}
}

// customerNoticeJobs lists the world's notice jobs in states, all when none.
func customerNoticeJobs(t *testing.T, w *world, states ...rivertype.JobState) []*rivertype.JobRow {
	t.Helper()
	params := river.NewJobListParams().Kinds("openrails.customer_notice").First(200)
	if len(states) > 0 {
		params = params.States(states...)
	}
	client, err := river.NewClient(riverpgxv5.New(w.pool), &river.Config{Schema: w.schema + "_river"})
	require.NoError(t, err)
	jobs, err := client.JobList(t.Context(), params)
	require.NoError(t, err)
	return jobs.Jobs
}

// snoozed reports whether job has been held: River gives a snooze back its
// attempt and counts it in the job's metadata.
func snoozed(job *rivertype.JobRow) bool {
	var meta struct {
		Snoozes int `json:"snoozes"`
	}
	return job.State == rivertype.JobStateScheduled && json.Unmarshal(job.Metadata, &meta) == nil && meta.Snoozes > 0
}

// noticesDelivered waits until every notice job queued so far has completed,
// so a scenario reads the inbox as its committed facts left it. A cancelled
// or discarded job is a failure, not a delivery.
func noticesDelivered(t *testing.T, w *world) {
	t.Helper()
	eventually(t, func() bool {
		for _, job := range customerNoticeJobs(t, w) {
			require.NotContains(t, []rivertype.JobState{rivertype.JobStateCancelled, rivertype.JobStateDiscarded}, job.State, "notice job %d: %v", job.ID, job.Errors)
			if job.State != rivertype.JobStateCompleted {
				return false
			}
		}
		return true
	}, 30*time.Second, 20*time.Millisecond, "every notice job completes")
}

// stripeDecline is Stripe failing the Stripe membership's renewal, announced
// by its webhook; the converge it wakes moves the subscription into the
// provider's dunning.
func stripeDecline(t *testing.T, a *authorityWorld, accounts *stripeAccounts, fleet *river.Client[pgx.Tx], sub *billing.Subscription) {
	t.Helper()
	old, remote := accounts.accounts["sk_test_old"].core, *sub.RailSubscriptionID
	oldAccountEvent(t, a, "evt_declined", "invoice.payment_failed", old.RenewSubscription(remote, false))
	settle(t, fleet, kindConverge)
	subscriptionState(t, a, sub.ID, "past_due")
}

// stripeCollects is Stripe's retry collecting that renewal, announced by its
// webhook: the subscription is active again.
func stripeCollects(t *testing.T, a *authorityWorld, accounts *stripeAccounts, fleet *river.Client[pgx.Tx], sub *billing.Subscription) {
	t.Helper()
	old, remote := accounts.accounts["sk_test_old"].core, *sub.RailSubscriptionID
	oldAccountEvent(t, a, "evt_collected", "invoice.paid", old.CollectRetry(remote))
	settle(t, fleet, kindConverge)
	subscriptionState(t, a, sub.ID, "active")
}

// stripeCardUpdated is Stripe's card updater giving the membership's card
// another brand: OpenRails reads the card from Stripe, and the members it
// pays are asked to act. The card is read first as it stands.
func stripeCardUpdated(t *testing.T, a *authorityWorld, accounts *stripeAccounts, sub *billing.Subscription, brand, last4 string) {
	t.Helper()
	old := accounts.accounts["sk_test_old"].core
	remote := old.Subscription(*sub.RailSubscriptionID)
	pm, customer := remote["default_payment_method"].(string), remote["customer"].(string)
	method := stripemock.Object{"id": pm, "object": "payment_method", "customer": customer}
	oldAccountEvent(t, a, "evt_read_"+last4, "payment_method.updated", method)
	old.ReissueCard(pm, brand, last4, 12, "fp-"+last4)
	oldAccountEvent(t, a, "evt_updater_"+last4, "payment_method.automatically_updated", method)
	eventually(t, func() bool {
		var mirrored string
		err := a.pool.QueryRow(t.Context(), "SELECT coalesce(card_last4, '') FROM "+pgx.Identifier{a.schema, "payment_methods"}.Sanitize()+
			" WHERE merchant_id = $1 AND rail_method_ref = $2", a.alpha.MerchantID().UUID(), pm).Scan(&mirrored)
		return err == nil && mirrored == last4
	}, 20*time.Second, 20*time.Millisecond, "OpenRails holds the card Stripe's updater issued")
}

// oldAccountEvent posts one Stripe event of the "old" account to the
// merchant's webhook route.
func oldAccountEvent(t *testing.T, a *authorityWorld, id, kind string, object stripemock.Object) {
	t.Helper()
	body := stripeNotice(t, id, kind, object)
	status, raw := callback(t, a, "acct_old", body, stripeSignature(body, "whsec_acct_old"))
	require.Equal(t, http.StatusOK, status, raw)
}

// accountNotices are the user's ongoing notices, published and not
// withdrawn: each under its subscription's or invoice's key. One-time notices
// (a receipt, under its fact's key) are oneTimeNotices.
func accountNotices(t *testing.T, store *notifypg.Store, user string) []uinotify.Item {
	t.Helper()
	return noticesWhere(t, store, user, func(id string) bool { return !oneTime(id) })
}

// oneTimeNotices are the user's notices told once, under their fact's key.
func oneTimeNotices(t *testing.T, store *notifypg.Store, user string) []uinotify.Item {
	t.Helper()
	return noticesWhere(t, store, user, oneTime)
}

// noticeOf is the notice keyed key of merchant as its destination knows it.
func noticeOf(merchant *openrails.Client, key string) string {
	return merchant.MerchantID().String() + ":" + key
}

// oneTime reports whether a notice id is a one-time notice's: its fact's,
// <merchant>:event:<id>.
func oneTime(id string) bool { return strings.Contains(id, ":event:") }

func noticesWhere(t *testing.T, store *notifypg.Store, user string, keep func(id string) bool) []uinotify.Item {
	t.Helper()
	page, err := store.List(t.Context(), uinotify.Recipient{Audience: uinotify.AudienceUser, ID: user}, uinotify.ListOptions{Limit: 100})
	require.NoError(t, err)
	var out []uinotify.Item
	for _, item := range page.Items {
		if keep(item.Origin.ID) {
			out = append(out, item)
		}
	}
	return out
}

// publishedNotice is a published notice's data as a receiving inbox decodes
// it: the message without its recipient (docs/architecture/customer-messages.md).
type publishedNotice struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	Fields []struct {
		Key   string `json:"key"`
		Label string `json:"label"`
		Value string `json:"value"`
		Type  string `json:"type"`
	} `json:"fields"`
	Link *struct {
		Label string `json:"label"`
		URL   string `json:"url"`
	} `json:"link"`
	Locale        string `json:"locale"`
	Brand         string `json:"brand"`
	Livemode      bool   `json:"livemode"`
	EmailEligible *bool  `json:"email_eligible"`
}

func noticeContent(t *testing.T, data json.RawMessage) publishedNotice {
	t.Helper()
	var n publishedNotice
	require.NoError(t, json.Unmarshal(data, &n))
	return n
}

// noticeField is the value of the published notice's field keyed key, "" for
// none.
func noticeField(t *testing.T, data json.RawMessage, key string) string {
	t.Helper()
	for _, f := range noticeContent(t, data).Fields {
		if f.Key == key {
			return f.Value
		}
	}
	return ""
}

// factKind is the event type a notice of kind openrails.<type> tells.
func factKind(item uinotify.Item) string { return strings.TrimPrefix(item.Kind, "openrails.") }

func TestAccountNotificationChannel(t *testing.T) {
	t.Run("declined-renewal-publishes-once-and-paid-recovery-withdraws-unread", func(t *testing.T) {
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
		require.Empty(t, accountNotices(t, inbox, a.alice.ID), "routine enrollment raises no ongoing notice")
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "past_due")
		var item uinotify.Item
		eventually(t, func() bool {
			items := accountNotices(t, inbox, a.alice.ID)
			if len(items) == 1 {
				item = items[0]
				return true
			}
			return false
		}, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, noticeOf(a.alpha, "subscription:"+sub.ID.UUID().String()+":payment_method_failed"), item.Origin.ID)
		require.Equal(t, a.alpha.MerchantID().String(), item.Origin.Scope)
		require.Equal(t, "openrails.payment_method_failed", item.Kind)
		require.Nil(t, item.ReadAt)
		require.Empty(t, accountNotices(t, inbox, a.bob.ID))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		noticesDelivered(t, a.world)
		items := accountNotices(t, inbox, a.alice.ID)
		require.Len(t, items, 1)
		require.Equal(t, item.ID, items[0].ID, "retry before the due time must not duplicate the receipt")
		sameInstant(t, item.UpdatedAt, items[0].UpdatedAt, "a pass with no attempt changes nothing")
		p.core.SetDecline("4242", "")
		a.clock.advanceTo(scheduledRenewalRetry(t, a, sub.ID, 1))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewalSettled(t, a, p, sub, due)
		eventually(t, func() bool { return len(accountNotices(t, inbox, a.alice.ID)) == 0 }, 20*time.Second, 20*time.Millisecond)
		_, err := inbox.Get(t.Context(), uinotify.Recipient{Audience: uinotify.AudienceUser, ID: a.alice.ID}, item.ID)
		require.ErrorIs(t, err, uinotify.ErrNotFound)
		require.Len(t, loggedFacts(t, a.world, "payment_method_failed"), 1, "withdrawing the inbox item must preserve the general billing fact")
		notInEventStream(t, a.alpha, "payment_method_failed")
	})

	t.Run("replacement-method-withdraws-the-method-request-before-payment", func(t *testing.T) {
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
		p.core.SetDecline("4242", "lost_card")
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
		eventually(t, func() bool { return len(accountNotices(t, inbox, a.alice.ID)) == 1 }, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, "openrails.payment_method_update_required", accountNotices(t, inbox, a.alice.ID)[0].Kind)
		method := saveMethod(t, a, p, a.aliceToken, "5556")
		status, raw := a.request(t, http.MethodPut, "/v1/me/subscriptions/"+sub.ID.String()+"/payment-method", a.aliceToken, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &method.ID})
		require.Equal(t, http.StatusOK, status, string(raw))
		eventually(t, func() bool { return len(accountNotices(t, inbox, a.alice.ID)) == 0 }, 20*time.Second, 20*time.Millisecond)
	})

	for _, tc := range []struct {
		name, decline, state, subState, kind string
		expire                               bool
	}{
		{"failed-renewal", "insufficient_funds", "past_due", "", "payment_method_failed", false},
		{"invalid-method", "lost_card", "past_due", "awaiting_method", "payment_method_update_required", false},
		{"expired-method-deadline", "lost_card", "past_due", "awaiting_method", "payment_method_update_required", true},
	} {
		t.Run("cancellation-withdraws-obsolete-payment-request/"+tc.name, func(t *testing.T) {
			var inbox *notifypg.Store
			a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
			p.core.SetDecline("4242", tc.decline)
			a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			var waiting *billing.Subscription
			if tc.subState != "" {
				waiting = subscriptionSubState(t, a, sub.ID, tc.state, tc.subState)
			} else {
				waiting = subscriptionState(t, a, sub.ID, tc.state)
			}
			noticesDelivered(t, a.world)
			items := accountNotices(t, inbox, a.alice.ID)
			require.Len(t, items, 1)
			require.Equal(t, "openrails."+tc.kind, items[0].Kind)
			require.Nil(t, items[0].ReadAt)
			if tc.expire {
				enableLifecycleMaintenance(t, a)
				require.NotNil(t, waiting.Dunning)
				require.NotNil(t, waiting.Dunning.FinalRetryAt)
				a.clock.advanceTo(waiting.Dunning.FinalRetryAt.Add(time.Microsecond))
				runRegistered(t, fleet, "openrails.billing_pass", 2)
			} else {
				status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
				require.Equal(t, http.StatusOK, status, string(raw))
			}
			subscriptionState(t, a, sub.ID, "ended")
			noticesDelivered(t, a.world)
			_, err := inbox.Get(t.Context(), uinotify.Recipient{Audience: uinotify.AudienceUser, ID: a.alice.ID}, items[0].ID)
			require.ErrorIs(t, err, uinotify.ErrNotFound, "an ended renewal must not keep asking the customer to repair its payment")
			require.Len(t, loggedFacts(t, a.world, tc.kind), 1)
		})
	}

	t.Run("held-collection-does-not-resolve-an-existing-payment-request", func(t *testing.T) {
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "past_due")
		// Even while destructive_armed=false, a verified non-recoverable
		// decline on an engine subscription ends locally immediately and
		// resolves the ongoing payment-repair request.
		p.core.SetDecline("4242", "stolen_card")
		a.clock.advanceTo(scheduledRenewalRetry(t, a, sub.ID, 1))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "ended")
		noticesDelivered(t, a.world)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.HoldControls, incidents.ControlDisarmed, ""))
		items := accountNotices(t, inbox, a.alice.ID)
		require.Len(t, items, 1, "payment_method_failed is withdrawn and replaced by subscription_ended")
		require.Equal(t, noticeOf(a.alpha, "subscription:"+sub.ID.UUID().String()+":subscription_ended"), items[0].Origin.ID)
	})
}

func TestInvoiceNotificationRecovery(t *testing.T) {
	for _, disposition := range []string{"partial-then-paid", "waived", "uncollectible"} {
		t.Run(disposition, func(t *testing.T) {
			var inbox *notifypg.Store
			a, p, customer := usageBillingWorld(t, false, accountInbox(t, &inbox))
			p.core.SetDecline("4242", "202")
			oneUsage(t, a.alpha, usageInput(customer, "declined-usage", 3))
			// The usage posts as its threshold bills the period so far, early.
			a.clock.Advance(time.Hour)
			fleet := startFleet(t, a.world)
			runUsageDue(t, fleet)
			eventually(t, func() bool { return len(accountNotices(t, inbox, a.alice.ID)) == 1 }, 20*time.Second, 20*time.Millisecond)
			item := accountNotices(t, inbox, a.alice.ID)[0]
			invoice := oneUsageInvoice(t, a, customer)
			require.Equal(t, noticeOf(a.alpha, "invoice:"+invoice.ID.UUID().String()+":"+factKind(item)), item.Origin.ID)
			require.Nil(t, item.ReadAt)
			var err error
			switch disposition {
			case "partial-then-paid":
				_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(10_000_000), TransactionID: "bank-part-one"})
				require.NoError(t, err)
				noticesDelivered(t, a.world)
				require.Len(t, accountNotices(t, inbox, a.alice.ID), 1, "partial payment leaves an unresolved amount")
				_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(20_000_000), TransactionID: "bank-part-two"})
			case "waived":
				_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "WaiveInvoiceBalance", invoice.ID)
			case "uncollectible":
				_, err = invoke[*billing.Invoice](t.Context(), a.alpha, "MarkInvoiceUncollectible", invoice.ID)
			}
			require.NoError(t, err)
			noticesDelivered(t, a.world)
			after := oneUsageInvoice(t, a, customer)
			if disposition == "uncollectible" {
				require.Equal(t, billing.InvoiceUncollectible, after.Status)
				require.Equal(t, decUSD(30_000_000), after.Usage.AmountDue)
				require.Len(t, accountNotices(t, inbox, a.alice.ID), 1, "stopped collection does not erase debt")
			} else {
				expected := billing.InvoicePaid
				if disposition == "waived" {
					expected = billing.InvoiceVoid
				}
				require.Equal(t, expected, after.Status)
				require.Equal(t, decUSD(0), after.Usage.AmountDue)
				_, err = inbox.Get(t.Context(), uinotify.Recipient{Audience: uinotify.AudienceUser, ID: a.alice.ID}, item.ID)
				require.ErrorIs(t, err, uinotify.ErrNotFound, "settled or waived debt must retire the request")
			}
			require.Len(t, loggedFacts(t, a.world, factKind(item)), 1, "resolution preserves the declined collection fact")
			p.money(t, 0, 0)
		})
	}
	t.Run("renewal-authentication-request-is-withdrawn-after-confirmation", func(t *testing.T) {
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
		p.core.SetDecline("4242", "auth")
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool { return len(accountNotices(t, inbox, a.alice.ID)) == 1 }, 20*time.Second, 20*time.Millisecond)
		item := accountNotices(t, inbox, a.alice.ID)[0]
		require.Equal(t, "openrails.payment_authentication_required", item.Kind)
		status, raw := a.request(t, http.MethodGet, "/v1/me/invoices/"+noticeField(t, item.Data, "invoice_id"), a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var waiting billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &waiting))
		require.NotNil(t, waiting.Payment.NextAction)
		intent, _, ok := strings.Cut(waiting.Payment.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		require.True(t, p.core.Authenticate(intent))
		status, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+waiting.ID.String()+"/confirm", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var paid billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &paid))
		require.Equal(t, billing.InvoicePaid, paid.Status)
		eventually(t, func() bool { return len(accountNotices(t, inbox, a.alice.ID)) == 0 }, 20*time.Second, 20*time.Millisecond)
		require.Len(t, p.effects(t), 2, "only enrollment and confirmed renewal charge money")
	})
}

// noticeIDs is the user's notices' producer ids, sorted.
func noticeIDs(t *testing.T, store *notifypg.Store, user string) []string {
	t.Helper()
	var ids []string
	for _, item := range accountNotices(t, store, user) {
		ids = append(ids, item.Origin.ID)
	}
	slices.Sort(ids)
	return ids
}

// subscriptionNotices are the producer ids of kinds on each of merchant's
// subscriptions, sorted.
func subscriptionNotices(merchant *openrails.Client, subs []billing.Subscription, kinds ...string) []string {
	var ids []string
	for _, sub := range subs {
		for _, kind := range kinds {
			ids = append(ids, noticeOf(merchant, "subscription:"+sub.ID.UUID().String()+":"+kind))
		}
	}
	slices.Sort(ids)
	return ids
}

// renewalsDue is when the last of subs renews.
func renewalsDue(subs []billing.Subscription) time.Time {
	var due time.Time
	for _, sub := range subs {
		if sub.CurrentPeriodEndsAt.After(due) {
			due = *sub.CurrentPeriodEndsAt
		}
	}
	return due
}

// A notice is current state under its deterministic id: each change to the
// state behind it is a fact on the merchant's event log, whose job publishes
// or withdraws the notice, sequenced by the fact's recorded_at; OpenRails
// remembers nothing it published.
func TestNoticesFollowState(t *testing.T) {
	t.Run("OR-J39-S49/two-subscriptions-on-one-expired-card-show-and-clear-their-notices", func(t *testing.T) {
		var inbox *notifypg.Store
		v := newVaultCards(t, false, true, accountInbox(t, &inbox))
		method := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		subs := []billing.Subscription{
			v.subscribe(t, v.aliceToken, "card-a", 7*24, 23_000_000, method),
			v.subscribe(t, v.aliceToken, "card-b", 7*24, 17_000_000, method),
		}
		fleet := startVaultFleet(t, v)
		checkAhead(t, v, fleet, 1)
		old := v.token(t, "1111")

		// The card has expired: both renewals decline, the vault has no new
		// card, and each subscription asks for one.
		v.journal.core.SetDecline("1111", "223")
		v.clock.advanceTo(renewalsDue(subs))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		for _, sub := range subs {
			subscriptionSubState(t, v.authorityWorld, sub.ID, "past_due", "awaiting_method")
		}
		eventually(t, func() bool { return refreshJobsDeclinedDone(t, fleet) }, 20*time.Second, 20*time.Millisecond)
		eventually(t, func() bool {
			return slices.Equal(noticeIDs(t, inbox, v.alice.ID), subscriptionNotices(v.alpha, subs, "payment_method_failed", "payment_method_update_required"))
		}, 20*time.Second, 20*time.Millisecond, "each subscription shows its payment notice and its card notice")
		require.Equal(t, 2, noticeCount(t, v.authorityWorld, "payment_method_failed"), "each case emails once")
		require.Zero(t, noticeCount(t, v.authorityWorld, "payment_method_update_required"), "the asks for a card are inbox state only")

		// The card updater replaces the card: the card notices go, the debts stay.
		v.journal.core.AddNumber("4242424242424242", nmimock.Card{Brand: "visa", Last4: "4242"})
		v.vendor.reissue(old, btReissue{code: basistheory.AUUpdatedPAN, number: "4242424242424242",
			card: basistheory.CardDetails{Brand: "visa", Last4: "4242", ExpirationMonth: 11, ExpirationYear: 2031}})
		var checked time.Time
		require.NoError(t, v.pool.QueryRow(t.Context(), "SELECT account_updater_checked_at FROM "+pgx.Identifier{v.schema, "payment_methods"}.Sanitize()+
			" WHERE id = $1", method.ID.UUID()).Scan(&checked))
		_, err := fleet.Insert(t.Context(), payments.StoredCardRefreshArgs{MerchantID: v.alpha.MerchantID().UUID(), PaymentMethodID: method.ID.UUID(), CheckedAt: &checked}, nil)
		require.NoError(t, err)
		eventually(t, func() bool {
			card := v.card(t, method)
			return card.Card.Last4 != nil && *card.Card.Last4 == "4242"
		}, 20*time.Second, 20*time.Millisecond, "the vault reissues the card")
		eventually(t, func() bool {
			return slices.Equal(noticeIDs(t, inbox, v.alice.ID), subscriptionNotices(v.alpha, subs, "payment_method_failed"))
		}, 20*time.Second, 20*time.Millisecond, "the replacement withdraws the card notices")

		// Both renewals are paid on the new card: the payment notices go.
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		for _, sub := range subs {
			subscriptionState(t, v.authorityWorld, sub.ID, "active")
		}
		eventually(t, func() bool { return len(noticeIDs(t, inbox, v.alice.ID)) == 0 }, 20*time.Second, 20*time.Millisecond)

		// A later failure is a new problem under the same ids, and shows.
		v.journal.core.SetDecline("4242", "202")
		renewed := make([]billing.Subscription, len(subs))
		for i, sub := range subs {
			current, err := v.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			renewed[i] = *current
		}
		v.clock.advanceTo(renewalsDue(renewed))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		for _, sub := range subs {
			subscriptionState(t, v.authorityWorld, sub.ID, "past_due")
		}
		eventually(t, func() bool {
			return slices.Equal(noticeIDs(t, inbox, v.alice.ID), subscriptionNotices(v.alpha, subs, "payment_method_failed"))
		}, 20*time.Second, 20*time.Millisecond, "the withdrawn notices show again, unread")
		for _, item := range accountNotices(t, inbox, v.alice.ID) {
			require.Nil(t, item.ReadAt)
		}
	})

	t.Run("OR-J39-S54/a-decline-while-its-cards-refresh-runs-is-asked-for-a-card-by-a-refresh-of-its-own", func(t *testing.T) {
		var inbox *notifypg.Store
		v := newVaultCards(t, false, true, accountInbox(t, &inbox))
		method := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		sub := v.subscribe(t, v.aliceToken, "card-a", 24, 23_000_000, method)
		fleet := startVaultFleet(t, v)
		checkAhead(t, v, fleet, 1)

		// A refresh of the card for another decline is running, and may have
		// asked before this renewal declines.
		args := payments.StoredCardRefreshArgs{MerchantID: v.alpha.MerchantID().UUID(), PaymentMethodID: method.ID.UUID(), Declined: true}
		opts := args.InsertOpts()
		opts.ScheduledAt = riverNow(fleet).Add(time.Hour)
		running, err := fleet.Insert(t.Context(), args, &opts)
		require.NoError(t, err)
		_, err = v.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{v.schema + "_river", "river_job"}.Sanitize()+
			" SET state = 'running', attempt = 1, attempted_at = now(), attempted_by = ARRAY['another-worker'] WHERE id = $1", running.Job.ID)
		require.NoError(t, err)

		// The renewal declines as expired: its own refresh, queued after the
		// running one, finds no new card and asks for one, in the case.
		v.journal.core.SetDecline("1111", "223")
		v.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionSubState(t, v.authorityWorld, sub.ID, "past_due", "awaiting_method")
		eventually(t, func() bool {
			return slices.Equal(noticeIDs(t, inbox, v.alice.ID), subscriptionNotices(v.alpha, []billing.Subscription{sub}, "payment_method_failed", "payment_method_update_required"))
		}, 20*time.Second, 20*time.Millisecond, "the decline's own refresh asks for a card")
		// River records a job completed a moment after its work commits.
		after := 0
		eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(storedCardRefresh).First(100))
			require.NoError(t, err)
			after = 0
			for _, job := range jobs.Jobs {
				if job.ID == running.Job.ID {
					continue
				}
				if job.State != rivertype.JobStateCompleted {
					return false
				}
				var queued payments.StoredCardRefreshArgs
				require.NoError(t, json.Unmarshal(job.EncodedArgs, &queued))
				if queued.Declined && queued.After == running.Job.ID {
					after++
				}
			}
			return true
		}, 20*time.Second, 20*time.Millisecond, "every other refresh finishes")
		require.Equal(t, 1, after, "one refresh queued after the running one")
		require.Equal(t, 1, noticeCount(t, v.authorityWorld, "payment_method_failed"), "the case emails once")
		require.Zero(t, noticeCount(t, v.authorityWorld, "payment_method_update_required"), "the ask is inbox state only")
	})

	t.Run("OR-J39-S50/a-payment-notices-retry-count-updates-in-place-under-one-id", func(t *testing.T) {
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
		recipient := uinotify.Recipient{Audience: uinotify.AudienceUser, ID: a.alice.ID}
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		waiting := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, waiting.Dunning)
		require.NotNil(t, waiting.Dunning.RetriesLeft)
		require.NotNil(t, waiting.Dunning.NextRetryAt)
		require.Greater(t, *waiting.Dunning.RetriesLeft, 1)
		retriesLeft := func(item uinotify.Item) int { return retriesLeftOf(t, item) }
		var first uinotify.Item
		eventually(t, func() bool {
			items := accountNotices(t, inbox, a.alice.ID)
			if len(items) == 1 {
				first = items[0]
				return true
			}
			return false
		}, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, noticeOf(a.alpha, "subscription:"+sub.ID.UUID().String()+":payment_method_failed"), first.Origin.ID)
		require.Equal(t, *waiting.Dunning.RetriesLeft, retriesLeft(first), "the notice tells the retries the subscription has left")
		_, err := inbox.SetRead(t.Context(), recipient, first.ID, true)
		require.NoError(t, err)

		// The next retry declines too: the same notice now has one retry fewer.
		a.clock.advanceTo(*waiting.Dunning.NextRetryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		var second uinotify.Item
		eventually(t, func() bool {
			items := accountNotices(t, inbox, a.alice.ID)
			if len(items) != 1 {
				return false
			}
			second = items[0]
			return retriesLeft(second) == retriesLeft(first)-1
		}, 20*time.Second, 20*time.Millisecond, "the retry updates the notice's count")
		require.Equal(t, first.ID, second.ID, "one notice, updated in place")
		require.Equal(t, first.Origin.ID, second.Origin.ID)
		require.Nil(t, second.ReadAt, "an update marks the notice unread again")
		retried := subscriptionState(t, a, sub.ID, "past_due")
		require.Equal(t, retriesLeft(second), *retried.Dunning.RetriesLeft)
		require.Len(t, loggedFacts(t, a.world, "payment_method_failed"), 1, "one email a dunning case: the retry updates the inbox only")
	})

	t.Run("OR-J39-S51/a-payment-notice-stays-while-provider-dunning-turns-unverified", func(t *testing.T) {
		var inbox *notifypg.Store
		a, accounts, sub := stripePastDueMembership(t, accountInbox(t, &inbox))
		key := noticeOf(a.alpha, "subscription:"+sub.ID.UUID().String()+":payment_method_failed")
		// Stripe's failed renewal is shown, as OpenRails published it.
		publisher, err := inbox.Publisher(uinotify.Producer{Origin: uinotify.OriginScope{System: "openrails", Scope: a.alpha.MerchantID().String()}, Visibility: uinotify.VisibilityTenant})
		require.NoError(t, err)
		require.NoError(t, publisher.Publish(t.Context(), []notify.Publication{{RecipientID: a.alice.ID, ID: key, Sequence: 1, Kind: "payment_method_failed",
			Data: json.RawMessage(`{"retry_status":"unknown"}`), CreatedAt: a.clock.Now()}}))
		require.Equal(t, []string{key}, noticeIDs(t, inbox, a.alice.ID))

		// Its provider's grace (48 hours past its period's end or its last
		// read) ends with no word from Stripe: the due pass unverifies it and
		// asks Stripe, whose answer is held so the state read is the due
		// pass's own.
		var grace *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT GREATEST(current_period_ends_at, COALESCE(provider_read_at, current_period_ends_at)) + interval '48 hours' FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE id = $1",
			sub.ID.UUID()).Scan(&grace))
		require.NotNil(t, grace)
		a.clock.advanceTo(grace.Add(time.Minute))
		remote := *sub.RailSubscriptionID
		read := accounts.accounts["sk_test_old"].core.Hold(func(r *http.Request) bool {
			return r.Method == http.MethodGet && r.URL.Path == "/v1/subscriptions/"+remote
		}, stripemock.HoldRequest)
		t.Cleanup(read.Release)
		fleet := quietFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		select {
		case <-read.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("the due pass never asked Stripe about the subscription")
		}
		subscriptionSyncState(t, a, sub.ID, "unverified")
		noticesDelivered(t, a.world)
		require.Equal(t, []string{key}, noticeIDs(t, inbox, a.alice.ID), "an unverified renewal is no evidence: its notice stays")
	})

	t.Run("OR-J39-S52/a-renewals-authentication-notice-is-withdrawn-when-its-retried-invoice-closes", func(t *testing.T) {
		authenticationNoticeClosed(t, false)
	})

	t.Run("OR-J39-S61/a-retry-whose-answer-was-lost-is-settled-by-the-runner-and-withdraws-the-notice", func(t *testing.T) {
		authenticationNoticeClosed(t, true)
	})

	t.Run("OR-J39-S53/a-restored-subscription-withdraws-its-access-ended-notice", func(t *testing.T) {
		var inbox *notifypg.Store
		// Writes on: a readonly merchant's notices wait (OR-J39-S60).
		a := ccbillWebhookWorld(t, accountInbox(t, &inbox), fullWrites)
		price := ccbillMemberPrice(t, a.alpha)
		erin := authtest.NewUser(t, a.auth)
		now := a.clock.Now().UTC().Truncate(time.Second)
		due := now.Add(-25 * time.Hour)
		const ref = "0556677889900112233"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customerOf(erin), price, ref[1:], "0812233445566778806", due))
		require.Len(t, eventsAbout(t, a.alpha, billing.HostEventCustomerCreated, customerOf(erin).String()), 1, "an imported customer is created")
		status, body := ccbillNotice(t, a, "Cancellation", map[string]any{"subscriptionId": ref, "reason": "user", "source": "webAdmin", "timestamp": due.Add(-24 * time.Hour).Format(time.DateTime)})
		require.Equal(t, http.StatusOK, status, body)
		canceled := onlySubscription(t, a.alpha, customerOf(erin))
		require.Equal(t, billing.SubscriptionEnded, canceled.Status)
		require.Len(t, eventsAbout(t, a.alpha, billing.HostEventSubscriptionEnded, canceled.ID.String()), 1)
		// Notices are delivered by their jobs: the fleet runs them.
		quietFleet(t, a.world)
		key := noticeOf(a.alpha, "subscription:"+canceled.ID.UUID().String()+":subscription_ended")
		eventually(t, func() bool { return slices.Equal(noticeIDs(t, inbox, erin.ID), []string{key}) }, 20*time.Second, 20*time.Millisecond,
			"the member is told its access ended")

		// The member reactivates and CCBill's rebill restores the subscription.
		status, body = ccbillNotice(t, a, "UserReactivation", map[string]any{"subscriptionId": ref, "transactionId": "0912233445566778806"})
		require.Equal(t, http.StatusOK, status, body)
		status, body = ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": ref, "transactionId": "0912233445566778807",
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "nextRenewalDate": now.Add(720 * time.Hour).Format(time.DateOnly),
			"cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, a.alpha, customerOf(erin)).Status)
		eventually(t, func() bool { return len(noticeIDs(t, inbox, erin.ID)) == 0 }, 20*time.Second, 20*time.Millisecond,
			"the restored access withdraws the access-ended notice")

		// Charged back, the restored subscription ends again, and the host is told again.
		status, body = ccbillNotice(t, a, "Chargeback", map[string]any{"subscriptionId": ref, "transactionId": "0912233445566778807",
			"amount": "10.00", "currencyCode": "840", "reason": "fraud"})
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, billing.SubscriptionEnded, onlySubscription(t, a.alpha, customerOf(erin)).Status)
		require.Len(t, eventsAbout(t, a.alpha, billing.HostEventSubscriptionEnded, canceled.ID.String()), 2)
	})

	t.Run("OR-J39-S94/a-renewal-paid-after-its-held-access-ended-withdraws-the-access-ended-notice", func(t *testing.T) {
		// Held renewals suspend access at their allowance: the subscription
		// stays active, so only the renewal can tell the product is back.
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, suspendHeld, accountInbox(t, &inbox))
		due := *sub.CurrentPeriodEndsAt
		fleet := quietFleet(t, a.world)
		page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{sub.CustomerID}})
		require.NoError(t, err)
		var graceEnds *time.Time
		for _, g := range page.Items {
			if g.SourceType == "grace" {
				graceEnds = g.EndsAt
			}
		}
		require.NotNil(t, graceEnds, "the paid period carries a bounded renewal grace")

		// No pass renews it within its grace: access ends, and the
		// access-ended pass tells it.
		a.clock.advanceTo(graceEnds.Add(time.Minute))
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"))
		database := configuredDB(t, a.world)
		id := sub.CustomerID.UUID()
		_, err = converge.NewConvergeEngine(database, a.clock).Converge(merchant.WithID(t.Context(), a.alpha.MerchantID()), converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &id})
		require.NoError(t, err)
		key := noticeOf(a.alpha, "subscription:"+sub.ID.UUID().String()+":subscription_ended")
		eventually(t, func() bool { return slices.Contains(noticeIDs(t, inbox, a.alice.ID), key) }, 20*time.Second, 20*time.Millisecond,
			"the member is told its access ended")
		require.Empty(t, eventsAbout(t, a.alpha, billing.HostEventSubscriptionEnded, sub.ID.String()), "its subscription is live: it has not ended")

		// The next pass renews the period late, and its access is back.
		require.False(t, runPass(t, fleet))
		renewalSettled(t, a, p, sub, due)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "membership:paid"))
		eventually(t, func() bool { return !slices.Contains(noticeIDs(t, inbox, a.alice.ID), key) }, 20*time.Second, 20*time.Millisecond,
			"the renewal withdraws the access-ended notice")
	})

	t.Run("OR-J39-S55/a-resolution-delivered-before-an-older-failures-retry-leaves-the-notice-withdrawn", func(t *testing.T) {
		var box *remoteInbox
		a, p, sub := purchasedMembershipWith(t, 7*24, httpInbox(t, &box))
		key := noticeOf(a.alpha, "subscription:"+sub.ID.UUID().String()+":payment_method_failed")
		// The failure's delivery comes late: its job waits.
		gate := &noticeGate{}
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := gatedFleet(t, a.world, gate)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "past_due")
		failed := loggedFacts(t, a.world, "payment_method_failed")
		require.Len(t, failed, 1)

		// The renewal is paid: the resolution reaches the inbox first.
		p.core.SetDecline("4242", "")
		a.clock.advanceTo(scheduledRenewalRetry(t, a, sub.ID, 1))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewalSettled(t, a, p, sub, due)
		var resolutions []string
		eventually(t, func() bool {
			resolutions = resolutions[:0]
			for _, f := range loggedFacts(t, a.world, "notice_resolved") {
				resolutions = append(resolutions, f.ID)
			}
			return len(resolutions) > 0
		}, 20*time.Second, 20*time.Millisecond, "the recovery resolves the notice")
		gate.allow(resolutions...)
		eventually(t, func() bool {
			retryNotices(t, fleet, a.world)
			return noticeJobsCompleted(t, a.world, resolutions...)
		}, 20*time.Second, 100*time.Millisecond, "the resolution is delivered")

		// Then the older failure's delivery succeeds, late.
		gate.allow(failed[0].ID)
		noticesRedelivered(t, fleet, a.world)
		require.Empty(t, accountNotices(t, box.store, a.alice.ID), "an older failure cannot revive a resolved notice")
		var withdrawn bool
		var sequence int64
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT withdrawn, producer_revision FROM "+pgx.Identifier{a.schema + "_inbox", "notifications"}.Sanitize()+
			" WHERE source_id = $1", key).Scan(&withdrawn, &sequence))
		require.True(t, withdrawn, "the inbox keeps the resolution's tombstone")
		require.Greater(t, sequence, failed[0].Sequence, "the tombstone holds the resolution's sequence, past the failure's")
	})

	t.Run("OR-J39-S56/a-failure-two-retries-and-a-recovery-delivered-out-of-order-end-withdrawn", func(t *testing.T) {
		var inbox *notifypg.Store
		gate := &noticeGate{}
		a, p, sub := purchasedMembershipWith(t, 30*24, accountInbox(t, &inbox))
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := gatedFleet(t, a.world, gate)
		var waiting *billing.Subscription
		for failures := 1; failures <= 3; failures++ {
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			// A decline is recorded before the case advances: wait for the
			// retry it scheduled, not for the attempt count alone.
			eventually(t, func() bool {
				var err error
				waiting, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && waiting.Dunning != nil && waiting.Dunning.Attempts == failures &&
					waiting.Dunning.NextRetryAt != nil && waiting.Dunning.NextRetryAt.After(a.clock.Now())
			}, 20*time.Second, 20*time.Millisecond, "failure %d is counted and its retry scheduled", failures)
			if failures < 3 {
				a.clock.advanceTo(*waiting.Dunning.NextRetryAt)
			}
		}
		failed := loggedFacts(t, a.world, "payment_method_failed")
		updates := loggedFacts(t, a.world, "notice_updated")
		require.Len(t, failed, 1, "one fact and one email a case")
		require.Len(t, updates, 2, "each declined retry updates the notice")
		for i, u := range updates {
			require.Equal(t, "payment_method_failed", u.Data.NoticeKind)
			require.Equal(t, sub.ID, u.Data.SubscriptionID)
			require.NotNil(t, u.Data.RetriesLeft)
			require.Equal(t, *failed[0].Data.RetriesLeft-i-1, *u.Data.RetriesLeft)
		}
		last := updates[1]
		require.Equal(t, *waiting.Dunning.RetriesLeft, *last.Data.RetriesLeft)

		// The last update arrives first, then the older changes.
		gate.allow(last.ID)
		eventually(t, func() bool {
			retryNotices(t, fleet, a.world)
			items := accountNotices(t, inbox, a.alice.ID)
			return len(items) == 1 && retriesLeftOf(t, items[0]) == *last.Data.RetriesLeft && items[0].ReadAt == nil
		}, 20*time.Second, 20*time.Millisecond, "the last update shows")
		item := accountNotices(t, inbox, a.alice.ID)[0]
		require.Equal(t, ptr(false), noticeContent(t, item.Data).EmailEligible, "a retry arriving first is explicitly ineligible for email")
		gate.allow(updates[0].ID, failed[0].ID)
		noticesRedelivered(t, fleet, a.world)
		items := accountNotices(t, inbox, a.alice.ID)
		require.Len(t, items, 1)
		require.Equal(t, *last.Data.RetriesLeft, retriesLeftOf(t, items[0]), "older changes delivered late are ignored")

		// The next retry is paid: the notice is withdrawn.
		gate.open()
		p.core.SetDecline("4242", "")
		a.clock.advanceTo(*waiting.Dunning.NextRetryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "active")
		noticesDelivered(t, a.world)
		require.Empty(t, accountNotices(t, inbox, a.alice.ID))
	})

	t.Run("OR-J39-S57/a-merchant-whose-document-names-an-endpoint-publishes-there-and-one-without-is-sent-direct", func(t *testing.T) {
		var box *remoteInbox
		a, p, sub := purchasedMembershipWith(t, 7*24, httpInbox(t, &box), alphaProfile)
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "past_due")
		var item uinotify.Item
		eventually(t, func() bool {
			items := accountNotices(t, box.store, a.alice.ID)
			if len(items) == 1 {
				item = items[0]
				return true
			}
			return false
		}, 20*time.Second, 20*time.Millisecond, "the signed delivery reaches the merchant's inbox")
		require.Equal(t, noticeOf(a.alpha, "subscription:"+sub.ID.UUID().String()+":payment_method_failed"), item.Origin.ID)
		require.Equal(t, uinotify.OriginScope{System: "openrails", Scope: "alpha"}, uinotify.OriginScope{System: item.Origin.System, Scope: item.Origin.Scope})
		require.Equal(t, "openrails.payment_method_failed", item.Kind)
		require.True(t, item.ActionRequested)
		told := noticeContent(t, item.Data)
		require.Equal(t, "Your payment to Alpha didn't go through", told.Title)
		require.Contains(t, told.Body, "We couldn't take your payment of 10.00 USD for Membership.")
		require.Contains(t, told.Body, "To keep your access, update your payment method.")
		require.NotNil(t, told.Link)
		require.Equal(t, "https://alpha.example/billing", told.Link.URL)
		require.Equal(t, "en", told.Locale)
		require.Equal(t, sub.ID.String(), noticeField(t, item.Data, "subscription_id"))
		require.NotContains(t, string(item.Data), a.alice.Email, "the notice names its recipient by ID, never by address")

		// A merchant naming no endpoint, on an engine whose host wires User
		// Intelligence DirectEmail, emails the customer directly.
		mail := &alertMailbox{}
		b, q, other := purchasedMembershipWith(t, 7*24, withDirectEmail(t, mail), alphaProfile)
		held, release := heldFleet(t, b.world)
		release.send(t, held) // the purchase's messages end on the test PSP
		q.core.SetDecline("4242", "insufficient_funds")
		b.clock.advanceTo(*other.CurrentPeriodEndsAt)
		runRegistered(t, held, "openrails.billing_pass", 2)
		subscriptionState(t, b, other.ID, "past_due")
		liveMoney(t, b.world)
		release.send(t, held)
		failed := sentAbout(t, b, mail, "payment_method_failed", "Your payment to Alpha didn't go through")
		require.Equal(t, b.alice.Email, failed.To.Email)
	})

	t.Run("OR-J39-S58/the-event-log-lists-a-notices-updates-and-resolutions", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		waiting := subscriptionState(t, a, sub.ID, "past_due")
		a.clock.advanceTo(*waiting.Dunning.NextRetryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		// A decline is recorded before the case advances: wait for the retry
		// it scheduled, not for the attempt count alone.
		eventually(t, func() bool {
			var err error
			waiting, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && waiting.Dunning != nil && waiting.Dunning.Attempts == 2 &&
				waiting.Dunning.NextRetryAt != nil && waiting.Dunning.NextRetryAt.After(a.clock.Now())
		}, 20*time.Second, 20*time.Millisecond, "the retry declines and the next is scheduled")
		p.core.SetDecline("4242", "")
		a.clock.advanceTo(*waiting.Dunning.NextRetryAt)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "active")

		updated := loggedFacts(t, a.world, "notice_updated")
		require.Len(t, updated, 1)
		require.Equal(t, "payment_method_failed", updated[0].Data.NoticeKind)
		require.Equal(t, sub.ID, updated[0].Data.SubscriptionID)
		require.NotNil(t, updated[0].Data.RetriesLeft)
		require.Equal(t, 1, *updated[0].Data.RetriesLeft)
		require.Equal(t, "customer", updated[0].SubjectType)

		resolved := loggedFacts(t, a.world, "notice_resolved")
		var kinds []string
		for _, e := range resolved {
			require.Equal(t, sub.ID, e.Data.SubscriptionID)
			kinds = append(kinds, e.Data.NoticeKind)
		}
		slices.Sort(kinds)
		require.Equal(t, []string{"payment_method_failed", "payment_method_update_required", "subscription_ended"}, kinds,
			"the paid renewal resolves its case's notices")
		queued := map[string]bool{}
		for _, args := range messageArgs(t, a.world) {
			queued[args.EventID] = true
		}
		require.False(t, queued[updated[0].ID], "with no publishing destination an update queues no notice job")
		for _, e := range resolved {
			require.False(t, queued[e.ID], "with no publishing destination a resolution queues no notice job")
		}
	})

	t.Run("OR-J39-S59/a-provider-renewal-leaving-dunning-withdraws-its-card-notice", func(t *testing.T) {
		var inbox *notifypg.Store
		a, accounts, sub := stripeMembership(t, accountInbox(t, &inbox))
		fleet := quietFleet(t, a.world)
		stripeDecline(t, a, accounts, fleet, sub)
		// Stripe's card updater issues another brand: the member is asked to
		// act, within the case Stripe dunning.
		stripeCardUpdated(t, a, accounts, sub, "mastercard", "4444")
		card := noticeOf(a.alpha, "subscription:"+sub.ID.UUID().String()+":payment_method_update_required")
		eventually(t, func() bool { return slices.Contains(noticeIDs(t, inbox, a.alice.ID), card) }, 20*time.Second, 20*time.Millisecond,
			"the ask for a card shows")

		// Stripe's retry collects the renewal: out of dunning, the ask goes.
		stripeCollects(t, a, accounts, fleet, sub)
		noticesDelivered(t, a.world)
		require.Empty(t, noticeIDs(t, inbox, a.alice.ID), "the renewal out of dunning withdraws its notices, whoever collects it")
	})

	t.Run("OR-J39-S60/a-readonly-merchant-holds-its-notices-and-lets-their-withdrawals-through", func(t *testing.T) {
		// OpenRails always publishes to User Intelligence (inbox.NewDirectEmail)
		// even when writes=readonly; User Intelligence's DeliveryModeOf maps
		// writes=readonly to DeliveryModeHold, holding outbound emails until
		// operator release or cancelling them cleanly on Withdraw.
		asked := func(t *testing.T) (*authorityWorld, *stripeAccounts, *river.Client[pgx.Tx], *heldMessages, *billing.Subscription, *inbox.DirectEmail, *alertMailbox) {
			t.Helper()
			mail := &alertMailbox{}
			var de *inbox.DirectEmail
			a, accounts, sub := stripeMembership(t, withDirectEmail(t, mail, captureDirectEmail(&de), manualDirectEmail()))
			fleet, held := heldFleet(t, a.world)
			stripeDecline(t, a, accounts, fleet, sub)
			held.send(t, fleet)
			changePosture(t, a, ops.ProviderWritesReadOnly)
			stripeCardUpdated(t, a, accounts, sub, "mastercard", "4444")
			// Mark the queued card-update notice livemode=true without mutating
			// the test PSP so Stripe test webhooks continue to verify.
			_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()+
				" SET args = jsonb_set(args, '{livemode}', 'true') WHERE kind = 'openrails.customer_notice' AND args->>'merchant_id' = $1::text"+
				" AND state NOT IN ('completed', 'cancelled', 'discarded')", a.alpha.MerchantID().UUID())
			require.NoError(t, err)
			held.send(t, fleet)
			return a, accounts, fleet, held, sub, de, mail
		}

		t.Run("a-notice-waits-for-writes", func(t *testing.T) {
			a, _, _, _, _, de, mail := asked(t)
			scope := a.alpha.MerchantID().String()
			scopedOut, err := de.Outbox().ForScope(scope)
			require.NoError(t, err)
			heldPage, err := scopedOut.ListDeliveries(t.Context(), outbox.ListDeliveriesOptions{Status: outbox.StatusHeld})
			require.NoError(t, err)
			require.Len(t, heldPage.Items, 1, "readonly merchant's notice is held in User Intelligence outbox")
			claimed, err := de.Process(t.Context())
			require.NoError(t, err)
			require.Zero(t, claimed, "Process never sends held outbox rows")
			require.Empty(t, mail.all(), "a readonly merchant sends no customer email")

			// Operator releases the held row -> Process delivers it.
			released, err := de.Outbox().Release(t.Context(), scope, []string{heldPage.Items[0].ID})
			require.NoError(t, err)
			require.Equal(t, int64(1), released)
			claimed, err = de.Process(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, claimed)
			require.Len(t, mail.to(a.alice.Email), 1, "released notice is delivered")
		})

		t.Run("a-resolution-passes-and-the-held-notice-stays-withdrawn", func(t *testing.T) {
			a, accounts, fleet, held, sub, de, mail := asked(t)
			scope := a.alpha.MerchantID().String()
			scopedOut, err := de.Outbox().ForScope(scope)
			require.NoError(t, err)
			heldPage, err := scopedOut.ListDeliveries(t.Context(), outbox.ListDeliveriesOptions{Status: outbox.StatusHeld})
			require.NoError(t, err)
			require.Len(t, heldPage.Items, 1)

			// Stripe collects while writes are still readonly: OpenRails
			// publishes Withdraw, which cancels the held outbox row cleanly.
			stripeCollects(t, a, accounts, fleet, sub)
			held.send(t, fleet)
			heldAfter, err := scopedOut.ListDeliveries(t.Context(), outbox.ListDeliveriesOptions{Status: outbox.StatusHeld})
			require.NoError(t, err)
			require.Empty(t, heldAfter.Items, "withdrawal cancels the held outbox email")
			claimed, err := de.Process(t.Context())
			require.NoError(t, err)
			require.Zero(t, claimed)
			require.Empty(t, mail.all(), "withdrawn notice never sends")
		})
	})

	t.Run("OR-J39-S62/an-ongoing-notice-asked-again-unchanged-stays-read-and-records-nothing", func(t *testing.T) {
		var inbox *notifypg.Store
		a, accounts, sub := stripeMembership(t, accountInbox(t, &inbox))
		fleet := quietFleet(t, a.world)
		stripeDecline(t, a, accounts, fleet, sub)
		stripeCardUpdated(t, a, accounts, sub, "mastercard", "4444")
		card := noticeOf(a.alpha, "subscription:"+sub.ID.UUID().String()+":payment_method_update_required")
		var ask uinotify.Item
		eventually(t, func() bool {
			for _, item := range accountNotices(t, inbox, a.alice.ID) {
				if item.Origin.ID == card {
					ask = item
					return true
				}
			}
			return false
		}, 20*time.Second, 20*time.Millisecond, "the ask for a card shows")
		noticesDelivered(t, a.world)
		read, err := inbox.SetRead(t.Context(), uinotify.User(a.alice.ID), ask.ID, true)
		require.NoError(t, err)
		facts := len(loggedFacts(t, a.world, "notice_updated")) + len(loggedFacts(t, a.world, "payment_method_update_required"))

		// The updater issues yet another brand: the same ask, unchanged.
		stripeCardUpdated(t, a, accounts, sub, "amex", "0005")
		noticesDelivered(t, a.world)
		require.Equal(t, facts, len(loggedFacts(t, a.world, "notice_updated"))+len(loggedFacts(t, a.world, "payment_method_update_required")),
			"an unchanged ask records no fact")
		again, err := inbox.Get(t.Context(), uinotify.User(a.alice.ID), ask.ID)
		require.NoError(t, err)
		require.NotNil(t, again.ReadAt, "an unchanged ask leaves the notice read")
		require.Equal(t, read.Revision, again.Revision, "an unchanged ask changes nothing")
	})
}

// authenticationNoticeClosed is a renewal's authentication notice, withdrawn
// when its retried invoice closes. The challenge is abandoned and the
// customer's retry admitted on the engine's own paths; lost, the retry's
// answer is settled by the runner, as its job would.
func authenticationNoticeClosed(t *testing.T, lost bool) {
	t.Helper()
	var inbox *notifypg.Store
	a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
	p.core.SetDecline("4242", "auth")
	a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	var item uinotify.Item
	eventually(t, func() bool {
		items := accountNotices(t, inbox, a.alice.ID)
		if len(items) == 1 {
			item = items[0]
			return true
		}
		return false
	}, 20*time.Second, 20*time.Millisecond)
	require.Equal(t, "openrails.payment_authentication_required", item.Kind)
	published, err := billing.ParseInvoiceID(noticeField(t, item.Data, "invoice_id"))
	require.NoError(t, err)
	invoiceID := published.UUID()
	key := noticeOf(a.alpha, "invoice:"+invoiceID.String()+":payment_authentication_required")
	require.Equal(t, key, item.Origin.ID)

	// The customer never authenticates: past the renewal's grace the runner
	// cancels the challenged payment at Stripe and the renewal's collection
	// ends unpaid, which returns the invoice to the customer.
	var awaited uuid.UUID
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT collection_action_id FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" WHERE id = $1", invoiceID).Scan(&awaited))
	p.core.SetDecline("4242", "")
	grace, err := subscriptions.EngineRenewalGrace(sub.CurrentPeriodEndsAt.Sub(*sub.CurrentPeriodStartsAt))
	require.NoError(t, err)
	a.clock.Advance(grace + time.Minute)
	runToEnd(t, a.world, awaited, "failed_terminal")
	noticesDelivered(t, a.world)
	require.Contains(t, noticeIDs(t, inbox, a.alice.ID), key, "an abandoned challenge resolves nothing")

	// The customer retries the renewal in person.
	invoice := myRenewalInvoice(t, a, sub.ID)
	require.Equal(t, invoiceID, invoice.ID.UUID())
	if lost {
		p.interruptPaymentResponses()
	}
	status, raw := payMyRenewal(t, a, invoice, chargedCard(t, a, sub), "retry-renewal")
	if lost {
		p.restorePaymentResponses()
		require.Contains(t, []int{http.StatusOK, http.StatusAccepted}, status, string(raw))
		var retry uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE invoice_id = $1 AND id <> $2", invoiceID, awaited).Scan(&retry))
		noticesDelivered(t, a.world)
		require.Contains(t, noticeIDs(t, inbox, a.alice.ID), key, "a retry in flight resolves nothing")
		runToEnd(t, a.world, retry, "succeeded")
	} else {
		require.Equal(t, http.StatusOK, status, string(raw))
	}
	paid, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(invoiceID))
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, paid.Status)
	eventually(t, func() bool { return !slices.Contains(noticeIDs(t, inbox, a.alice.ID), key) }, 20*time.Second, 20*time.Millisecond,
		"the challenge the invoice awaited is withdrawn when the retried invoice closes")
}

// noticeGate holds the job of each ongoing notice's change until a scenario
// allows its fact; one-time notices pass. A held job snoozes without running,
// so its change reaches the destination as late as the scenario says.
type noticeGate struct {
	river.MiddlewareDefaults
	w       *world
	mu      sync.Mutex
	all     bool
	allowed map[string]bool
}

func (g *noticeGate) Work(ctx context.Context, job *rivertype.JobRow, doInner func(context.Context) error) error {
	if job.Kind == notice.JobKind && g.holds(ctx, job) {
		return river.JobSnooze(time.Hour)
	}
	return doInner(ctx)
}

func (g *noticeGate) holds(ctx context.Context, job *rivertype.JobRow) bool {
	var args notice.Args
	if err := json.Unmarshal(job.EncodedArgs, &args); err != nil {
		return false
	}
	g.mu.Lock()
	open := g.all || g.allowed[args.EventID]
	g.mu.Unlock()
	if open {
		return false
	}
	var eventType string
	var raw []byte
	if err := g.w.pool.QueryRow(ctx, "SELECT event_type, data FROM "+pgx.Identifier{g.w.schema, "eventlog_events"}.Sanitize()+
		" WHERE merchant_id = $1 AND id = $2", args.MerchantID, args.EventID).Scan(&eventType, &raw); err != nil {
		return false
	}
	var data models.NotificationData
	_ = json.Unmarshal(raw, &data)
	_, ongoing := notice.Of(eventType, data, args.EventID)
	return ongoing || notice.IsNoticeFact(eventType)
}

func (g *noticeGate) allow(facts ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.allowed == nil {
		g.allowed = map[string]bool{}
	}
	for _, f := range facts {
		g.allowed[f] = true
	}
}

func (g *noticeGate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.all = true
}

// gatedFleet starts w's engine with gate before its notice jobs.
func gatedFleet(t *testing.T, w *world, gate *noticeGate) *river.Client[pgx.Tx] {
	t.Helper()
	gate.w = w
	fleet := engineRiver(t, w.engine, billingWorkers(2), func(c *river.Config) { c.Middleware = []rivertype.Middleware{gate} })
	require.NoError(t, w.engine.Start(t.Context()))
	return fleet
}

// retryNotices makes every waiting notice job run now.
func retryNotices(t *testing.T, fleet *river.Client[pgx.Tx], w *world) {
	t.Helper()
	for _, job := range customerNoticeJobs(t, w, rivertype.JobStateRetryable, rivertype.JobStateScheduled) {
		_, err := fleet.JobRetry(t.Context(), job.ID)
		require.NoError(t, err)
	}
}

// noticeJobsCompleted reports whether the notice jobs of facts have all
// completed.
func noticeJobsCompleted(t *testing.T, w *world, facts ...string) bool {
	t.Helper()
	for _, job := range customerNoticeJobs(t, w) {
		var args notice.Args
		require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
		if slices.Contains(facts, args.EventID) && job.State != rivertype.JobStateCompleted {
			return false
		}
	}
	return true
}

// noticesRedelivered retries held notice jobs until every one is delivered:
// a job still running an attempt the gate held when retried goes back to
// River's backoff, past any wait.
func noticesRedelivered(t *testing.T, fleet *river.Client[pgx.Tx], w *world) {
	t.Helper()
	eventually(t, func() bool {
		retryNotices(t, fleet, w)
		for _, job := range customerNoticeJobs(t, w) {
			require.NotContains(t, []rivertype.JobState{rivertype.JobStateCancelled, rivertype.JobStateDiscarded}, job.State, "notice job %d: %v", job.ID, job.Errors)
			if job.State != rivertype.JobStateCompleted {
				return false
			}
		}
		return true
	}, 30*time.Second, 100*time.Millisecond, "every held notice job completes once allowed")
}

// loggedFact is one fact of the merchant's log as it is stored (its money in
// native units): recorded_at in microseconds is the sequence its notice
// change carries.
type loggedFact struct {
	ID          string
	SubjectType string
	SubjectID   string
	Sequence    int64
	Data        models.NotificationData
}

// loggedFacts are the world's non-erased facts of eventType in log order.
func loggedFacts(t *testing.T, w *world, eventType string) []loggedFact {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT id, subject_type, COALESCE(subject_id, ''), recorded_at, data FROM "+pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()+
		" WHERE event_type = $1 AND erased_at IS NULL ORDER BY position", eventType)
	require.NoError(t, err)
	defer rows.Close()
	var out []loggedFact
	for rows.Next() {
		var f loggedFact
		var at time.Time
		var data []byte
		require.NoError(t, rows.Scan(&f.ID, &f.SubjectType, &f.SubjectID, &at, &data))
		require.NoError(t, json.Unmarshal(data, &f.Data))
		f.Sequence = at.UnixMicro()
		out = append(out, f)
	}
	require.NoError(t, rows.Err())
	return out
}

func retriesLeftOf(t *testing.T, item uinotify.Item) int {
	t.Helper()
	left, err := strconv.Atoi(noticeField(t, item.Data, "retries_left"))
	require.NoError(t, err, "the notice carries retries_left")
	return left
}

func TestIncidentNotices(t *testing.T) {
	t.Run("OR-J06-S162/an-incident-needing-a-person-is-published-to-the-merchants-operators-and-withdrawn-when-it-resolves", func(t *testing.T) {
		var box *operatorInbox
		a := newAuthorityWorld(t, withOperatorInbox(t, &box))
		startFleet(t, a.world)
		database := incidentDB(t, a.world)
		refused := incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused}
		subscription := uuid.NewString()
		raise(t, a.world, database, refused, incidents.Item{Key: subscription})
		incident := onlyIncident(t, a.world, incidents.RenewalStalled)
		require.True(t, incident.NeedsPerson)

		var notice uinotify.Item
		eventually(t, func() bool {
			notices := box.notices(t)
			if len(notices) != 1 {
				return false
			}
			notice = notices[0]
			return true
		}, 20*time.Second, 20*time.Millisecond, "the open incident is published to the merchant's operator")
		require.Equal(t, incidents.NoticeID(incident.ID.UUID(), incident.Episode), notice.Origin.ID)
		require.Equal(t, a.alpha.MerchantID().String(), notice.Origin.Scope)
		require.Equal(t, incidents.NoticeKindOf, notice.Kind)
		require.Equal(t, incident.Severity, notice.Severity)
		require.True(t, notice.ActionRequested)
		var data map[string]any
		require.NoError(t, json.Unmarshal(notice.Data, &data))
		require.Equal(t, incident.ID.String(), data["incident_id"])
		require.Equal(t, incidents.RenewalStalled, data["type"])
		require.Equal(t, incidents.RenewalRefused, data["subject"])
		require.Equal(t, "/billing/ops/incidents/"+incident.ID.String()+"#merchant="+a.alpha.MerchantID().String(), data["link"],
			"it links the merchant page relative to the console mount")
		require.NotEmpty(t, data["actions"], "and names what a person may do")
		require.Empty(t, accountNotices(t, box.store, a.alice.ID), "no customer is told")

		clearItem(t, a.world, database, incidents.RenewalStalled, subscription)
		eventually(t, func() bool { return len(box.notices(t)) == 0 }, 20*time.Second, 20*time.Millisecond,
			"resolved, its notice is withdrawn")
		_, err := box.store.Get(t.Context(), uinotify.Recipient{Audience: uinotify.AudienceUser, ID: box.operator}, notice.ID)
		require.ErrorIs(t, err, uinotify.ErrNotFound)

		// An incident OpenRails is repairing needs no person: no one is told.
		raise(t, a.world, database, incidents.Incident{Type: incidents.OperationUnsettled, Subject: incidents.OperationStuck, Repairing: true},
			incidents.Item{Key: uuid.NewString()})
		incidentNoticesDelivered(t, a.world)
		require.Empty(t, box.notices(t), "an incident needing no person is told to no one")

		// A grouped type's notice links its incidents of that type.
		raise(t, a.world, database, incidents.Incident{Type: incidents.OrphanUnplaced, Subject: "price.unmapped:psp:price_gold"},
			incidents.Item{Key: "subscription:" + uuid.NewString()})
		eventually(t, func() bool { return len(box.notices(t)) == 1 }, 20*time.Second, 20*time.Millisecond, "the orphans are told")
		require.NoError(t, json.Unmarshal(box.notices(t)[0].Data, &data))
		require.Equal(t, "/billing/ops/incidents?type="+incidents.OrphanUnplaced+"#merchant="+a.alpha.MerchantID().String(), data["link"])
	})

	t.Run("OR-J06-S186/an-incident-only-the-deployment-can-fix-is-told-to-it-and-hidden-from-the-merchant", func(t *testing.T) {
		var box *operatorInbox
		deployment := uuid.NewString()
		a := newAuthorityWorld(t, withOperatorInbox(t, &box), func(w *world) {
			p, err := box.store.Publisher(uinotify.Producer{Origin: uinotify.OriginScope{System: "openrails", Scope: "deployment"}, Visibility: uinotify.VisibilityTenant})
			require.NoError(t, err)
			w.deps.DeploymentNotifications = &embedded.DeploymentNotifications{
				Publisher: p,
				Operators: func(context.Context) ([]string, error) { return []string{deployment}, nil },
			}
		})
		startFleet(t, a.world)
		database := incidentDB(t, a.world)
		// told is the incident types of user's notices.
		told := func(user string) []string {
			var out []string
			for _, item := range accountNotices(t, box.store, user) {
				var data map[string]any
				require.NoError(t, json.Unmarshal(item.Data, &data))
				typ, _ := data["type"].(string)
				out = append(out, typ)
			}
			return out
		}

		// A cranker low on SOL holds alpha's pulls, but only the deployment
		// funds it; usage refused as expired is alpha's gate's to explain.
		raise(t, a.world, database, incidents.Incident{Type: incidents.SolanaCranker, Subject: incidents.CrankerLowGas}, incidents.Item{Key: "psp:cranker"})
		raise(t, a.world, database, incidents.Incident{Type: incidents.UsageBatchExpired, Subject: "stream:first..last"})
		cranker := onlyIncident(t, a.world, incidents.SolanaCranker)
		expired := onlyIncident(t, a.world, incidents.UsageBatchExpired)
		eventually(t, func() bool {
			return slices.Contains(told(deployment), incidents.SolanaCranker) && slices.Contains(told(box.operator), incidents.UsageBatchExpired)
		}, 20*time.Second, 20*time.Millisecond, "each is told to the operators who can fix it")
		incidentNoticesDelivered(t, a.world)
		require.Equal(t, []string{incidents.UsageBatchExpired}, told(box.operator), "alpha's operators hear of no incident they cannot fix")
		require.NotContains(t, told(deployment), incidents.UsageBatchExpired)
		require.Zero(t, incidentEvents(t, a.alpha, billing.HostEventIncidentOpened, cranker.ID), "nor does alpha's event stream")
		require.Equal(t, 1, incidentEvents(t, a.alpha, billing.HostEventIncidentOpened, expired.ID))

		// Alpha's staff, holding no root: permission, never reach the
		// cranker's, and resolve their own.
		staff := consoleStaff(t, a, "incident-manager", billing.MerchantConfigRead, billing.MerchantConfigManage)
		status, raw := a.request(t, http.MethodGet, "/v1/incidents?limit=100", staff, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), expired.ID.String())
		require.NotContains(t, string(raw), cranker.ID.String())
		for _, path := range []string{"/v1/incidents/" + cranker.ID.String(), "/v1/incidents/" + cranker.ID.String() + "/items"} {
			status, raw = a.request(t, http.MethodGet, path, staff, nil)
			require.Equal(t, http.StatusNotFound, status, "%s: %s", path, raw)
		}
		status, raw = a.request(t, http.MethodPost, "/v1/incidents/"+cranker.ID.String()+"/acknowledge", staff, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		status, raw = a.request(t, http.MethodPost, "/v1/incidents/"+expired.ID.String()+"/resolve", staff, billing.ResolveIncidentParams{Reason: "the gate's outage is over"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var resolved billing.Incident
		require.NoError(t, json.Unmarshal(raw, &resolved))
		require.Equal(t, billing.IncidentResolved, resolved.Status)
		eventually(t, func() bool { return len(told(box.operator)) == 0 }, 20*time.Second, 20*time.Millisecond, "resolved, its notice is withdrawn")
		require.Contains(t, told(deployment), incidents.SolanaCranker, "the cranker's stays with the deployment")

		row, err := incidents.Raise(t.Context(), database.GenDirectory(), incidents.Incident{Type: incidents.ReplicasDisagree, Subject: "deployment"})
		require.NoError(t, err)
		incidentNoticesDelivered(t, a.world)
		id := billing.IncidentID(row.ID).String()
		var data struct {
			Link    string
			Actions []struct{ Name, Path string }
		}
		for _, item := range accountNotices(t, box.store, deployment) {
			if item.Origin.ID == incidents.NoticeID(row.ID, row.Episode) {
				require.NoError(t, json.Unmarshal(item.Data, &data))
				break
			}
		}
		require.Equal(t, "/deployment/incidents/"+id, data.Link, "the deployment page is relative to the console mount")
		require.NotEmpty(t, data.Actions)
		for _, action := range data.Actions {
			require.Equal(t, "/v1/deployment/incidents/"+id+"/"+action.Name, action.Path)
		}
	})

	t.Run("OR-J06-S175/a-standalone-servers-incident-notice-links-its-consoles-incident-page", func(t *testing.T) {
		notices := filepath.Join(t.TempDir(), "notices.jsonl")
		w := newStandaloneWorld(t, func(c map[string]any) { c["Console"], c["Notices"] = true, notices })
		alpha := w.Merchants["alpha"].ID
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		raiseIn := func(in incidents.Incident, items ...incidents.Item) {
			in.Merchant = alpha.UUID()
			require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), alpha), func(ctx context.Context) error {
				_, err := incidents.Raise(ctx, database.Gen(ctx), in, items...)
				return err
			}))
		}
		// linkOf is the link of the incident notice the operator's inbox got
		// whose data matches.
		linkOf := func(t *testing.T, path string, match func(map[string]any) bool) string {
			t.Helper()
			var link string
			eventually(t, func() bool {
				raw, err := os.ReadFile(path)
				if err != nil {
					return false
				}
				for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
					var p struct {
						Kind string
						Data map[string]any
					}
					if json.Unmarshal(line, &p) == nil && p.Kind == incidents.NoticeKindOf && match(p.Data) {
						link, _ = p.Data["link"].(string)
						return true
					}
				}
				return false
			}, 30*time.Second, 100*time.Millisecond, "the server tells its operator")
			return link
		}

		raiseIn(incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused}, incidents.Item{Key: uuid.NewString()})
		var stalled string
		link := linkOf(t, notices, func(d map[string]any) bool {
			stalled, _ = d["incident_id"].(string)
			return d["type"] == incidents.RenewalStalled
		})
		require.Equal(t, w.URL+"/admin/billing/ops/incidents/"+stalled+"#merchant="+alpha.String(), link)
		// A grouped type's links its incidents of that type there.
		raiseIn(incidents.Incident{Type: incidents.OrphanUnplaced, Subject: "price.unmapped:psp:price_gold"},
			incidents.Item{Key: "subscription:" + uuid.NewString()})
		require.Equal(t, w.URL+"/admin/billing/ops/incidents?type="+incidents.OrphanUnplaced+"#merchant="+alpha.String(),
			linkOf(t, notices, func(d map[string]any) bool { return d["type"] == incidents.OrphanUnplaced }))

		t.Run("deployment notice with zero merchants", func(t *testing.T) {
			inboxDir := filepath.Join(t.TempDir(), "route")
			notices := filepath.Join(inboxDir, "notices.jsonl")
			w := newStandaloneWorld(t, func(c map[string]any) {
				c["Console"], c["ConsoleShell"], c["Notices"], c["ZeroMerchants"] = true, true, notices, true
			})
			require.Empty(t, w.Merchants)
			database, err := producerDB(w.pool, w.schema)
			require.NoError(t, err)
			fleet, err := river.NewClient(riverpgxv5.New(w.pool), &river.Config{Schema: w.schema + "_river"})
			require.NoError(t, err)
			jobs := pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()
			open := func(subject string, attempted, maxAttempts int) (string, int64) {
				t.Helper()
				ctx := t.Context()
				tx, err := w.pool.Begin(ctx)
				require.NoError(t, err)
				defer tx.Rollback(ctx)
				q := database.NewWithPgxTx(tx).Gen(ctx)
				row, err := incidents.Raise(ctx, q, incidents.Incident{Type: incidents.ReplicasDisagree, Subject: subject, Severity: incidents.Critical},
					incidents.Item{Key: subject})
				require.NoError(t, err)
				var jobID int64
				// River uses the failure history to calculate backoff.
				require.NoError(t, tx.QueryRow(ctx, "UPDATE "+jobs+` SET attempt = $1::int, max_attempts = $2,
					errors = ARRAY(SELECT jsonb_build_object('attempt', n, 'at', now(), 'error', 'publication failed', 'trace', '')
					               FROM generate_series(1, $1::int) AS n)
					WHERE kind = $3 AND args->>'incident_id' = $4 RETURNING id`,
					attempted, maxAttempts, incidents.NoticeKind, row.ID.String()).Scan(&jobID))
				require.NoError(t, tx.Commit(ctx))
				return billing.IncidentID(row.ID).String(), jobID
			}
			waitFor := func(id int64, state rivertype.JobState) *rivertype.JobRow {
				t.Helper()
				var job *rivertype.JobRow
				eventually(t, func() bool {
					var err error
					job, err = fleet.JobGet(t.Context(), id)
					require.NoError(t, err)
					return job.State == state
				}, 20*time.Second, 20*time.Millisecond, "deployment notice %d reaches %s", id, state)
				return job
			}
			const base = "/v1/deployment/incidents"
			retry := func(id string, jobID int64) {
				t.Helper()
				path := base + "/" + id + "/notices/" + strconv.FormatInt(jobID, 10) + "/retry"
				status, raw := w.request(t, http.MethodPost, path, w.AliceToken, nil)
				require.Equal(t, http.StatusNoContent, status, string(raw))
			}

			id, jobID := open("missing route", 0, 3)
			snoozed := waitFor(jobID, rivertype.JobStateScheduled)
			require.WithinDuration(t, riverNow(fleet).Add(time.Hour), snoozed.ScheduledAt, 10*time.Second)
			require.NoError(t, os.Mkdir(inboxDir, 0700))
			retry(id, jobID)
			delivered := waitFor(jobID, rivertype.JobStateCompleted)
			retry(id, jobID)
			require.Equal(t, delivered.Attempt, waitFor(jobID, rivertype.JobStateCompleted).Attempt)
			link := linkOf(t, notices, func(d map[string]any) bool { return d["incident_id"] == id })
			require.Equal(t, w.URL+"/admin/deployment/incidents/"+id, link)
			page, err := url.Parse(link)
			require.NoError(t, err)
			status, headers, raw := w.send(t, http.MethodGet, page.Path, w.AliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Contains(t, headers.Get("Content-Type"), "text/html")
			for _, path := range []string{base, base + "?scope=deployment", base + "/" + id} {
				status, raw := w.request(t, http.MethodGet, path, w.AliceToken, nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				require.Contains(t, string(raw), id)
			}
			for _, filter := range []struct{ name, value string }{{"scope", "merchant"}, {"psp_id", billing.PSPID(uuid.New()).String()}} {
				status, raw := w.request(t, http.MethodGet, base+"?"+filter.name+"="+filter.value, w.AliceToken, nil)
				require.Equal(t, http.StatusBadRequest, status, string(raw))
				require.Contains(t, string(raw), `"code":"invalid_param"`)
				require.Contains(t, string(raw), `"param":"`+filter.name+`"`)
			}

			for _, failure := range []struct {
				state                  rivertype.JobState
				attempted, maxAttempts int
			}{
				{rivertype.JobStateRetryable, 3, 5}, // Start late enough that River's backoff outlasts the test.
				{rivertype.JobStateDiscarded, 0, 1},
			} {
				// A directory at the inbox file's path fails publication until repaired.
				backup := notices + ".saved"
				require.NoError(t, os.Rename(notices, backup))
				require.NoError(t, os.Mkdir(notices, 0700))
				id, jobID := open(string(failure.state), failure.attempted, failure.maxAttempts)
				failed := waitFor(jobID, failure.state)
				require.NoError(t, os.Remove(notices))
				require.NoError(t, os.Rename(backup, notices))
				retry(id, jobID)
				require.Equal(t, failed.Attempt+1, waitFor(jobID, rivertype.JobStateCompleted).Attempt)
				require.Equal(t, w.URL+"/admin/deployment/incidents/"+id,
					linkOf(t, notices, func(d map[string]any) bool { return d["incident_id"] == id }))
			}
		})
	})

	t.Run("OR-J06-S192/critical-incident-delivery-retries-missing-routes-and-exports-failures", func(t *testing.T) {
		var box *operatorInbox
		var route changingOperatorChannel
		var logs capturedLogs
		reader := sdkmetric.NewManualReader()
		var rootReader, rootManager iam.Role
		a := newAuthorityWorldWithAuth(t, func(c *authkit.Config) {
			rootReader = c.Roles.Root.Role("notice-reader", mustPermission(t, string(billing.RootConfigRead)))
			rootManager = c.Roles.Root.Role("notice-manager", mustPermission(t, string(billing.RootConfigManage)))
		}, withOperatorInbox(t, &box), func(w *world) {
			w.deps.Notifications = &route
			w.deps.Meter = sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			w.deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		})
		fleet := quietFleet(t, a.world, 1)
		database := incidentDB(t, a.world)
		const typ = incidents.RenewalStalled
		open := func(subject string) (billing.Incident, int64) {
			t.Helper()
			raise(t, a.world, database, incidents.Incident{Type: typ, Subject: subject, Severity: incidents.Critical}, incidents.Item{Key: subject})
			found := incidentsOf(t, a.alpha, typ, subject, "")
			require.Len(t, found, 1)
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(incidents.NoticeKind).
				Where("args->>'incident_id' = @incident_id", river.NamedArgs{"incident_id": found[0].ID.UUID().String()}))
			require.NoError(t, err)
			require.Len(t, jobs.Jobs, 1)
			return found[0], jobs.Jobs[0].ID
		}
		waitFor := func(id int64, state rivertype.JobState) *rivertype.JobRow {
			t.Helper()
			var job *rivertype.JobRow
			eventually(t, func() bool {
				var err error
				job, err = fleet.JobGet(t.Context(), id)
				require.NoError(t, err)
				return job.State == state
			}, 20*time.Second, 20*time.Millisecond, "incident notice %d reaches %s", id, state)
			return job
		}
		wake := func(id int64) {
			t.Helper()
			_, err := fleet.JobRetry(t.Context(), id)
			require.NoError(t, err)
		}
		counts := func(want map[string]int64) {
			t.Helper()
			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &rm))
			got := map[string]int64{}
			for _, scope := range rm.ScopeMetrics {
				for _, m := range scope.Metrics {
					if m.Name != "openrails.incidents.delivery_failures" {
						continue
					}
					for _, p := range m.Data.(metricdata.Sum[int64]).DataPoints {
						outcome, ok := p.Attributes.Value("outcome")
						require.True(t, ok)
						require.ElementsMatch(t, []attribute.KeyValue{attribute.String("outcome", outcome.AsString()),
							attribute.String("type", typ), attribute.String("audience", "merchant")}, p.Attributes.ToSlice())
						got[outcome.AsString()] = p.Value
					}
				}
			}
			require.Equal(t, want, got)
		}

		ready := inboxChannels{store: box.store, operators: []string{box.operator}}.Channel(a.alpha.MerchantID())
		route.Store(&embedded.NotificationChannel{Merchant: ready.Merchant, Publisher: ready.Publisher})
		incident, id := open("route-restored")
		job := waitFor(id, rivertype.JobStateScheduled)
		require.WithinDuration(t, riverNow(fleet).Add(time.Hour), job.ScheduledAt, 10*time.Second)
		counts(map[string]int64{"missing": 1})
		require.Contains(t, logs.text(), `"incident_id":"`+incident.ID.String()+`"`)
		require.Contains(t, logs.text(), `"outcome":"missing"`)
		require.Empty(t, box.notices(t))

		route.Store(&embedded.NotificationChannel{Merchant: ready.Merchant, Operators: ready.Operators})
		wake(id)
		waitFor(id, rivertype.JobStateScheduled)
		counts(map[string]int64{"missing": 2})

		route.Store(ready)
		wake(id)
		waitFor(id, rivertype.JobStateCompleted)
		notices := box.notices(t)
		require.Len(t, notices, 1)
		require.Equal(t, incidents.NoticeID(incident.ID.UUID(), incident.Episode), notices[0].Origin.ID)
		require.Equal(t, string(incidents.Critical), notices[0].Severity)
		var data map[string]any
		require.NoError(t, json.Unmarshal(notices[0].Data, &data))
		spec, _ := incidents.Lookup(typ)
		require.Equal(t, spec.Label, data["label"])
		require.Equal(t, spec.Fix, data["fix"])
		require.Equal(t, spec.Label, data["title"])
		require.Equal(t, spec.Fix, data["body"])
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, incident.ID))
		counts(map[string]int64{"missing": 2})

		route.Store(nil)
		_, closedJob := open("closed-during-retry")
		waitFor(closedJob, rivertype.JobStateScheduled)
		counts(map[string]int64{"missing": 3})
		clearItem(t, a.world, database, typ, "closed-during-retry")
		wake(closedJob)
		waitFor(closedJob, rivertype.JobStateCompleted)
		counts(map[string]int64{"missing": 3})
		require.Len(t, box.notices(t), 1)

		route.Store(&embedded.NotificationChannel{
			Merchant:  ready.Merchant,
			Publisher: ready.Publisher,
			Operators: func(context.Context) ([]string, error) { return []string{"invalid-recipient"}, nil },
		})
		refusedIncident, refusedJob := open("refused")
		refused := waitFor(refusedJob, rivertype.JobStateCancelled)
		require.Contains(t, refused.Errors[0].Error, incidents.ErrRefused.Error())
		counts(map[string]int64{"missing": 3, "refused": 1})

		route.Store(nil)
		exhaustedIncident, exhaustedJob := open("route-still-missing")
		waitFor(exhaustedJob, rivertype.JobStateScheduled)
		jobs := pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()
		_, err := a.pool.Exec(t.Context(), "UPDATE "+jobs+" SET created_at = now() - interval '24 hours' WHERE id = $1", exhaustedJob)
		require.NoError(t, err)
		wake(exhaustedJob)
		exhausted := waitFor(exhaustedJob, rivertype.JobStateCancelled)
		require.Contains(t, exhausted.Errors[0].Error, "routing retry window exhausted")
		counts(map[string]int64{"missing": 4, "refused": 1, "exhausted": 1})

		operator := consoleStaff(t, a, "incident-notice-operator", billing.MerchantConfigManage)
		readerToken := consoleStaff(t, a, "incident-notice-reader", billing.MerchantConfigRead)
		retry := func(incident billing.Incident, jobID int64, token string, want int, code billing.ErrorCode) {
			t.Helper()
			path := "/v1/incidents/" + incident.ID.String() + "/notices/" + strconv.FormatInt(jobID, 10) + "/retry"
			status, raw := a.request(t, http.MethodPost, path, token, nil)
			require.Equal(t, want, status, string(raw))
			if code != "" {
				require.Contains(t, string(raw), `"code":"`+string(code)+`"`)
			}
		}
		route.Store(ready)
		retry(refusedIncident, refusedJob, readerToken, http.StatusForbidden, billing.CodePermissionRequired)
		retry(refusedIncident, refusedJob, a.alphaKey.Secret, http.StatusForbidden, billing.CodePersonRequired)
		retry(refusedIncident, exhaustedJob, operator, http.StatusNotFound, billing.CodeResourceNotFound)
		retry(refusedIncident, refusedJob, operator, http.StatusNoContent, "")
		retry(refusedIncident, refusedJob, operator, http.StatusNoContent, "")
		replayed := waitFor(refusedJob, rivertype.JobStateCompleted)
		require.Equal(t, refused.Attempt+1, replayed.Attempt)
		retry(refusedIncident, refusedJob, operator, http.StatusNoContent, "")
		require.Equal(t, replayed.Attempt, waitFor(refusedJob, rivertype.JobStateCompleted).Attempt)
		require.Equal(t, 1, incidentNoticeJobs(t, fleet, refusedIncident.ID))
		got := box.notices(t)
		require.Len(t, got, 2)
		wantID := incidents.NoticeID(refusedIncident.ID.UUID(), refusedIncident.Episode)
		require.True(t, slices.ContainsFunc(got, func(n uinotify.Item) bool { return n.Origin.ID == wantID }))

		clearItem(t, a.world, database, typ, "route-still-missing")
		retry(exhaustedIncident, exhaustedJob, operator, http.StatusConflict, billing.CodeResourceConflict)
		raise(t, a.world, database, incidents.Incident{Type: typ, Subject: "route-still-missing", Severity: incidents.Critical},
			incidents.Item{Key: "route-still-missing"})
		retry(exhaustedIncident, exhaustedJob, operator, http.StatusConflict, billing.CodeResourceConflict)
		require.Equal(t, exhausted.Attempt, waitFor(exhaustedJob, rivertype.JobStateCancelled).Attempt)

		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(a.alice.ID), rootManager)
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(a.bob.ID), rootReader)
		rootKey, err := a.auth.APIKeys().Create(t.Context(), iam.SystemIdentity(), iam.RootGroup(), iam.NewAPIKey{Name: "notice backend", Role: rootManager})
		require.NoError(t, err)
		deploymentRow, err := incidents.Raise(t.Context(), database.GenDirectory(), incidents.Incident{Type: incidents.ReplicasDisagree, Subject: "retry authorization", Severity: incidents.Critical})
		require.NoError(t, err)
		deploymentID := billing.IncidentID(deploymentRow.ID)
		queued, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(incidents.NoticeKind).
			Where("args->>'incident_id' = @incident_id", river.NamedArgs{"incident_id": deploymentRow.ID.String()}))
		require.NoError(t, err)
		require.Len(t, queued.Jobs, 1)
		deploymentJob := queued.Jobs[0].ID
		waitFor(deploymentJob, rivertype.JobStateScheduled)
		path := "/v1/deployment/incidents/" + deploymentID.String() + "/notices/" + strconv.FormatInt(deploymentJob, 10) + "/retry"
		status, raw := a.request(t, http.MethodPost, path, signIn(t, a.auth, a.bob).AccessToken, nil)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		status, raw = a.request(t, http.MethodPost, path, rootKey.Secret, nil)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"person_required"`)
		waitFor(deploymentJob, rivertype.JobStateScheduled)

		// An ops-audience incident is scoped to alpha and visible only to root.
		raise(t, a.world, database, incidents.Incident{Type: incidents.SolanaCranker, Subject: incidents.CrankerLowGas, Severity: incidents.Critical},
			incidents.Item{Key: "psp:cranker"})
		opsIncident := onlyIncident(t, a.world, incidents.SolanaCranker)
		queued, err = fleet.JobList(t.Context(), river.NewJobListParams().Kinds(incidents.NoticeKind).
			Where("args->>'incident_id' = @incident_id", river.NamedArgs{"incident_id": opsIncident.ID.UUID().String()}))
		require.NoError(t, err)
		require.Len(t, queued.Jobs, 1)
		opsJob := queued.Jobs[0].ID
		waitFor(opsJob, rivertype.JobStateScheduled)
		retry(opsIncident, opsJob, operator, http.StatusNotFound, billing.CodeResourceNotFound)
		retry(opsIncident, opsJob, signIn(t, a.auth, a.alice).AccessToken, http.StatusNoContent, "")
	})

	t.Run("OR-J06-S195/an-open-incident-follows-a-changed-operator-roster-and-closes-for-everyone-it-reached", func(t *testing.T) {
		refused := incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused}

		// The host's roster changes between delivery and resolution: the
		// operator who left is withdrawn from too.
		var box *operatorInbox
		var route changingOperatorChannel
		a := newAuthorityWorld(t, withOperatorInbox(t, &box), func(w *world) { w.deps.Notifications = &route })
		left, joined := uuid.NewString(), uuid.NewString()
		roster := func(ops ...string) *embedded.NotificationChannel {
			return inboxChannels{store: box.store, operators: ops}.Channel(a.alpha.MerchantID())
		}
		route.Store(roster(left))
		startFleet(t, a.world)
		database := incidentDB(t, a.world)
		subscription := uuid.NewString()
		raise(t, a.world, database, refused, incidents.Item{Key: subscription})
		eventually(t, func() bool { return len(accountNotices(t, box.store, left)) == 1 }, 20*time.Second, 20*time.Millisecond,
			"the open incident is published to the operator")
		route.Store(roster(joined))
		clearItem(t, a.world, database, incidents.RenewalStalled, subscription)
		incidentNoticesDelivered(t, a.world)
		require.Empty(t, accountNotices(t, box.store, left), "the operator who left holds no actionable notice of a resolved incident")
		require.Empty(t, accountNotices(t, box.store, joined))

		// The merchant document's operators change while it is open: the new
		// one is told and the old one's notice withdrawn, and resolving it
		// withdraws it from the new one.
		var endpoint *signedEndpoint
		before, after := uuid.NewString(), uuid.NewString()
		b := newAuthorityWorld(t, notificationsEndpoint(t, &endpoint), func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.Notifications.Operators = []string{before}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		fleet := startFleet(t, b.world)
		database = incidentDB(t, b.world)
		raise(t, b.world, database, refused, incidents.Item{Key: subscription})
		incident := onlyIncident(t, b.world, incidents.RenewalStalled)
		id := incidents.NoticeID(incident.ID.UUID(), incident.Episode)
		// latest is the last change of the notice addressed to recipient.
		latest := func(recipient string) *endpointChange {
			changes := endpoint.changes(id)
			for i := len(changes) - 1; i >= 0; i-- {
				if changes[i].Recipient.ID == recipient {
					return &changes[i]
				}
			}
			return nil
		}
		eventually(t, func() bool { c := latest(before); return c != nil && !c.Withdrawn }, 20*time.Second, 20*time.Millisecond,
			"the open incident is published to the document's operator")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		require.NoError(t, fleet.Stop(ctx))

		set := newReplicaSet(t, b.world, 2, func(_ int, cfg *embedded.Config, _ *embedded.Deps) {
			m := cfgMerchant(*cfg, "alpha")
			n := *m.Notifications
			n.Operators = []string{after}
			m.Notifications = &n
			setCfgMerchant(cfg, "alpha", m)
		})
		second := set.replicas[1]
		second.river = engineRiver(t, second.engine, billingWorkers(2))
		second.river.PeriodicJobs().Clear()
		require.NoError(t, second.engine.Start(t.Context()))
		mid := b.alpha.MerchantID()
		_, err := engine.Graph(second.engine).Runtime.MerchantConfig.Reload(merchant.WithID(t.Context(), mid), mid)
		require.NoError(t, err)
		eventually(t, func() bool {
			told, gone := latest(after), latest(before)
			return told != nil && !told.Withdrawn && told.ActionRequested && gone != nil && gone.Withdrawn
		}, 20*time.Second, 20*time.Millisecond, "the new operator is told of the open incident and the old one's notice is withdrawn")

		clearItem(t, b.world, database, incidents.RenewalStalled, subscription)
		eventually(t, func() bool { c := latest(after); return c != nil && c.Withdrawn }, 20*time.Second, 20*time.Millisecond,
			"resolved, it is withdrawn from the new operator")
		require.True(t, latest(before).Withdrawn)
	})
}
