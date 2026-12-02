//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/open-rails/user-intelligence/notify"
	notifypg "github.com/open-rails/user-intelligence/notify/postgres"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func accountInbox(t *testing.T, destination **notifypg.Store) func(*world) {
	t.Helper()
	return func(w *world) {
		schema := w.schema + "_inbox"
		_, err := w.pool.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
			require.NoError(t, err)
		})
		require.NoError(t, notifypg.Migrate(t.Context(), w.pool, schema))
		*destination, err = notifypg.New(w.pool, notifypg.Config{Schema: schema, Scope: "accounts"})
		require.NoError(t, err)
		w.deps.Notifications = &openrails.NotificationChannel{Sink: accountTestPublisher{store: *destination}, Recipient: func(_ context.Context, source openrails.NotificationRecipient) (string, bool, error) {
			return source.CustomerID.UUID().String(), source.Issuer == "" || source.Issuer == authtest.Issuer, nil
		}}
	}
}

// accountTestPublisher is the inbox's in-process channel (User Intelligence)
// for the merchant of the billing transaction: the store numbers each notice's
// versions as it applies them. Host/client authorization is the host's to test.
type accountTestPublisher struct{ store *notifypg.Store }

func (p accountTestPublisher) producer(ctx context.Context) (notify.Publisher, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	return p.store.Publisher(notify.Producer{Origin: notify.OriginScope{System: "openrails", Scope: mid.String()}, Visibility: notify.VisibilityTenant})
}

func (p accountTestPublisher) Publish(ctx context.Context, values []notify.Publication, transaction ...pgx.Tx) error {
	publisher, err := p.producer(ctx)
	if err != nil {
		return err
	}
	return publisher.Publish(ctx, values, transaction...)
}

func (p accountTestPublisher) Withdraw(ctx context.Context, values []notify.Withdrawal, transaction ...pgx.Tx) error {
	publisher, err := p.producer(ctx)
	if err != nil {
		return err
	}
	return publisher.Withdraw(ctx, values, transaction...)
}

func accountNotices(t *testing.T, store *notifypg.Store, user string) []notify.Item {
	t.Helper()
	page, err := store.List(t.Context(), notify.Recipient{Audience: notify.AudienceUser, ID: user}, notify.ListOptions{})
	require.NoError(t, err)
	return page.Items
}

func TestAccountNotificationChannel(t *testing.T) {
	t.Run("declined-renewal-publishes-once-and-paid-recovery-withdraws-unread", func(t *testing.T) {
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
		require.Empty(t, accountNotices(t, inbox, a.alice.ID), "routine enrollment is not an inbox message")
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.Advance(due.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "past_due")
		var item notify.Item
		require.Eventually(t, func() bool {
			items := accountNotices(t, inbox, a.alice.ID)
			if len(items) == 1 {
				item = items[0]
				return true
			}
			return false
		}, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, "subscription:"+sub.ID.UUID().String()+":payment_method_failed", item.Origin.ID)
		require.Equal(t, a.alpha.MerchantID().String(), item.Origin.Scope)
		require.Equal(t, "payment_method_failed", item.Kind)
		require.Nil(t, item.ReadAt)
		require.Empty(t, accountNotices(t, inbox, a.bob.ID))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		items := accountNotices(t, inbox, a.alice.ID)
		require.Len(t, items, 1)
		require.Equal(t, item.ID, items[0].ID, "retry before the due time must not duplicate the receipt")
		require.Equal(t, item.UpdatedAt, items[0].UpdatedAt, "a pass with no attempt changes nothing")
		p.core.SetDecline("4242", "")
		a.clock.Advance(24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewalSettled(t, a, p, sub, due)
		require.Eventually(t, func() bool { return len(accountNotices(t, inbox, a.alice.ID)) == 0 }, 20*time.Second, 20*time.Millisecond)
		_, err := inbox.Get(t.Context(), notify.Recipient{Audience: notify.AudienceUser, ID: a.alice.ID}, item.ID)
		require.ErrorIs(t, err, notify.ErrNotFound)
		facts, err := a.alpha.ListEvents(t.Context(), billing.EventListParams{Types: []string{"payment_method_failed"}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, facts.Events, 1, "withdrawing the inbox item must preserve the general billing fact")
	})

	t.Run("replacement-method-withdraws-the-method-request-before-payment", func(t *testing.T) {
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
		p.core.SetDecline("4242", "lost_card")
		a.clock.Advance(sub.CurrentPeriodEndsAt.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "awaiting_method")
		require.Eventually(t, func() bool { return len(accountNotices(t, inbox, a.alice.ID)) == 1 }, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, "payment_method_update_required", accountNotices(t, inbox, a.alice.ID)[0].Kind)
		method := saveMethod(t, a, p, a.aliceToken, "5556")
		status, raw := a.request(t, http.MethodPut, "/v1/me/subscriptions/"+sub.ID.String()+"/payment-method", a.aliceToken, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &method.ID})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Empty(t, accountNotices(t, inbox, a.alice.ID))
	})

	for _, tc := range []struct {
		name, decline, state, kind string
		expire                     bool
	}{
		{"failed-renewal", "insufficient_funds", "past_due", "payment_method_failed", false},
		{"invalid-method", "lost_card", "awaiting_method", "payment_method_update_required", false},
		{"expired-method-deadline", "lost_card", "awaiting_method", "payment_method_update_required", true},
	} {
		t.Run("cancellation-withdraws-obsolete-payment-request/"+tc.name, func(t *testing.T) {
			var inbox *notifypg.Store
			a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
			p.core.SetDecline("4242", tc.decline)
			a.clock.Advance(sub.CurrentPeriodEndsAt.Sub(a.clock.Now()))
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 2)
			waiting := subscriptionState(t, a, sub.ID, tc.state)
			items := accountNotices(t, inbox, a.alice.ID)
			require.Len(t, items, 1)
			require.Equal(t, tc.kind, items[0].Kind)
			require.Nil(t, items[0].ReadAt)
			if tc.expire {
				enableLifecycleMaintenance(t, a)
				require.NotNil(t, waiting.Dunning)
				require.NotNil(t, waiting.Dunning.FinalRetryAt)
				a.clock.Advance(waiting.Dunning.FinalRetryAt.Sub(a.clock.Now()) + time.Microsecond)
				runRegistered(t, fleet, "openrails.billing_pass", 2)
			} else {
				status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{"reason": "Stop renewal after the failed charge"})
				require.Equal(t, http.StatusOK, status, string(raw))
			}
			subscriptionState(t, a, sub.ID, "canceled")
			_, err := inbox.Get(t.Context(), notify.Recipient{Audience: notify.AudienceUser, ID: a.alice.ID}, items[0].ID)
			require.ErrorIs(t, err, notify.ErrNotFound, "an ended renewal must not keep asking the customer to repair its payment")
			facts, err := a.alpha.ListEvents(t.Context(), billing.EventListParams{Types: []string{tc.kind}, Limit: 100})
			require.NoError(t, err)
			require.Len(t, facts.Events, 1)
		})
	}

	t.Run("held-collection-does-not-resolve-an-existing-payment-request", func(t *testing.T) {
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.Advance(sub.CurrentPeriodEndsAt.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "past_due")
		// The operator has not armed terminal lifecycle actions. The next
		// nonrecoverable decline is held for verification, not paid or canceled.
		p.core.SetDecline("4242", "stolen_card")
		a.clock.Advance(24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Eventually(t, func() bool {
			findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.block.destructive"})
			return err == nil && len(findings.Items) == 1
		}, 20*time.Second, 20*time.Millisecond, "the new provider outcome must commit before the export")
		subscriptionState(t, a, sub.ID, "past_due")
		items := accountNotices(t, inbox, a.alice.ID)
		require.Len(t, items, 1, "uncertain provider state is not recovery evidence")
		require.Equal(t, "subscription:"+sub.ID.UUID().String()+":payment_method_failed", items[0].Origin.ID)
	})
}

func TestInvoiceNotificationRecovery(t *testing.T) {
	for _, disposition := range []string{"partial-then-paid", "waived", "uncollectible", "funded-credit"} {
		t.Run(disposition, func(t *testing.T) {
			var inbox *notifypg.Store
			a, p, customer := usageBillingWorld(t, false, accountInbox(t, &inbox))
			p.core.SetDecline("4242", "202")
			oneUsage(t, a.alpha, usageInput(customer, "declined-usage", 3))
			// The day's usage posts as its threshold invoice is billed: the
			// invoice covers one instant and still duns on the shortest cycle.
			a.clock.Advance(time.Hour)
			fleet := startFleet(t, a.world)
			runUsageDue(t, fleet)
			require.Eventually(t, func() bool { return len(accountNotices(t, inbox, a.alice.ID)) == 1 }, 20*time.Second, 20*time.Millisecond)
			item := accountNotices(t, inbox, a.alice.ID)[0]
			invoice := oneUsageInvoice(t, a, customer)
			require.Equal(t, "invoice:"+invoice.ID.UUID().String()+":"+item.Kind, item.Origin.ID)
			require.Nil(t, item.ReadAt)
			var err error
			switch disposition {
			case "partial-then-paid":
				_, err = a.alpha.RecordExternalPayment(t.Context(), billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 10_000_000, TransactionID: "bank-part-one"})
				require.NoError(t, err)
				require.Len(t, accountNotices(t, inbox, a.alice.ID), 1, "partial payment leaves an unresolved amount")
				_, err = a.alpha.RecordExternalPayment(t.Context(), billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 20_000_000, TransactionID: "bank-part-two"})
			case "waived":
				_, err = a.alpha.WaiveInvoiceBalance(t.Context(), invoice.ID)
			case "uncollectible":
				_, err = a.alpha.MarkInvoiceUncollectible(t.Context(), invoice.ID)
			case "funded-credit":
				_, err = a.alpha.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 30_000_000, Source: "notification-test", SourceID: "repay-usage"}})
			}
			require.NoError(t, err)
			after := oneUsageInvoice(t, a, customer)
			if disposition == "uncollectible" {
				require.Equal(t, billing.InvoiceUncollectible, after.Status)
				require.EqualValues(t, 30_000_000, after.Usage.AmountDue)
				require.Len(t, accountNotices(t, inbox, a.alice.ID), 1, "stopped collection does not erase debt")
			} else {
				expected := billing.InvoicePaid
				if disposition == "waived" {
					expected = billing.InvoiceVoid
				}
				require.Equal(t, expected, after.Status)
				require.Zero(t, after.Usage.AmountDue)
				_, err = inbox.Get(t.Context(), notify.Recipient{Audience: notify.AudienceUser, ID: a.alice.ID}, item.ID)
				require.ErrorIs(t, err, notify.ErrNotFound, "settled or waived debt must retire the request")
			}
			facts, err := a.alpha.ListEvents(t.Context(), billing.EventListParams{Types: []string{item.Kind}, Limit: 100})
			require.NoError(t, err)
			require.Len(t, facts.Events, 1, "resolution preserves the declined collection fact")
			p.money(t, 0, 0)
		})
	}
	t.Run("renewal-authentication-request-is-withdrawn-after-confirmation", func(t *testing.T) {
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
		p.core.SetDecline("4242", "auth")
		a.clock.Advance(sub.CurrentPeriodEndsAt.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Eventually(t, func() bool { return len(accountNotices(t, inbox, a.alice.ID)) == 1 }, 20*time.Second, 20*time.Millisecond)
		item := accountNotices(t, inbox, a.alice.ID)[0]
		require.Equal(t, "payment_authentication_required", item.Kind)
		var data billing.NotificationData
		require.NoError(t, json.Unmarshal(item.Data, &data))
		status, raw := a.request(t, http.MethodGet, "/v1/me/invoices/"+data.InvoiceID.String(), a.aliceToken, nil)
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
		require.Empty(t, accountNotices(t, inbox, a.alice.ID))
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

// subscriptionNotices are the producer ids of kinds on each subscription, sorted.
func subscriptionNotices(subs []billing.Subscription, kinds ...string) []string {
	var ids []string
	for _, sub := range subs {
		for _, kind := range kinds {
			ids = append(ids, "subscription:"+sub.ID.UUID().String()+":"+kind)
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

// A notice is current state under its deterministic id: OpenRails publishes it
// when the state changes and withdraws it when the state clears, remembering
// nothing it published; the inbox numbers its versions.
func TestNoticesFollowState(t *testing.T) {
	t.Run("OR-J39-S49/two-subscriptions-on-one-expired-card-show-and-clear-their-notices", func(t *testing.T) {
		var inbox *notifypg.Store
		v := newVaultCards(t, false, true, accountInbox(t, &inbox))
		method := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
		subs := []billing.Subscription{
			v.subscribe(t, v.aliceToken, "card-a", 24, 23_000_000, method),
			v.subscribe(t, v.aliceToken, "card-b", 24, 17_000_000, method),
		}
		fleet := startVaultFleet(t, v)
		checkAhead(t, v, fleet, 1)
		old := v.token(t, "1111")

		// The card has expired: both renewals decline, the vault has no new
		// card, and each subscription asks for one.
		v.journal.core.SetDecline("1111", "223")
		v.clock.Advance(renewalsDue(subs).Sub(v.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		for _, sub := range subs {
			subscriptionState(t, v.authorityWorld, sub.ID, "awaiting_method")
		}
		require.Eventually(t, func() bool { return refreshJobsDeclinedDone(t, fleet) }, 20*time.Second, 20*time.Millisecond)
		require.Eventually(t, func() bool {
			return slices.Equal(noticeIDs(t, inbox, v.alice.ID), subscriptionNotices(subs, "payment_method_failed", "payment_method_update_required"))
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
		_, err := fleet.Insert(t.Context(), paymentmethods.StoredCardRefreshArgs{MerchantID: v.alpha.MerchantID().UUID(), PaymentMethodID: method.ID.UUID(), CheckedAt: &checked}, nil)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			card := v.card(t, method)
			return card.Card.Last4 != nil && *card.Card.Last4 == "4242"
		}, 20*time.Second, 20*time.Millisecond, "the vault reissues the card")
		require.Eventually(t, func() bool {
			return slices.Equal(noticeIDs(t, inbox, v.alice.ID), subscriptionNotices(subs, "payment_method_failed"))
		}, 20*time.Second, 20*time.Millisecond, "the replacement withdraws the card notices")

		// Both renewals are paid on the new card: the payment notices go.
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		for _, sub := range subs {
			subscriptionState(t, v.authorityWorld, sub.ID, "active")
		}
		require.Eventually(t, func() bool { return len(noticeIDs(t, inbox, v.alice.ID)) == 0 }, 20*time.Second, 20*time.Millisecond)

		// A later failure is a new problem under the same ids, and shows.
		v.journal.core.SetDecline("4242", "202")
		renewed := make([]billing.Subscription, len(subs))
		for i, sub := range subs {
			current, err := v.alpha.GetSubscription(t.Context(), sub.ID)
			require.NoError(t, err)
			renewed[i] = *current
		}
		v.clock.Advance(renewalsDue(renewed).Sub(v.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		for _, sub := range subs {
			subscriptionState(t, v.authorityWorld, sub.ID, "past_due")
		}
		require.Eventually(t, func() bool {
			return slices.Equal(noticeIDs(t, inbox, v.alice.ID), subscriptionNotices(subs, "payment_method_failed"))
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
		args := paymentmethods.StoredCardRefreshArgs{MerchantID: v.alpha.MerchantID().UUID(), PaymentMethodID: method.ID.UUID(), Declined: true}
		opts := args.InsertOpts()
		opts.ScheduledAt = time.Now().Add(time.Hour)
		running, err := fleet.Insert(t.Context(), args, &opts)
		require.NoError(t, err)
		_, err = v.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{v.schema + "_river", "river_job"}.Sanitize()+
			" SET state = 'running', attempt = 1, attempted_at = now(), attempted_by = ARRAY['another-worker'] WHERE id = $1", running.Job.ID)
		require.NoError(t, err)

		// The renewal declines as expired: its own refresh, queued after the
		// running one, finds no new card and asks for one, in the case.
		v.journal.core.SetDecline("1111", "223")
		v.clock.Advance(sub.CurrentPeriodEndsAt.Sub(v.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, v.authorityWorld, sub.ID, "awaiting_method")
		require.Eventually(t, func() bool {
			return slices.Equal(noticeIDs(t, inbox, v.alice.ID), subscriptionNotices([]billing.Subscription{sub}, "payment_method_failed", "payment_method_update_required"))
		}, 20*time.Second, 20*time.Millisecond, "the decline's own refresh asks for a card")
		// River records a job completed a moment after its work commits.
		after := 0
		require.Eventually(t, func() bool {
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
				var queued paymentmethods.StoredCardRefreshArgs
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
		recipient := notify.Recipient{Audience: notify.AudienceUser, ID: a.alice.ID}
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.Advance(sub.CurrentPeriodEndsAt.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		waiting := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, waiting.Dunning)
		require.NotNil(t, waiting.Dunning.RetriesLeft)
		require.NotNil(t, waiting.Dunning.NextRetryAt)
		require.Greater(t, *waiting.Dunning.RetriesLeft, 1)
		retriesLeft := func(item notify.Item) int {
			var data billing.NotificationData
			require.NoError(t, json.Unmarshal(item.Data, &data))
			require.NotNil(t, data.RetriesLeft)
			return *data.RetriesLeft
		}
		var first notify.Item
		require.Eventually(t, func() bool {
			items := accountNotices(t, inbox, a.alice.ID)
			if len(items) == 1 {
				first = items[0]
				return true
			}
			return false
		}, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, "subscription:"+sub.ID.UUID().String()+":payment_method_failed", first.Origin.ID)
		require.Equal(t, *waiting.Dunning.RetriesLeft, retriesLeft(first), "the notice tells the retries the subscription has left")
		_, err := inbox.SetRead(t.Context(), recipient, first.ID, true)
		require.NoError(t, err)

		// The next retry declines too: the same notice now has one retry fewer.
		a.clock.Advance(waiting.Dunning.NextRetryAt.Sub(a.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		var second notify.Item
		require.Eventually(t, func() bool {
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
		facts, err := a.alpha.ListEvents(t.Context(), billing.EventListParams{Types: []string{"payment_method_failed"}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, facts.Events, 1, "one email a dunning case: the retry updates the inbox only")
	})

	t.Run("OR-J39-S51/a-payment-notice-stays-while-provider-dunning-turns-unverified", func(t *testing.T) {
		var inbox *notifypg.Store
		a, accounts, sub := stripePastDueMembership(t, accountInbox(t, &inbox))
		key := "subscription:" + sub.ID.UUID().String() + ":payment_method_failed"
		// Stripe's failed renewal is shown, as OpenRails published it.
		publisher, err := inbox.Publisher(notify.Producer{Origin: notify.OriginScope{System: "openrails", Scope: a.alpha.MerchantID().String()}, Visibility: notify.VisibilityTenant})
		require.NoError(t, err)
		require.NoError(t, publisher.Publish(t.Context(), []notify.Publication{{RecipientID: a.alice.ID, ID: key, Kind: "payment_method_failed",
			Data: json.RawMessage(`{"retry_status":"unknown"}`), CreatedAt: a.clock.Now()}}))
		require.Equal(t, []string{key}, noticeIDs(t, inbox, a.alice.ID))

		// Its grace ends with no word from Stripe: the due pass unverifies it
		// and asks Stripe, whose answer is held so the state read is the due
		// pass's own.
		var grace *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT grace_ends_at FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE id = $1",
			sub.ID.UUID()).Scan(&grace))
		require.NotNil(t, grace)
		a.clock.Advance(grace.Add(time.Minute).Sub(a.clock.Now()))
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
		subscriptionState(t, a, sub.ID, "unverified")
		require.Equal(t, []string{key}, noticeIDs(t, inbox, a.alice.ID), "an unverified renewal is no evidence: its notice stays")
	})

	t.Run("OR-J39-S52/a-renewals-authentication-notice-is-withdrawn-when-its-retried-invoice-closes", func(t *testing.T) {
		var inbox *notifypg.Store
		a, p, sub := purchasedMembershipWith(t, 7*24, accountInbox(t, &inbox))
		p.core.SetDecline("4242", "auth")
		a.clock.Advance(sub.CurrentPeriodEndsAt.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		var item notify.Item
		require.Eventually(t, func() bool {
			items := accountNotices(t, inbox, a.alice.ID)
			if len(items) == 1 {
				item = items[0]
				return true
			}
			return false
		}, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, "payment_authentication_required", item.Kind)
		var data billing.NotificationData
		require.NoError(t, json.Unmarshal(item.Data, &data))
		invoiceID := data.InvoiceID.UUID()
		key := "invoice:" + invoiceID.String() + ":payment_authentication_required"
		require.Equal(t, key, item.Origin.ID)

		// The authentication is abandoned and the renewal retried on a new
		// attempt, which leaves the invoice processing with no error.
		var awaited, psp uuid.UUID
		var rail string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT i.attempt_id, i.psp_id, x.rail FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+" i JOIN "+
			pgx.Identifier{a.schema, "collection_attempts"}.Sanitize()+" x ON x.merchant_id = i.merchant_id AND x.id = i.attempt_id WHERE i.id = $1", invoiceID).Scan(&awaited, &psp, &rail))
		rt := embedded.Graph(a.engine).Runtime
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		mid, retry := a.alpha.MerchantID().UUID(), uuid.New()
		abandoned := billing.PaymentFailure{Reason: "authentication_abandoned", Message: "The customer never authenticated the renewal."}
		require.NoError(t, rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := rt.DB.NewWithPgxTx(tx)
			if err := invoices.RenewalUnpaid(ctx, d, mid, invoiceID, awaited, abandoned, a.clock.Now()); err != nil {
				return err
			}
			invoice, err := d.Gen(ctx).LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid, ID: invoiceID})
			if err != nil {
				return err
			}
			return invoices.StartRenewalAttempt(ctx, d.Gen(ctx), invoice, retry, psp, rail, nil, a.clock.Now())
		}))
		require.Contains(t, noticeIDs(t, inbox, a.alice.ID), key, "a retry resolves nothing")

		// The subscription ends and the retry moves no money: the renewal is
		// void, and its authentication request goes with it.
		_, err := a.alpha.CancelSubscription(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "Membership ends now", RevokeAccess: true})
		require.NoError(t, err)
		subscriptionState(t, a, sub.ID, "canceled")
		require.NoError(t, rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return invoices.RenewalUnpaid(ctx, rt.DB.NewWithPgxTx(tx), mid, invoiceID, retry, abandoned, a.clock.Now())
		}))
		voided, err := a.alpha.GetInvoice(t.Context(), billing.InvoiceID(invoiceID))
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceVoid, voided.Status)
		require.NotContains(t, noticeIDs(t, inbox, a.alice.ID), key, "the attempt that awaited the customer is the evidence")
	})

	t.Run("OR-J39-S53/a-restored-subscription-withdraws-its-access-ended-notice", func(t *testing.T) {
		var inbox *notifypg.Store
		a := ccbillWebhookWorld(t, accountInbox(t, &inbox))
		price := ccbillMemberPrice(t, a.alpha)
		erin := authtest.NewUser(t, a.auth)
		now := a.clock.Now().UTC().Truncate(time.Second)
		due := now.Add(-25 * time.Hour)
		const ref = "0556677889900112233"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customerOf(erin), price, ref[1:], "0812233445566778806", due))
		status, body := ccbillNotice(t, a, "Cancellation", map[string]any{"subscriptionId": ref, "reason": "user", "source": "webAdmin", "timestamp": due.Add(-24 * time.Hour).Format(time.DateTime)})
		require.Equal(t, http.StatusOK, status, body)
		canceled := onlySubscription(t, a.alpha, customerOf(erin))
		require.Equal(t, billing.SubscriptionStatus("canceled"), canceled.Status)
		key := "subscription:" + canceled.ID.UUID().String() + ":premium_ended"
		require.Eventually(t, func() bool { return slices.Equal(noticeIDs(t, inbox, erin.ID), []string{key}) }, 20*time.Second, 20*time.Millisecond,
			"the member is told its access ended")

		// The member reactivates and CCBill's rebill restores the subscription.
		status, body = ccbillNotice(t, a, "UserReactivation", map[string]any{"subscriptionId": ref, "transactionId": "0912233445566778806"})
		require.Equal(t, http.StatusOK, status, body)
		status, body = ccbillNotice(t, a, "RenewalSuccess", map[string]any{"subscriptionId": ref, "transactionId": "0912233445566778807",
			"billedAmount": "10.00", "billedCurrencyCode": "840", "timestamp": now.Format(time.DateTime), "nextRenewalDate": now.Add(720 * time.Hour).Format(time.DateOnly),
			"cardType": "VISA", "last4": "1111"})
		require.Equal(t, http.StatusOK, status, body)
		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, a.alpha, customerOf(erin)).Status)
		require.Eventually(t, func() bool { return len(noticeIDs(t, inbox, erin.ID)) == 0 }, 20*time.Second, 20*time.Millisecond,
			"the restored access withdraws the access-ended notice")
	})
}
