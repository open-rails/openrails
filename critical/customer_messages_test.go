//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	eventloghelpers "github.com/open-rails/helpers/eventlog"
	"github.com/open-rails/helpers/message"
	"github.com/open-rails/helpers/message/email"
	"github.com/open-rails/helpers/smtp"
	"github.com/open-rails/helpers/smtp/smtptest"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/open-rails/user-intelligence/inbox"
	"github.com/open-rails/user-intelligence/outbox"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

const receiptEvent = "one_off_purchase_completed"

func TestEventLog(t *testing.T) {
	t.Run("OR-J39-S97/a-retained-test-fact-keeps-its-book-label-after-deletion", func(t *testing.T) {
		w := newWorld(t, withoutEventStore, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.Environment = billing.MerchantEnvironmentTest
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		database := configuredDB(t, w)
		mid := w.alpha.MerchantID()
		hostFact(t, database, mid, "retained-test-fact")
		read := func() billing.Event {
			t.Helper()
			page, err := eventlog.List(t.Context(), database, mid, currency.Registry{}, billing.EventListParams{}, time.Now())
			require.NoError(t, err)
			require.Len(t, page.Data, 1)
			return page.Data[0]
		}
		before := read()
		require.Equal(t, billing.MerchantEnvironmentTest, before.Environment)
		_, err := database.GenDirectory().SoftDeletePlatformMerchant(t.Context(), mid.UUID())
		require.NoError(t, err)
		after := read()
		require.Equal(t, before.ID, after.ID)
		require.Equal(t, before.Environment, after.Environment)
	})

	t.Run("OR-J39-S36/a-merchant-purge-clears-notification-facts-and-a-reader-reads-on", func(t *testing.T) {
		w := newWorld(t, withoutEventStore)
		ctx := t.Context()
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		mid := w.alpha.MerchantID()
		customer := uuid.New()
		for range 2 {
			fact := models.NotificationEvent{ID: uuid.New(), CustomerID: customer, EventType: receiptEvent}
			require.NoError(t, database.MerchantTx(merchant.WithID(ctx, mid), func(ctx context.Context, tx pgx.Tx) error {
				return subscriptions.CreateNotificationIfAbsent(ctx, database.NewWithPgxTx(tx), &fact)
			}))
		}
		events := pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()
		var positions []int64
		var ids []string
		require.NoError(t, w.pool.QueryRow(ctx, "SELECT array_agg(position ORDER BY position), array_agg(id ORDER BY position) FROM "+events+" WHERE merchant_id = $1 AND source = 'notification'", mid.UUID()).Scan(&positions, &ids))
		require.Len(t, positions, 2)
		// External ListEvents returns host facts only; once caught up its cursor
		// rests on the stream head, which is the trailing notification fact.
		page, err := eventlog.List(ctx, database, mid, currency.Registry{}, billing.EventListParams{Limit: 10}, time.Now())
		require.NoError(t, err)
		for _, e := range page.Data {
			require.Equal(t, "host", e.Source, "internal notification facts are excluded from external ListEvents")
		}
		require.False(t, page.HasMore)
		head, err := database.GenDirectory().GetEventLogStream(ctx, mid.UUID())
		require.NoError(t, err)
		require.Equal(t, ids[1], head.HeadID, "the cursor rests on the trailing notification fact")

		require.NoError(t, database.DataPool().MerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
			return hostevents.Record(ctx, gen.New(tx), hostevents.Fact{
				MerchantID: mid.UUID(), EventType: string(billing.HostEventMandateRevoked), SubjectType: "mandate",
				SubjectID: uuid.New(), OccurredAt: time.Now(), Data: []byte(`{}`), DedupeKey: "after-notifications",
			})
		}))

		setControl(t, w, "destructive_armed", true, mid)
		purge := func(out any, args ...string) {
			stdout, err := hostCLICommand(t, w, nil, append([]string{"merchant", "purge", "--merchant", merchantRef(w.alpha.MerchantID()), "--by", "critical operator"}, args...)...).Output()
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(stdout, out))
		}
		var inventory billing.MerchantPurgeInventory
		purge(&inventory)
		require.Equal(t, 2, inventory.RowCounts["eventlog_events"])
		var purged billing.MerchantPurge
		purge(&purged, "--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase, "--expect-rows", fmt.Sprint(inventory.TotalRows))
		require.Equal(t, inventory.TotalRows, purged.Rows)

		next, err := eventlog.List(ctx, database, mid, currency.Registry{}, billing.EventListParams{Cursor: page.NextCursor}, time.Now())
		require.NoError(t, err, "a cursor resting on a purged notification fact reads on")
		require.Len(t, next.Data, 1)
		require.Equal(t, "host", next.Data[0].Source)
		require.Equal(t, hostevents.ID("after-notifications"), next.Data[0].ID)
		require.False(t, next.HasMore)
		var erasedPositions []int64
		var erasedIDs []string
		require.NoError(t, w.pool.QueryRow(ctx, "SELECT array_agg(position ORDER BY position), array_agg(id ORDER BY position) FROM "+events+" WHERE merchant_id = $1 AND source = 'notification' AND erased_at IS NOT NULL AND subject_id IS NULL AND data = '{}'::jsonb", mid.UUID()).Scan(&erasedPositions, &erasedIDs))
		require.Equal(t, positions, erasedPositions)
		require.Equal(t, ids, erasedIDs)
		remaining, err := database.GenDirectory().CountMerchantNotificationFacts(ctx, mid.UUID())
		require.NoError(t, err)
		require.Zero(t, remaining, "the inventory counts only notification facts a purge would still clear")
	})
	t.Run("OR-J39-S35/a-cursor-past-retention-expires-and-a-caught-up-one-reads-on", func(t *testing.T) {
		w := newWorld(t, withoutEventStore)
		ctx := t.Context()
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		mid := w.alpha.MerchantID()
		appendFact := func(key string) {
			t.Helper()
			require.NoError(t, database.DataPool().MerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
				return hostevents.Record(ctx, gen.New(tx), hostevents.Fact{
					MerchantID: mid.UUID(), EventType: string(billing.HostEventMandateRevoked), SubjectType: "mandate",
					SubjectID: uuid.New(), OccurredAt: time.Now(), Data: []byte(`{}`), DedupeKey: key,
				})
			}))
		}
		start, err := invoke[*billing.EventPage](ctx, w.alpha, "ListEvents", billing.EventListParams{})
		require.NoError(t, err)
		require.Empty(t, start.Data)
		require.NotEmpty(t, start.NextCursor)
		appendFact("old-1")
		appendFact("old-2")
		middle, err := invoke[*billing.EventPage](ctx, w.alpha, "ListEvents", billing.EventListParams{Cursor: start.NextCursor, Limit: 1})
		require.NoError(t, err)
		require.Len(t, middle.Data, 1)
		require.Equal(t, hostevents.ID("old-1"), middle.Data[0].ID)
		appendFact("old-3")
		caughtUp, err := invoke[*billing.EventPage](ctx, w.alpha, "ListEvents", billing.EventListParams{Cursor: middle.NextCursor})
		require.NoError(t, err)
		require.Len(t, caughtUp.Data, 2)
		require.Equal(t, hostevents.ID("old-3"), caughtUp.Data[1].ID)
		require.False(t, caughtUp.HasMore)
		head, err := database.GenDirectory().GetEventLogStream(ctx, mid.UUID())
		require.NoError(t, err)
		require.Equal(t, int64(3), head.Position)
		require.Equal(t, hostevents.ID("old-3"), head.HeadID)

		events := pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()
		_, err = w.pool.Exec(ctx, "ALTER TABLE "+events+" DISABLE TRIGGER eventlog_immutable")
		require.NoError(t, err)
		aged, err := w.pool.Exec(ctx, "UPDATE "+events+" SET recorded_at = recorded_at - interval '91 days', occurred_at = occurred_at - interval '91 days' WHERE merchant_id = $1", mid.UUID())
		require.NoError(t, err)
		require.Equal(t, int64(3), aged.RowsAffected())
		_, err = w.pool.Exec(ctx, "ALTER TABLE "+events+" ENABLE TRIGGER eventlog_immutable")
		require.NoError(t, err)
		requireExpired := func() {
			t.Helper()
			for _, cursor := range []string{start.NextCursor, middle.NextCursor} {
				_, err := invoke[*billing.EventPage](ctx, w.alpha, "ListEvents", billing.EventListParams{Cursor: cursor})
				var refusal *billing.StatusError
				require.ErrorAs(t, err, &refusal)
				require.Equal(t, http.StatusGone, refusal.Status)
				require.Equal(t, billing.CodeEventCursorExpired, refusal.Code)
			}
		}
		requireExpired()
		page, err := invoke[*billing.EventPage](ctx, w.alpha, "ListEvents", billing.EventListParams{Cursor: caughtUp.NextCursor})
		require.NoError(t, err)
		require.Empty(t, page.Data)
		n, err := eventlog.Prune(ctx, database, time.Now(), 1000)
		require.NoError(t, err)
		require.Equal(t, 3, n)
		stream, err := database.GenDirectory().GetEventLogStream(ctx, mid.UUID())
		require.NoError(t, err)
		require.Equal(t, head.Position, stream.PrunedThrough)
		requireExpired()
		appendFact("new-1")
		appendFact("new-2")
		appendFact("old-1")
		page, err = invoke[*billing.EventPage](ctx, w.alpha, "ListEvents", billing.EventListParams{Cursor: caughtUp.NextCursor})
		require.NoError(t, err)
		require.Len(t, page.Data, 3)
		require.Equal(t, hostevents.ID("new-1"), page.Data[0].ID)
		require.Equal(t, hostevents.ID("new-2"), page.Data[1].ID)
		require.Equal(t, hostevents.ID("old-1"), page.Data[2].ID)
		require.False(t, page.HasMore)
	})
	t.Run("OR-J39-S34/prune-skips-a-merchant-whose-stream-is-held-and-prunes-the-rest", func(t *testing.T) {
		w := newWorld(t, withoutEventStore)
		ctx := t.Context()
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		alpha, beta := w.alpha.MerchantID(), w.beta.MerchantID()
		for _, mid := range []billing.MerchantID{alpha, beta} {
			require.NoError(t, database.DataPool().MerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
				return hostevents.Record(ctx, gen.New(tx), hostevents.Fact{
					MerchantID: mid.UUID(), EventType: string(billing.HostEventMandateRevoked), SubjectType: "mandate",
					SubjectID: uuid.New(), OccurredAt: time.Now(), Data: []byte(`{}`), DedupeKey: "expired",
				})
			}))
		}
		events := pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()
		_, err = w.pool.Exec(ctx, "ALTER TABLE "+events+" DISABLE TRIGGER eventlog_immutable")
		require.NoError(t, err)
		expired := make(map[billing.MerchantID]int)
		for i, mid := range []billing.MerchantID{alpha, beta} {
			aged, err := w.pool.Exec(ctx, "UPDATE "+events+" SET recorded_at = recorded_at - $2::int * interval '1 day', occurred_at = occurred_at - $2::int * interval '1 day' WHERE merchant_id = $1", mid.UUID(), 92-i)
			require.NoError(t, err)
			expired[mid] = int(aged.RowsAffected())
			require.Positive(t, expired[mid])
		}
		_, err = w.pool.Exec(ctx, "ALTER TABLE "+events+" ENABLE TRIGGER eventlog_immutable")
		require.NoError(t, err)
		alphaStream, err := database.GenDirectory().GetEventLogStream(ctx, alpha.UUID())
		require.NoError(t, err)
		betaStream, err := database.GenDirectory().GetEventLogStream(ctx, beta.UUID())
		require.NoError(t, err)

		hostCtx := merchant.WithID(ctx, alpha)
		raw, err := w.pool.Begin(hostCtx)
		require.NoError(t, err)
		defer func() { _ = raw.Rollback(context.Background()) }()
		host := database.NewWithPgxTx(raw)
		require.NoError(t, hostevents.Record(hostCtx, host.Gen(hostCtx), hostevents.Fact{
			MerchantID: alpha.UUID(), EventType: string(billing.HostEventMandateRevoked), SubjectType: "mandate",
			SubjectID: uuid.New(), OccurredAt: time.Now(), Data: []byte(`{}`), DedupeKey: "held",
		}))

		pruneCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		started := time.Now()
		n, err := eventlog.Prune(pruneCtx, database, time.Now(), 1000)
		require.Less(t, time.Since(started), 8*time.Second, "a held stream must not stall the pass")
		require.ErrorContains(t, err, alpha.UUID().String())
		require.ErrorContains(t, err, "lock timeout")
		require.Equal(t, expired[beta], n)
		count := func(mid billing.MerchantID) int {
			var n int
			require.NoError(t, w.pool.QueryRow(ctx, "SELECT count(*) FROM "+events+" WHERE merchant_id = $1", mid.UUID()).Scan(&n))
			return n
		}
		require.Zero(t, count(beta))
		require.Equal(t, expired[alpha], count(alpha))
		stream, err := database.GenDirectory().GetEventLogStream(ctx, beta.UUID())
		require.NoError(t, err)
		require.Equal(t, betaStream.Position, stream.PrunedThrough)
		stream, err = database.GenDirectory().GetEventLogStream(ctx, alpha.UUID())
		require.NoError(t, err)
		require.Equal(t, alphaStream.PrunedThrough, stream.PrunedThrough)

		require.NoError(t, raw.Rollback(ctx))
		n, err = eventlog.Prune(pruneCtx, database, time.Now(), 1000)
		require.NoError(t, err)
		require.Equal(t, expired[alpha], n)
		require.Zero(t, count(alpha))
		stream, err = database.GenDirectory().GetEventLogStream(ctx, alpha.UUID())
		require.NoError(t, err)
		require.Equal(t, alphaStream.Position, stream.PrunedThrough)
	})
	t.Run("OR-J39-S33/invalid-event-queries-answer-invalid-query-naming-the-parameter", func(t *testing.T) {
		a := newAuthorityWorld(t)
		types := make([]string, eventloghelpers.MaxTypes+1)
		for i := range types {
			types[i] = fmt.Sprintf("event.%d", i)
		}
		for _, tc := range []struct {
			query   billing.EventListParams
			param   string
			message string
		}{
			{billing.EventListParams{Limit: 501}, "limit", "limit must be between 1 and 500"},
			{billing.EventListParams{Types: types}, "type", fmt.Sprintf("at most %d types", eventloghelpers.MaxTypes)},
			{billing.EventListParams{Types: []string{"invoice.paid", "balance_low"}}, "type", "type balance_low is a customer notification; the event stream carries balance.low"},
			{billing.EventListParams{Types: []string{"usage_charged"}}, "type", "the event stream carries no type usage_charged"},
		} {
			for _, client := range []*openrails.Client{a.alphaRemote, a.alpha} {
				_, err := invoke[*billing.EventPage](t.Context(), client, "ListEvents", tc.query)
				var refusal *billing.StatusError
				require.ErrorAs(t, err, &refusal)
				require.Equal(t, http.StatusBadRequest, refusal.Status)
				require.Equal(t, billing.CodeInvalidQuery, refusal.Code)
				require.Equal(t, tc.param, deref(refusal.Param))
				require.Equal(t, tc.message, refusal.Message)
				require.NotContains(t, refusal.Message, "eventlog:")
			}
		}
	})
	t.Run("OR-J39-S37/every-host-fact-decodes-into-its-exported-type", func(t *testing.T) {
		a, p := newPaymentWorld(t, lowAt600)
		product, price := publicSale(t, a, "typed-facts", amount("10 USD"), nil)
		publicPurchase(t, a, p, price.ID, 1, 10_000_000, "typed-paid")
		declined := billFor(t, a, "typed-declined", price.ID)
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+declined.ID.String()+"/pay", a.aliceToken,
			billing.PayParams{ExpectedTotal: decUSD(10_000_000), Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "0002", Decline: "insufficient_funds"})}},
			map[string]string{"Idempotency-Key": "typed-declined"})
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		_, err := invoke[*billing.Invoice](t.Context(), a.alphaRemote, "VoidInvoice", declined.ID)
		require.NoError(t, err)
		abandoned := openPurchase(t, a, price.ID, 1)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+abandoned.ID.String()+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))

		meterForCapture(t, a.world)
		customer, _ := fundedCustomer(t, a.world)
		spend(t, a.alpha, customer, "typed-low", 400)
		spend(t, a.alpha, customer, "typed-depleted", 600)
		_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", product.ID, billing.UpdateProductParams{Entitlements: catalog.Value([]string{"library:read", "library:write"})})
		require.NoError(t, err)

		events := eventLog(t, a.alpha)
		requireTypedHostFacts(t, events)
		seen := map[billing.HostEventType]bool{}
		for _, event := range events {
			if event.Source == "host" {
				seen[billing.HostEventType(event.Type)] = true
			}
		}
		for _, kind := range []billing.HostEventType{billing.HostEventPaymentSettled, billing.HostEventInvoicePaid, billing.HostEventInvoicePaymentFailed,
			billing.HostEventInvoiceVoided, billing.HostEventCheckoutSessionCreated, billing.HostEventCheckoutSessionCompleted, billing.HostEventCheckoutSessionExpired,
			billing.HostEventBalanceLow, billing.HostEventBalanceDepleted, billing.HostEventProductEntitlementsChanged} {
			require.True(t, seen[kind], "missing %s", kind)
		}
	})
}

func requireTypedHostFacts(t *testing.T, events []billing.Event) {
	t.Helper()
	types := map[billing.HostEventType]func() any{
		billing.HostEventPaymentSettled:             func() any { return new(billing.PaymentSettledEvent) },
		billing.HostEventPaymentRefunded:            func() any { return new(billing.PaymentRefundedEvent) },
		billing.HostEventPaymentFailed:              func() any { return new(billing.PaymentFailedEvent) },
		billing.HostEventInvoiceCreated:             func() any { return new(billing.InvoiceHostEvent) },
		billing.HostEventInvoiceFinalized:           func() any { return new(billing.InvoiceHostEvent) },
		billing.HostEventInvoicePaid:                func() any { return new(billing.InvoiceHostEvent) },
		billing.HostEventInvoiceRequiresAction:      func() any { return new(billing.InvoiceHostEvent) },
		billing.HostEventInvoicePaymentFailed:       func() any { return new(billing.InvoiceHostEvent) },
		billing.HostEventInvoiceVoided:              func() any { return new(billing.InvoiceHostEvent) },
		billing.HostEventInvoiceMarkedUncollectible: func() any { return new(billing.InvoiceHostEvent) },
		billing.HostEventSubscriptionCreated:        func() any { return new(billing.SubscriptionHostEvent) },
		billing.HostEventSubscriptionUpdated:        func() any { return new(billing.SubscriptionHostEvent) },
		billing.HostEventSubscriptionRenewed:        func() any { return new(billing.SubscriptionHostEvent) },
		billing.HostEventSubscriptionCanceled:       func() any { return new(billing.SubscriptionHostEvent) },
		billing.HostEventSubscriptionPastDue:        func() any { return new(billing.SubscriptionHostEvent) },
		billing.HostEventSubscriptionResumed:        func() any { return new(billing.SubscriptionHostEvent) },
		billing.HostEventSubscriptionEnded:          func() any { return new(billing.SubscriptionHostEvent) },
		billing.HostEventDisputeCreated:             func() any { return new(billing.DisputeHostEvent) },
		billing.HostEventDisputeUpdated:             func() any { return new(billing.DisputeHostEvent) },
		billing.HostEventDisputeClosed:              func() any { return new(billing.DisputeHostEvent) },
		billing.HostEventCustomerCreated:            func() any { return new(billing.CustomerHostEvent) },
		billing.HostEventCustomerUpdated:            func() any { return new(billing.CustomerHostEvent) },
		billing.HostEventCustomerErased:             func() any { return new(billing.CustomerErasedHostEvent) },
		billing.HostEventPaymentMethodAttached:      func() any { return new(billing.PaymentMethodHostEvent) },
		billing.HostEventPaymentMethodDetached:      func() any { return new(billing.PaymentMethodHostEvent) },
		billing.HostEventPaymentMethodUpdated:       func() any { return new(billing.PaymentMethodHostEvent) },
		billing.HostEventCreditGrantCreated:         func() any { return new(billing.CreditGrantHostEvent) },
		billing.HostEventCreditGrantRevoked:         func() any { return new(billing.CreditGrantHostEvent) },
		billing.HostEventCreditGrantExpired:         func() any { return new(billing.CreditGrantHostEvent) },
		billing.HostEventCheckoutSessionCreated:     func() any { return new(billing.CheckoutSessionHostEvent) },
		billing.HostEventCheckoutSessionCompleted:   func() any { return new(billing.CheckoutSessionHostEvent) },
		billing.HostEventCheckoutSessionExpired:     func() any { return new(billing.CheckoutSessionHostEvent) },
		billing.HostEventDelinquencyGrace:           func() any { return new(billing.DelinquencyHostEvent) },
		billing.HostEventDelinquencyEntered:         func() any { return new(billing.DelinquencyHostEvent) },
		billing.HostEventDelinquencyCleared:         func() any { return new(billing.DelinquencyHostEvent) },
		billing.HostEventBalanceLow:                 func() any { return new(billing.BalanceHostEvent) },
		billing.HostEventBalanceDepleted:            func() any { return new(billing.BalanceHostEvent) },
		billing.HostEventReceivableHigh:             func() any { return new(billing.ReceivableHostEvent) },
		billing.HostEventProductEntitlementsChanged: func() any { return new(billing.ProductEntitlementsChangedEvent) },
		billing.HostEventMandateRevoked:             func() any { return new(billing.MandateHostEvent) },
		billing.HostEventPSPStale:                   func() any { return new(billing.PSPHostEvent) },
		billing.HostEventPSPRecovered:               func() any { return new(billing.PSPHostEvent) },
		billing.HostEventIncidentOpened:             func() any { return new(billing.IncidentHostEvent) },
		billing.HostEventIncidentUpdated:            func() any { return new(billing.IncidentHostEvent) },
		billing.HostEventIncidentResolved:           func() any { return new(billing.IncidentHostEvent) },
	}
	for _, event := range events {
		require.Equal(t, "host", event.Source, "external event log exposes host facts only: %s", event.Type)
		require.True(t, strings.HasPrefix(event.ID, "evt_"), "new host event id prefix: %s", event.ID)
		t.Logf("fact %s %s", event.Type, event.Data)
		constructor, ok := types[billing.HostEventType(event.Type)]
		require.True(t, ok, "unknown host type %s", event.Type)
		payload := constructor()
		require.NoError(t, json.Unmarshal(event.Data, payload), "%s", event.Type)
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		var original, encoded map[string]any
		require.NoError(t, json.Unmarshal(event.Data, &original))
		require.NoError(t, json.Unmarshal(raw, &encoded))
		require.NotContains(t, original, "account_id", "duplicate account_id dropped from host events: %s", event.Type)
		for key, value := range original {
			if key == "account_issuer" {
				continue
			}
			require.Contains(t, encoded, key, "%s", event.Type)
			require.Equal(t, value, encoded[key], "%s %s", event.Type, key)
		}
	}
}

// notInEventStream: the event stream carries no fact of a customer
// notification's type, and refuses a filter on it.
func notInEventStream(t *testing.T, client *openrails.Client, notification string) {
	t.Helper()
	_, err := invoke[*billing.EventPage](t.Context(), client, "ListEvents", billing.EventListParams{Types: []string{notification}})
	var refusal *billing.StatusError
	require.ErrorAs(t, err, &refusal, "a filter on %s is refused", notification)
	require.Equal(t, billing.CodeInvalidQuery, refusal.Code)
	require.Equal(t, "type", deref(refusal.Param))
	for _, e := range eventLog(t, client) {
		require.NotEqual(t, notification, e.Type, "notification facts stay off the event stream")
	}
}

// eventsAbout are client's host events of kind about subject, in log order.
func eventsAbout(t *testing.T, client *openrails.Client, kind billing.HostEventType, subject string) []billing.Event {
	t.Helper()
	var out []billing.Event
	for _, e := range eventsOf(t, client, string(kind)) {
		if e.Subject.ID == subject {
			out = append(out, e)
		}
	}
	return out
}

func eventLog(t *testing.T, client *openrails.Client) []billing.Event {
	t.Helper()
	if w, ok := worldsByMerchant.Load(client.MerchantID()); ok {
		balancesChecked(t, w.(*world))
	}
	var events []billing.Event
	params := billing.EventListParams{Limit: 500}
	for {
		page, err := invoke[*billing.EventPage](t.Context(), client, "ListEvents", params)
		require.NoError(t, err)
		events = append(events, page.Data...)
		if !page.HasMore {
			return events
		}
		params.Cursor = page.NextCursor
	}
}

func TestCustomerMessages(t *testing.T) {
	t.Run("OR-J39-S43/an-enabled-renewal-email-shows-the-amount-charged", func(t *testing.T) {
		mail := &alertMailbox{}
		on := true
		a, p, sub := purchasedMembershipWith(t, 7*24, withDirectEmail(t, mail), func(w *world) {
			declareMessages(w, billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"subscription_renewed": {Enabled: &on}}})
		})
		executeEngineRenewal(t, a, sub)
		renewalSettled(t, a, p, sub, *sub.CurrentPeriodEndsAt)
		liveMoney(t, a.world)
		startFleet(t, a.world)
		receipt := sentAbout(t, a, mail, "subscription_renewed", "Your subscription to Alpha has renewed")
		same(t, []string{"amount=Amount"}, shownFields(receipt))
		for key, want := range map[string]string{"amount": "10.00 USD", "currency": "USD", "product_name": "Membership", "subscription_id": sub.ID.String()} {
			same(t, want, receipt.Value(key), key)
		}
	})
	t.Run("OR-J39-S68/a-provider-read-renewal-notice-carries-the-amount-charged", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub := nmiMembershipOn(t, a, p, catalog.Field[int]{})
		due := *sub.CurrentPeriodEndsAt
		p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(due.Add(25 * time.Hour))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		nmiRenewalReadback(t, a, p, sub)
		renewed := scheduledNotices(t, a.alpha, "subscription_renewed", sub.CustomerID)
		require.Len(t, renewed, 1)
		require.NotNil(t, renewed[0].Amount, "the renewal NMI's read found names what it charged")
		require.Equal(t, decUSD(10_000_000), *renewed[0].Amount)
		same(t, catalog.Currency("USD"), renewed[0].Currency)
	})
	t.Run("OR-J39-S69/a-provider-read-renewal-that-applies-a-scheduled-downgrade-names-the-new-tier", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub := nmiMembershipOn(t, a, p, catalog.Value(168), func(s *nmimock.Schedule) { s.Plan, s.Custom = "", true })
		_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("nmi-level"), TierRank: catalog.Value(2)})
		require.NoError(t, err)
		lower, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-lite", DisplayName: "NMI lite", TierGroup: ptr("nmi-level"), TierRank: 1, Entitlements: []string{"nmi:lite"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: lower.ID, Key: "nmi-lite-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "nmi-lite-downgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		due := *sub.CurrentPeriodEndsAt
		p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		require.NoError(t, p.persist(t.Context()))
		a.clock.advanceTo(due.Add(25 * time.Hour))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && *current.PriceID == price.ID && current.CurrentPeriodStartsAt.Equal(due)
		}, 20*time.Second, 20*time.Millisecond)
		renewed := scheduledNotices(t, a.alpha, "subscription_renewed", sub.CustomerID)
		require.Len(t, renewed, 1)
		require.True(t, renewed[0].DowngradeApplied, "the renewal NMI's read found applied the scheduled downgrade")
		same(t, "NMI lite", renewed[0].ToProductName)
	})
	t.Run("OR-J39-S09/each-cancellation-cause-sends-one-confirmation-in-its-words", func(t *testing.T) {
		t.Run("the-customer-canceled", func(t *testing.T) {
			mail := &alertMailbox{}
			a, _, sub := purchasedMembershipWith(t, 7*24, withDirectEmail(t, mail), alphaProfile)
			status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
			require.Equal(t, http.StatusOK, status, string(raw))
			liveMoney(t, a.world)
			startFleet(t, a.world)
			confirmation := sentAbout(t, a, mail, "subscription_canceled", "You canceled your subscription to Alpha")
			text := mailText(confirmation)
			require.Contains(t, text, "This confirms that you canceled your subscription to Membership.")
			require.Contains(t, text, "You keep your access until ")
			require.Contains(t, text, "You won't be charged again.")
			require.Contains(t, text, "Changed your mind? You can resume it before it ends.")
			require.Equal(t, &message.Link{Label: "Resume your subscription", URL: "https://alpha.example/billing"}, confirmation.Link)
		})
		t.Run("staff-canceled", func(t *testing.T) {
			mail := &alertMailbox{}
			a, _, sub := purchasedMembershipWith(t, 7*24, withDirectEmail(t, mail), alphaProfile)
			_, err := a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "Merchant ends future service"})
			require.NoError(t, err)
			liveMoney(t, a.world)
			startFleet(t, a.world)
			confirmation := sentAbout(t, a, mail, "subscription_canceled", "Your subscription to Alpha was canceled")
			text := mailText(confirmation)
			require.Contains(t, text, "Your subscription to Membership was canceled by Alpha.")
			require.Contains(t, text, "You won't be charged again.")
			require.Contains(t, text, "If you didn't expect this, please contact us.")
			require.Equal(t, &message.Link{Label: "Contact us", URL: "https://alpha.example/help"}, confirmation.Link)
			require.NotContains(t, text, "resume")
		})
		t.Run("a-usage-invoices-collection-stopped-after-failed-payments", func(t *testing.T) {
			mail := &alertMailbox{}
			a, p, customer := usageBillingWorld(t, false, withDirectEmail(t, mail), alphaProfile)
			p.core.SetDecline("4242", "252")
			oneUsage(t, a.alpha, usageInput(customer, "stolen-card-usage", 3))
			a.clock.Advance(time.Hour)
			// The collection's message is held until the PSP is live.
			fleet, held := heldFleet(t, a.world)
			runUsageDue(t, fleet)
			eventually(t, func() bool { return factEmitted(t, a.alpha, "invoice_collection_stopped", customer) },
				30*time.Second, 20*time.Millisecond, "the stopped collection records its fact")
			liveMoney(t, a.world)
			held.send(t, fleet)
			confirmation := sentAbout(t, a, mail, "invoice_collection_stopped", "We stopped charging your card for Alpha")
			require.Contains(t, mailText(confirmation), "Your bank told us your card can no longer be charged, so we have stopped trying to collect the 30.00 USD you owe.")
			require.Equal(t, "https://alpha.example/billing", confirmation.Link.URL)
			// The collection attempt names its outcome's fact, so a replayed
			// outcome records the same one.
			facts := loggedFacts(t, a.world, "invoice_collection_stopped")
			require.Len(t, facts, 1)
			stopped := uuid.MustParse(strings.TrimPrefix(facts[0].ID, "ntf_"))
			rows, err := a.pool.Query(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1", a.alpha.MerchantID().UUID())
			require.NoError(t, err)
			intents, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
			require.NoError(t, err)
			require.True(t, slices.ContainsFunc(intents, func(id uuid.UUID) bool { return uuidutil.ChildV7(id, "collection_outcome") == stopped }),
				"the fact's id derives from its collection attempt")
		})
	})
	t.Run("OR-J39-S10/a-scheduled-price-change-sends-its-notice", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _, sub := purchasedMembershipWith(t, 7*24, withDirectEmail(t, mail), alphaProfile)
		target, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: "membership-week-repriced", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000), BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)}})
		require.NoError(t, err)
		migration, err := a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, EffectiveAt: *sub.CurrentPeriodEndsAt, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		liveMoney(t, a.world)
		startFleet(t, a.world)
		notice := sentAbout(t, a, mail, "subscription_reprice_scheduled", "The price of your subscription to Alpha is changing")
		text := mailText(notice)
		require.Contains(t, text, "The price of your Membership subscription is changing from 10.00 USD to 12.00 USD, starting "+sub.CurrentPeriodEndsAt.UTC().Format("January 2, 2006")+".")
		require.Contains(t, text, "If you'd rather not continue, you can cancel before then.")
		require.Equal(t, &message.Link{Label: "Manage your subscription", URL: "https://alpha.example/billing"}, notice.Link)
	})
	t.Run("OR-J39-S11/a-refund-sends-one-refund-receipt", func(t *testing.T) {
		t.Run("staff-refund", func(t *testing.T) {
			mail := &alertMailbox{}
			a, p := newPaymentWorld(t, withDirectEmail(t, mail))
			armDestructive(t, a, true)
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, saleInput(t, a, p), map[string]string{"Idempotency-Key": "refunded-purchase"})
			require.Equal(t, http.StatusCreated, status, string(raw))
			invoice := paidCheckoutInvoice(t, a, raw)
			require.NotNil(t, invoice.Payment.PaymentID)
			params := billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Customer asked"}
			first, err := a.alpha.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, params, openrails.WithIdempotencyKey("receipt-refund"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, first.Status)
			replay, err := a.alpha.Payments().Refund(t.Context(), *invoice.Payment.PaymentID, params, openrails.WithIdempotencyKey("receipt-refund"))
			require.NoError(t, err)
			require.Equal(t, first.ID, replay.ID)
			liveMoney(t, a.world)
			startFleet(t, a.world)
			receipt := sentAbout(t, a, mail, "refund_completed", "Your refund from Alpha")
			require.Contains(t, mailText(receipt), "We refunded 10.00 USD for Sale.")
			require.True(t, factEmitted(t, a.alpha, "refund_completed", customerOf(a.alice)))
		})
		t.Run("provider-reported-refund", func(t *testing.T) {
			mail := &alertMailbox{}
			a := ccbillWebhookWorld(t, withDirectEmail(t, mail), func(w *world) { w.posture = "limited" })
			price := ccbillMemberPrice(t, a.alpha)
			now := a.clock.Now().UTC().Truncate(time.Second)
			const ref, sale = "556677889900112244", "0812233445566778822"
			importLegacyCCBill(t, a, now)(legacyCCBillMember(customerOf(a.alice), price, ref, sale, now.Add(5*24*time.Hour)))
			for range 2 {
				status, body := ccbillNotice(t, a, "Refund", map[string]any{"subscriptionId": ref, "transactionId": sale,
					"amount": "3.00", "currencyCode": "840", "reason": "customer request", "timestamp": now.Add(-time.Hour).Format(time.DateTime)})
				require.Equal(t, http.StatusOK, status, body)
			}
			liveMoney(t, a.world)
			startFleet(t, a.world)
			receipt := sentAbout(t, a, mail, "refund_completed", "Your refund from Alpha")
			require.Contains(t, mailText(receipt), "We refunded 3.00 USD")
		})
	})
	t.Run("OR-J39-S13/a-subscription-ended-by-failed-payments-sends-one-confirmation", func(t *testing.T) {
		mail := &alertMailbox{}
		a, p, sub := purchasedMembershipWith(t, 7*24, withDirectEmail(t, mail), alphaProfile)
		enableLifecycleMaintenance(t, a)
		// The purchase's messages end on the test PSP; the decline's are held
		// until the PSP is live.
		fleet, held := heldFleet(t, a.world)
		held.send(t, fleet)
		p.core.SetDecline("4242", "stolen_card")
		a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "ended")
		liveMoney(t, a.world)
		held.send(t, fleet)
		confirmation := sentAbout(t, a, mail, "subscription_ended", "Your subscription to Alpha has ended")
		text := mailText(confirmation)
		require.Contains(t, text, "Your bank told us your card can no longer be charged, so your subscription to Membership has ended.")
		require.Contains(t, text, "You won't be charged again.")
		require.Contains(t, text, "We'd love to have you back. Subscribe again any time.")
		require.Equal(t, &message.Link{Label: "Subscribe again", URL: "https://alpha.example/billing"}, confirmation.Link)
		require.Len(t, mail.to(a.alice.Email), 1, "the ending is the one message")
		require.True(t, factEmitted(t, a.alpha, "payment_method_failed", customerOf(a.alice)), "the failure that ended it is confirmed by the ending")
	})
	t.Run("OR-J39-S14/a-staff-cancel-that-ends-access-now-sends-one-confirmation", func(t *testing.T) {
		mail := &alertMailbox{}
		// The cancel lands 200ns into the microsecond its period starts,
		// which the stored start loses: the period it saves still ends after
		// it starts.
		inMicrosecond := func(w *world) { w.clock.Advance(time.Duration((1200 - w.clock.Now().Nanosecond()%1000) % 1000)) }
		a, _, sub := purchasedMembershipWith(t, 7*24, withDirectEmail(t, mail), alphaProfile, inMicrosecond)
		_, err := a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "Terms violation", RevokeAccess: true})
		require.NoError(t, err)
		liveMoney(t, a.world)
		startFleet(t, a.world)
		confirmation := sentAbout(t, a, mail, "subscription_ended", "Your subscription to Alpha was canceled")
		text := mailText(confirmation)
		require.Contains(t, text, "Your subscription to Membership was canceled by Alpha.")
		require.Contains(t, text, "Your access ended on ")
		require.Contains(t, text, "You won't be charged again.")
		require.Equal(t, &message.Link{Label: "Contact us", URL: "https://alpha.example/help"}, confirmation.Link)
		require.False(t, factEmitted(t, a.alpha, "subscription_canceled", customerOf(a.alice)), "access ended with the cancel: one fact, one confirmation")
	})
	t.Run("OR-J39-S15/a-refund-that-revokes-access-sends-its-receipt-and-no-ending", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _, sub := purchasedMembershipWith(t, 7*24, withDirectEmail(t, mail), alphaProfile)
		armDestructive(t, a, true)
		a.clock.Advance(time.Hour)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		_, err = a.alpha.Payments().Refund(t.Context(), paid.Items[0].ID, billing.RefundPaymentParams{Full: true, Reason: "Refund, not a cancel"}, openrails.WithIdempotencyKey("refund-not-cancel"))
		require.NoError(t, err)
		current := subscriptionState(t, a, sub.ID, "active")
		require.Nil(t, current.CanceledAt, "a refund never cancels")
		// The convergence notify pass records the revoked period's end.
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		alice := customerOf(a.alice)
		id := alice.UUID()
		_, err = converge.NewConvergeEngine(database, a.clock).Converge(merchant.WithID(t.Context(), a.alpha.MerchantID()), converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &id})
		require.NoError(t, err)
		liveMoney(t, a.world)
		startFleet(t, a.world)
		receipt := sentAbout(t, a, mail, "refund_completed", "Your refund from Alpha")
		require.Contains(t, mailText(receipt), "We refunded 10.00 USD")
		eventually(t, func() bool { return factEmitted(t, a.alpha, "subscription_ended", alice) },
			20*time.Second, 50*time.Millisecond, "the refunded period's access end is recorded")
		messageJobsSettled(t, a.world, -1)
		require.Empty(t, ofCategory(mail.to(a.alice.Email), "subscription_ended"), "a refund's access end confirms nothing by default")
		require.False(t, factEmitted(t, a.alpha, "subscription_canceled", alice))
	})
	t.Run("OR-J39-S21/a-declined-checkout-sends-nothing-by-default-and-names-its-psp", func(t *testing.T) {
		decline := func(t *testing.T, a *authorityWorld, transaction string) {
			t.Helper()
			status, body := ccbillNotice(t, a, "NewSaleFailure", map[string]any{"transactionId": transaction, "email": a.alice.Email, "username": a.alice.Username,
				"flexId": "critical-flex", "billedCurrencyCode": "840", "failureCode": "15", "failureReason": "Insufficient funds"})
			require.Equal(t, http.StatusOK, status, body)
		}
		t.Run("off-by-default", func(t *testing.T) {
			mail := &alertMailbox{}
			a := ccbillWebhookWorld(t, withDirectEmail(t, mail), func(w *world) { w.posture = "limited" })
			decline(t, a, "0912233445566778801")
			liveMoney(t, a.world)
			startFleet(t, a.world)
			messageJobsSettled(t, a.world, -1)
			require.True(t, factEmitted(t, a.alpha, "payment_method_failed", customerOf(a.alice)))
			require.Empty(t, mail.all(), "the checkout page told the customer")
		})
		t.Run("turned-on-on-a-sandbox-psp", func(t *testing.T) {
			mail := &alertMailbox{}
			on := true
			a := ccbillWebhookWorld(t, withDirectEmail(t, mail), func(w *world) {
				w.posture = "limited"
				declareMessages(w, billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"payment_method_failed": {Enabled: &on}}})
			})
			decline(t, a, "0912233445566778802")
			startFleet(t, a.world)
			require.True(t, factEmitted(t, a.alpha, "payment_method_failed", customerOf(a.alice)))
			messageJobsSettled(t, a.world, -1)
			require.Empty(t, mail.all(), "the decline names its sandbox PSP")
		})
	})
	t.Run("OR-J39-S22/a-refund-found-more-than-a-week-late-sends-no-receipt", func(t *testing.T) {
		// refundFound is alice's sale refunded at the provider and found late
		// after it by the refresh, which reads on from where its last pass,
		// at the sale, stopped; with its messages sent.
		refundFound := func(t *testing.T, late time.Duration) (*authorityWorld, *alertMailbox) {
			t.Helper()
			mail := &alertMailbox{}
			a, p := newPaymentWorld(t, withDirectEmail(t, mail))
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, saleInput(t, a, p), map[string]string{"Idempotency-Key": "refunded-at-the-provider"})
			require.Equal(t, http.StatusCreated, status, string(raw))
			invoice := paidCheckoutInvoice(t, a, raw)
			var charge string
			for _, effect := range p.effects(t) {
				if effect.Kind == "charge" {
					charge = effect.ID
				}
			}
			require.NotEmpty(t, charge)
			merchant := a.alpha.MerchantID().UUID()
			fleet, held := heldFleet(t, a.world)
			refreshMerchant(t, fleet, merchant)
			var read int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "psp_sync_state"}.Sanitize()+" w JOIN "+
				pgx.Identifier{a.schema, "psps"}.Sanitize()+" p ON p.merchant_id = w.merchant_id AND p.id = w.psp_id"+
				" WHERE w.merchant_id = $1 AND w.applied_events_watermark_at IS NOT NULL AND p.rail = 'stripe'", merchant).Scan(&read))
			require.Equal(t, 1, read, "the refresh has read the Stripe account up to the sale")
			_, err := p.core.Refund(charge, 1000)
			require.NoError(t, err)
			// No pass runs until late after the refund; the next reads on
			// from the last one's watermark, the refund's window included.
			a.clock.Advance(late)
			refreshMerchant(t, fleet, merchant)
			paid, err := a.alpha.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
			require.NoError(t, err)
			require.Len(t, paid.Refunds, 1, "the refresh records the refund")
			liveMoney(t, a.world)
			held.send(t, fleet)
			return a, mail
		}
		t.Run("minutes-late", func(t *testing.T) {
			a, mail := refundFound(t, 10*time.Minute)
			receipt := sentAbout(t, a, mail, "refund_completed", "Your refund from Alpha")
			require.Contains(t, mailText(receipt), "We refunded 10.00 USD")
		})
		t.Run("eight-days-late", func(t *testing.T) {
			a, mail := refundFound(t, 8*24*time.Hour)
			require.False(t, factEmitted(t, a.alpha, "refund_completed", customerOf(a.alice)), "old news records no receipt")
			require.Empty(t, ofCategory(mail.to(a.alice.Email), "refund_completed"))
		})
	})
	t.Run("OR-J39-S23/a-void-is-confirmed-as-a-canceled-charge", func(t *testing.T) {
		mail := &alertMailbox{}
		a := ccbillWebhookWorld(t, withDirectEmail(t, mail), func(w *world) { w.posture = "limited" })
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)
		const ref, sale = "556677889900112255", "0812233445566778833"
		importLegacyCCBill(t, a, now)(legacyCCBillMember(customerOf(a.alice), price, ref, sale, now.Add(5*24*time.Hour)))
		for range 2 {
			status, body := ccbillNotice(t, a, "Void", map[string]any{"subscriptionId": ref, "transactionId": sale, "amount": "10.00", "currencyCode": "840", "reason": "voided"})
			require.Equal(t, http.StatusOK, status, body)
		}
		liveMoney(t, a.world)
		startFleet(t, a.world)
		receipt := sentAbout(t, a, mail, "refund_completed", "Your payment to Alpha was canceled")
		text := mailText(receipt)
		require.Contains(t, text, "Your payment of 10.00 USD")
		require.Contains(t, text, "was canceled; you weren't charged.")
		require.NotContains(t, text, "refund")
	})
	t.Run("OR-J39-S24/a-subscriptions-first-payment-sends-its-receipt", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _, sub := purchasedMembershipWith(t, 7*24, withDirectEmail(t, mail), alphaProfile)
		liveMoney(t, a.world)
		startFleet(t, a.world)
		receipt := sentAbout(t, a, mail, "subscription_started", "Your subscription to Alpha has started")
		day := func(at *time.Time) string { return at.UTC().Format("January 2, 2006") }
		require.Contains(t, mailText(receipt), "Thank you for subscribing to Membership.")
		same(t, []string{"amount=Amount paid", "billing_period=Billing period", "occurred_at=Date"}, shownFields(receipt))
		for key, want := range map[string]string{"amount": "10.00 USD", "billing_period": day(sub.CurrentPeriodStartsAt) + " to " + day(sub.CurrentPeriodEndsAt),
			"period_starts_at": day(sub.CurrentPeriodStartsAt), "period_ends_at": day(sub.CurrentPeriodEndsAt), "product_name": "Membership",
			"subscription_id": sub.ID.String(), "card_last4": "4242"} {
			same(t, want, receipt.Value(key), key)
		}
	})
	t.Run("OR-J39-S25/a-staff-refund-completed-a-week-late-sends-its-receipt", func(t *testing.T) {
		mail := &alertMailbox{}
		a, p := newPaymentWorld(t, withDirectEmail(t, mail))
		armDestructive(t, a, true)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, saleInput(t, a, p), map[string]string{"Idempotency-Key": "refunded-late-by-staff"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		payment := *invoice.Payment.PaymentID
		// The provider refunds, but its answer is lost: the refund completes
		// only when recovery finds it, eight days later.
		p.mu.Lock()
		p.lostRefundResponse = true
		p.mu.Unlock()
		_, _ = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("refund-completed-late"))
		p.mu.Lock()
		p.lostRefundResponse = false
		p.mu.Unlock()
		a.clock.Advance(8 * 24 * time.Hour)
		fleet, held := heldFleet(t, a.world)
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		for _, job := range jobs.Jobs {
			if job.State != rivertype.JobStateCompleted && job.State != rivertype.JobStateRunning {
				_, err = fleet.JobRetry(t.Context(), job.ID)
				require.NoError(t, err)
			}
		}
		eventually(t, func() bool {
			read, err := a.alpha.Payments().Get(t.Context(), payment)
			return err == nil && read.AmountRefunded == decUSD(10_000_000)
		}, 30*time.Second, 20*time.Millisecond, "recovery completes the staff refund")
		liveMoney(t, a.world)
		held.send(t, fleet)
		receipt := sentAbout(t, a, mail, "refund_completed", "Your refund from Alpha")
		require.Contains(t, mailText(receipt), "We refunded 10.00 USD")
	})
}

// How a customer message is delivered: once, held, capped, retried or
// dropped, and the fact it is sent for.
func TestCustomerMessageDelivery(t *testing.T) {
	t.Run("OR-J39-S01/a-paid-invoice-sends-one-receipt-message-across-retries", func(t *testing.T) {
		mail := &alertMailbox{refuse: 1}
		var de *inbox.DirectEmail
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail, captureDirectEmail(&de), manualDirectEmail()), alphaProfile)
		alice := customerOf(a.alice)
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: alice, Lines: messageSale(t, a)}, openrails.WithIdempotencyKey("receipt-invoice"))
		require.NoError(t, err)
		paid := billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: money("10 USD"), TransactionID: "receipt-bank-transfer"}
		first, err := invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", paid)
		require.NoError(t, err)
		replay, err := invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", paid)
		require.NoError(t, err)
		require.Equal(t, first.ID, replay.ID, "a replayed settlement is the same payment and the same fact")
		startFleet(t, a.world)
		messageJobsSettled(t, a.world, 1)
		n, err := de.Process(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, n)
		require.Equal(t, 1, mail.refusals(), "the outbox retried the send the sender refused")
		a.clock.Advance(time.Minute)
		n, err = de.Process(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, n)
		receipt := sentAbout(t, a, mail, receiptEvent, "Your receipt from Alpha")
		events := loggedFacts(t, a.world, receiptEvent)
		require.Len(t, events, 1)
		require.True(t, strings.HasPrefix(receipt.ID, "notice:"), "the outbox message carries a notice id: %s", receipt.ID)
		notInEventStream(t, a.alpha, receiptEvent)
		require.Equal(t, "openrails."+receiptEvent, receipt.Category)
		require.Equal(t, alice.String(), receipt.To.UserID)
		require.Equal(t, a.alice.Email, receipt.To.Email)
		require.Equal(t, &message.Address{Name: "Alpha", Email: "billing@alpha.example"}, receipt.From)
		require.Equal(t, "en", receipt.Locale)
		require.False(t, receipt.Sensitive)
		same(t, []string{"product_name=Purchased", "amount=Amount paid", "invoice_number=Invoice", "occurred_at=Date"}, shownFields(receipt))
		for key, want := range map[string]string{"product_name": "receipt-item", "amount": "10.00 USD", "currency": "USD", "merchant_name": "Alpha",
			"support_url": "https://alpha.example/help", "invoice_id": invoice.ID.String(), "payment_id": first.ID.String()} {
			same(t, want, receipt.Value(key), key)
		}
		require.Equal(t, &message.Link{Label: "Your account", URL: "https://alpha.example/billing"}, receipt.Link)
		require.Contains(t, mailText(receipt), "Thank you for your purchase.")
	})
	t.Run("OR-J39-S02/a-billing-restore-queues-customers-no-message", func(t *testing.T) {
		source := newWorld(t, func(w *world) { w.posture = "full" })
		merchantID := source.alpha.MerchantID()
		database := internalengine.Graph(source.engine).Runtime.DB
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), merchantID), func(ctx context.Context, tx pgx.Tx) error {
			return subscriptions.CreateNotificationIfAbsent(ctx, database.NewWithPgxTx(tx), &models.NotificationEvent{
				ID: uuid.New(), CustomerID: uuid.New(), EventType: receiptEvent,
			})
		}))
		jobs := func(w *world) int {
			var n int
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+
				" WHERE kind = 'openrails.customer_notice' AND args->>'merchant_id' = $1::text", merchantID.UUID()).Scan(&n))
			return n
		}
		require.Equal(t, 1, jobs(source), "the source queued the fact's message")
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source)
		_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		require.Zero(t, jobs(target), "the restore queues no message")
	})
	t.Run("OR-J39-S03/a-customer-without-an-address-sends-nothing-and-the-fact-is-emitted", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail))
		stranger := billing.CustomerID(uuid.New())
		paidExternally(t, a, stranger, messageSale(t, a), "stranger-receipt")
		startFleet(t, a.world)
		messageJobsSettled(t, a.world, 1)
		require.Empty(t, mail.all())
		require.True(t, factEmitted(t, a.alpha, receiptEvent, stranger), "the event is emitted whether or not a message is sent")
		// Once the customer has an address, subsequent notices deliver to it.
		declareContact(t, a.alpha, stranger, "stranger", "stranger@directory.invalid")
		paidExternally(t, a, stranger, messageSale(t, a), "stranger-receipt-with-address")
		eventually(t, func() bool { return len(mail.to("stranger@directory.invalid")) == 1 }, 20*time.Second, 20*time.Millisecond, "sent once the customer has an address")
		messageJobsSettled(t, a.world, 2)
		require.Len(t, mail.all(), 1)
	})
	t.Run("OR-J39-S04/a-fact-on-a-test-psp-sends-nothing-and-is-emitted", func(t *testing.T) {
		mail := &alertMailbox{}
		a, p := newPaymentWorld(t, withDirectEmail(t, mail))
		alice := customerOf(a.alice)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, saleInput(t, a, p), map[string]string{"Idempotency-Key": "test-psp-receipt"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Len(t, p.effects(t), 1, "the test PSP took the payment")
		startFleet(t, a.world)
		messageJobsSettled(t, a.world, 1)
		require.Empty(t, mail.all(), "a test PSP's facts send no message")
		require.True(t, factEmitted(t, a.alpha, receiptEvent, alice))
	})
	t.Run("OR-J39-S05/a-message-past-the-rate-cap-waits-until-the-next-window", func(t *testing.T) {
		mail := &alertMailbox{}
		var de *inbox.DirectEmail
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail, captureDirectEmail(&de), manualDirectEmail(), withDirectEmailRateCap(6, 24*time.Hour)))
		alice := customerOf(a.alice)
		lines := messageSale(t, a)
		for i := range 7 {
			paidExternally(t, a, alice, lines, fmt.Sprintf("capped-%02d", i))
		}
		startFleet(t, a.world)
		messageJobsSettled(t, a.world, 7)
		for {
			n, err := de.Process(t.Context())
			require.NoError(t, err)
			if n == 0 {
				break
			}
		}
		require.Len(t, mail.to(a.alice.Email), 6, "first 6 transactional emails send immediately")
		scoped, err := de.Outbox().ForScope(a.alpha.MerchantID().String())
		require.NoError(t, err)
		waiting, err := scoped.ListDeliveries(t.Context(), outbox.ListDeliveriesOptions{Status: outbox.StatusQueued})
		require.NoError(t, err)
		require.Len(t, waiting.Items, 1, "the 7th email stays queued until the rate-cap window rolls")
		a.clock.Advance(24*time.Hour + time.Minute)
		n, err := de.Process(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, n)
		require.Len(t, mail.to(a.alice.Email), 7)
	})
	t.Run("OR-J39-S41/a-failing-sender-is-retried-and-a-deployment-without-one-sends-nothing", func(t *testing.T) {
		t.Run("a-mail-outage", func(t *testing.T) {
			server := smtptest.Start(t, smtptest.Options{})
			server.Outage("421 4.3.2 service unavailable")
			var de *inbox.DirectEmail
			a, _ := newPaymentWorld(t, withDirectEmail(t, smtpSender(t, server), captureDirectEmail(&de), manualDirectEmail()))
			alice := customerOf(a.alice)
			paidExternally(t, a, alice, messageSale(t, a), "outage-receipt")
			args, service := messageJob(t, a)
			require.NoError(t, service.Deliver(t.Context(), args))
			for range 3 {
				n, err := de.Process(t.Context())
				require.NoError(t, err)
				require.Equal(t, 1, n)
				require.Empty(t, server.Messages(), "outage retries rather than dropping")
				a.clock.Advance(10 * time.Minute)
			}
			server.Outage("")
			n, err := de.Process(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, n)
			sent := server.Messages()
			require.Len(t, sent, 1)
			require.Equal(t, []string{a.alice.Email}, sent[0].To)
			require.Equal(t, "Your receipt from Alpha", sent[0].Subject)
			require.Contains(t, sent[0].Text, "Amount paid: 10.00 USD")
		})
		t.Run("no-sender", func(t *testing.T) {
			a, _ := newPaymentWorld(t, func(w *world) { w.deps.Notifications = nil })
			paidExternally(t, a, customerOf(a.alice), messageSale(t, a), "no-sender-receipt")
			args, service := messageJob(t, a)
			require.NoError(t, service.Deliver(t.Context(), args), "nothing to send through: the job completes")
		})
	})
	t.Run("OR-J39-S44/access-ended-notices-are-deduplicated-per-product", func(t *testing.T) {
		w := newWorld(t, func(w *world) {
			w.posture = "full"
			atMicrosecond(w)
		})
		customer := billing.CustomerID(uuid.New())
		productA, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "pass-a", DisplayName: "Pass A"})
		require.NoError(t, err)
		productB, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "pass-b", DisplayName: "Pass B"})
		require.NoError(t, err)
		_, err = w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{{CustomerID: customer, ProductID: productA.ID, Hours: ptr(1), Reason: billing.GrantReasonComp}}, openrails.WithIdempotencyKey("pass-a"))
		require.NoError(t, err)
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
		// A lapses untold; B's ending is told after A closed, as a
		// subscription end processed late is.
		w.clock.Advance(90 * time.Minute)
		now := w.clock.Now()
		require.NoError(t, subscriptions.RecordAccessEnded(ctx, database, customer.UUID(), productB.ID, billing.SubscriptionID{}, now, now, "critical", subscriptions.SubscriptionEndReasonAccessEnded))
		require.Equal(t, 1, accessEndedNotices(t, w, customer))
		id := customer.UUID()
		_, err = converge.NewConvergeEngine(database, w.clock).Converge(ctx, converge.Scope{Merchant: w.alpha.MerchantID(), Customer: &id})
		require.NoError(t, err)
		require.Equal(t, 2, accessEndedNotices(t, w, customer), "B's ending does not stand in for A's")

		secondCustomer := billing.CustomerID(uuid.New())
		_, err = w.alpha.Entitlements().Grant(t.Context(), []billing.CreateEntitlementGrantParams{
			{CustomerID: secondCustomer, ProductID: productA.ID, Hours: ptr(1), Reason: billing.GrantReasonComp},
			{CustomerID: secondCustomer, ProductID: productB.ID, Hours: ptr(1), Reason: billing.GrantReasonComp},
		}, openrails.WithIdempotencyKey("both-passes"))
		require.NoError(t, err)
		w.clock.Advance(90 * time.Minute)
		id2 := secondCustomer.UUID()
		_, err = converge.NewConvergeEngine(database, w.clock).Converge(ctx, converge.Scope{Merchant: w.alpha.MerchantID(), Customer: &id2})
		require.NoError(t, err)
		require.Equal(t, 2, accessEndedNotices(t, w, secondCustomer), "one access-ended notice per product")
	})
	t.Run("OR-J39-S48/a-message-a-failing-sender-or-the-cap-holds-past-max-wait-is-dropped", func(t *testing.T) {
		t.Run("outage", func(t *testing.T) {
			server := smtptest.Start(t, smtptest.Options{})
			server.Outage("421 4.3.2 service unavailable")
			var de *inbox.DirectEmail
			a, _ := newPaymentWorld(t, withDirectEmail(t, smtpSender(t, server), captureDirectEmail(&de), manualDirectEmail(), withDirectEmailMaxQueueAge(72*time.Hour)))
			paidExternally(t, a, customerOf(a.alice), messageSale(t, a), "outage-expires")
			args, service := messageJob(t, a)
			require.NoError(t, service.Deliver(t.Context(), args))
			n, err := de.Process(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, n)
			a.clock.Advance(73 * time.Hour)
			server.Outage("")
			n, err = de.Process(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, n)
			require.Empty(t, server.Messages(), "too old to retry, it is aborted without sending")
			scoped, err := de.Outbox().ForScope(a.alpha.MerchantID().String())
			require.NoError(t, err)
			aborted, err := scoped.ListDeliveries(t.Context(), outbox.ListDeliveriesOptions{Status: outbox.StatusAborted})
			require.NoError(t, err)
			require.Len(t, aborted.Items, 1)
		})
		t.Run("cap", func(t *testing.T) {
			mail := &alertMailbox{}
			var de *inbox.DirectEmail
			a, _ := newPaymentWorld(t, withDirectEmail(t, mail, captureDirectEmail(&de), manualDirectEmail(), withDirectEmailRateCap(6, 24*time.Hour), withDirectEmailMaxQueueAge(72*time.Hour)))
			alice := customerOf(a.alice)
			lines := messageSale(t, a)
			for i := range 7 {
				paidExternally(t, a, alice, lines, fmt.Sprintf("capped-expires-%02d", i))
			}
			all := messageArgs(t, a.world)
			require.Len(t, all, 7)
			service := internalengine.Graph(a.engine).Runtime.Messages
			for _, args := range all {
				require.NoError(t, service.Deliver(t.Context(), args))
			}
			for {
				n, err := de.Process(t.Context())
				require.NoError(t, err)
				if n == 0 {
					break
				}
			}
			require.Len(t, mail.to(a.alice.Email), 6)
			// Advance past the snoozed due_at + MaxQueueAge so the 7th message expires.
			a.clock.Advance(97 * time.Hour)
			n, err := de.Process(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, n)
			require.Len(t, mail.to(a.alice.Email), 6, "past the cap and too old to wait, it is aborted")
			scoped, err := de.Outbox().ForScope(a.alpha.MerchantID().String())
			require.NoError(t, err)
			aborted, err := scoped.ListDeliveries(t.Context(), outbox.ListDeliveriesOptions{Status: outbox.StatusAborted})
			require.NoError(t, err)
			require.Len(t, aborted.Items, 1)
		})
	})
	t.Run("OR-J39-S08/a-messages-document-naming-an-unknown-event-type-is-refused-on-load", func(t *testing.T) {
		mail := &alertMailbox{}
		off := false
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail), func(w *world) {
			declareMessages(w, billing.MessageSettings{Events: map[string]billing.MessageEventSettings{
				"invoice.paid": {Enabled: &off},
				receiptEvent:   {Enabled: &off},
			}})
		})
		refused := incidentsOf(t, a.alpha, incidents.ConfigInvalid, merchantdocs.RefusedDocument, "")
		require.Len(t, refused, 1)
		require.Equal(t, merchantdocs.RefusedDocument+"messages", refused[0].Subject)
		require.Contains(t, fmt.Sprint(refused[0].Evidence["reason"]), "events.invoice.paid: not an event type", "the refusal names the event type")
		// Nothing of the refused document is served: the receipt sends by
		// default.
		paidExternally(t, a, customerOf(a.alice), messageSale(t, a), "refused-document-receipt")
		startFleet(t, a.world)
		sentAbout(t, a, mail, receiptEvent, "Your receipt from Alpha")
	})
	t.Run("OR-J39-S19/a-refused-recipient-is-not-retried", func(t *testing.T) {
		server := smtptest.Start(t, smtptest.Options{RefuseRecipient: func(string) string { return "550 5.1.1 no such user" }})
		var de *inbox.DirectEmail
		a, _ := newPaymentWorld(t, withDirectEmail(t, smtpSender(t, server), captureDirectEmail(&de), manualDirectEmail()))
		paidExternally(t, a, customerOf(a.alice), messageSale(t, a), "refused-recipient")
		startFleet(t, a.world)
		messageJobsSettled(t, a.world, 1)
		n, err := de.Process(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, n)
		scoped, err := de.Outbox().ForScope(a.alpha.MerchantID().String())
		require.NoError(t, err)
		failed, err := scoped.ListDeliveries(t.Context(), outbox.ListDeliveriesOptions{Status: outbox.StatusFailed})
		require.NoError(t, err)
		require.Len(t, failed.Items, 1)
		require.Equal(t, 1, failed.Items[0].Attempts, "a destination refused for good is not retried")
		require.Empty(t, server.Messages())
	})
	t.Run("OR-J39-S26/a-facts-message-is-sent-with-no-dispatcher-running", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail))
		paidExternally(t, a, customerOf(a.alice), messageSale(t, a), "undispatched-receipt")
		// A fleet the engine never started: nothing listens for the fact's
		// commit, and no periodic pass runs.
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, fleet.Start(t.Context()))
		sentAbout(t, a, mail, receiptEvent, "Your receipt from Alpha")
	})
	t.Run("OR-J39-S27/a-fact-recorded-twice-queues-one-send-job-keyed-on-the-fact", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		alice := customerOf(a.alice)
		database := internalengine.Graph(a.engine).Runtime.DB
		fact := models.NotificationEvent{ID: uuid.New(), CustomerID: alice.UUID(), EventType: receiptEvent}
		for range 2 {
			again := fact
			require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
				return subscriptions.CreateNotificationIfAbsent(ctx, database.NewWithPgxTx(tx), &again)
			}))
		}
		require.Equal(t, []notice.Args{{MerchantID: a.alpha.MerchantID().UUID(), EventID: billingfact.EventID(fact.ID), Livemode: true}}, messageArgs(t, a.world),
			"one notice job, queued in the fact's transaction and keyed on it; a fact naming no test PSP is live")
	})
	t.Run("OR-J39-S30/erasing-a-customer-clears-its-notification-facts-from-the-event-log", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail), func(w *world) {
			w.deps.UserInfo = nil
		})
		erased, alice := keptCustomer(t, a, "erased-facts"), customerOf(a.alice)
		paidExternally(t, a, erased, messageSale(t, a), "erased-facts")
		database := internalengine.Graph(a.engine).Runtime.DB
		// Append a trailing notification fact for erased so the stream head is
		// guaranteed to be an internal ntf_ row owned by erased when we capture
		// the reader's cursor.
		trailing := models.NotificationEvent{ID: uuid.New(), CustomerID: erased.UUID(), EventType: receiptEvent}
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
			return subscriptions.CreateNotificationIfAbsent(ctx, database.NewWithPgxTx(tx), &trailing)
		}))
		head, err := database.GenDirectory().GetEventLogStream(t.Context(), a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		require.Equal(t, billingfact.EventID(trailing.ID), head.HeadID, "the reader's cursor rests on erased's trailing notification fact")
		paidFilter := billing.EventListParams{Types: []string{string(billing.HostEventInvoicePaid)}, Limit: 100}
		page, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", paidFilter)
		require.NoError(t, err)
		require.Len(t, page.Data, 1)
		require.False(t, page.HasMore)
		paidExternally(t, a, alice, messageSale(t, a), "kept-facts")
		require.True(t, invoiceCompletedFor(t, a.alpha, erased))
		{
			_, err := a.alphaRemote.Customers().Delete(t.Context(), erased)
			require.NoError(t, err)
		}
		require.False(t, factEmitted(t, a.alpha, receiptEvent, erased), "erasure clears the customer's notification facts from the log")
		require.True(t, factEmitted(t, a.alpha, receiptEvent, alice), "another customer's facts stay")
		require.True(t, invoiceCompletedFor(t, a.alpha, erased), "its billing facts stay")
		paidFilter.Cursor = page.NextCursor
		next, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", paidFilter)
		require.NoError(t, err, "a cursor resting on an erased fact reads on")
		require.Len(t, next.Data, 1)
		var paidData struct {
			CustomerID string `json:"customer_id"`
		}
		require.NoError(t, json.Unmarshal(next.Data[0].Data, &paidData))
		require.Equal(t, alice.String(), paidData.CustomerID)
		jobsBeforeReplay := len(messageArgs(t, a.world))
		factID := trailing.ID
		replay := models.NotificationEvent{ID: factID, CustomerID: erased.UUID(), EventType: receiptEvent}
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
			return subscriptions.CreateNotificationIfAbsent(ctx, database.NewWithPgxTx(tx), &replay)
		}))
		require.False(t, factEmitted(t, a.alpha, receiptEvent, erased), "a replay of an erased fact publishes nothing")
		// The erased fact's job, queued before the erasure, sends nothing.
		require.Len(t, messageArgs(t, a.world), jobsBeforeReplay, "and queues no notice")
		service := internalengine.Graph(a.engine).Runtime.Messages
		require.NoError(t, service.Deliver(t.Context(), notice.Args{MerchantID: a.alpha.MerchantID().UUID(), EventID: billingfact.EventID(factID)}))
		require.Empty(t, mail.to("erased-facts@directory.invalid"))
	})
}

func TestRenewalReminderMessages(t *testing.T) {
	t.Run("OR-J39-S95/annual-renewal-reminder-emits-once-with-structured-fields-and-locale", func(t *testing.T) {
		mail := &alertMailbox{}
		a, provider := newPaymentWorld(t, withDirectEmail(t, mail), alphaProfile, func(w *world) {
			declareMessages(w, billing.MessageSettings{DefaultLocale: "es"})
		})
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
			Key: "pro-annual", DisplayName: "Pro Annual", Entitlements: []string{"pro:annual"},
		})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
			ProductID: product.ID, Key: "pro-annual-year", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(99_000_000), BillingIntervalMonths: ptr(12)},
		})
		require.NoError(t, err)
		token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		input := billing.CreateMyCheckoutSessionParams{
			Lines:         []billing.LineParams{{PriceID: price.ID}},
			ExpectedTotal: ptr(decUSD(99_000_000)),
			Reusable:      ptr(true),
			Payment:       &billing.PaymentParams{Token: token},
		}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{
			"Idempotency-Key": "annual-reminder-purchase",
			"Accept-Language": "ja,en;q=0.8",
		})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoiceOf(t, a.alpha, raw)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Len(t, invoice.Lines, 1)
		require.NotNil(t, invoice.Lines[0].SubscriptionID)
		sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
		require.NoError(t, err)
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		renewalAt := sub.CurrentPeriodEndsAt.UTC()

		liveMoney(t, a.world)
		fleet := startFleet(t, a.world)
		sentAbout(t, a, mail, "subscription_started", "Your subscription to Alpha has started")

		// 31 days before renewal: outside the default 30-day annual reminder window.
		a.clock.advanceTo(renewalAt.Add(-31 * 24 * time.Hour))
		require.False(t, runPass(t, fleet))
		messageJobsSettled(t, a.world, -1)
		require.Empty(t, ofCategory(mail.to(a.alice.Email), "subscription_renewal_upcoming"))

		// 20 days before renewal: inside the 30-day annual reminder window.
		a.clock.advanceTo(renewalAt.Add(-20 * 24 * time.Hour))
		require.False(t, runPass(t, fleet))
		reminder := sentAbout(t, a, mail, "subscription_renewal_upcoming", "Your subscription to Alpha renews soon")
		day := renewalAt.Format("January 2, 2006")
		same(t, "ja", reminder.Locale, "customer checkout locale takes precedence over merchant default")
		require.NotNil(t, reminder.Link)
		same(t, "Manage or cancel your subscription", reminder.Link.Label)
		same(t, "https://alpha.example/billing", reminder.Link.URL)
		same(t, []string{"product_name=Plan", "amount=Renewal amount", "period_ends_at=Renewal date", "billing_interval=Billing interval"}, shownFields(reminder))
		for key, want := range map[string]string{
			"product_name":            "Pro Annual",
			"amount":                  "99.00 USD",
			"currency":                "USD",
			"period_ends_at":          day,
			"billing_interval":        "Yearly",
			"billing_interval_months": "12",
			"billing_url":             "https://alpha.example/billing",
			"reason":                  "annual",
			"subscription_id":         sub.ID.String(),
			"card_last4":              "4242",
		} {
			same(t, want, reminder.Value(key), key)
		}

		// Re-running the billing pass later in the same period deduplicates cleanly.
		a.clock.advanceTo(renewalAt.Add(-10 * 24 * time.Hour))
		require.False(t, runPass(t, fleet))
		messageJobsSettled(t, a.world, -1)
		require.Len(t, ofCategory(mail.to(a.alice.Email), "subscription_renewal_upcoming"), 1, "same period must never notify twice")
		require.Len(t, scheduledNotices(t, a.alpha, "subscription_renewal_upcoming", sub.CustomerID), 1)

		holdReminder := func(t *testing.T) (*authorityWorld, *billing.Subscription, *signedEndpoint, func()) {
			t.Helper()
			var endpoint *signedEndpoint
			a, _, sub := purchasedMembershipWith(t, 365*24, notificationsEndpoint(t, &endpoint))
			fleet, held := heldFleet(t, a.world)
			held.send(t, fleet)
			a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(-20 * 24 * time.Hour))
			require.False(t, runPass(t, fleet))
			facts := loggedFacts(t, a.world, "subscription_renewal_upcoming")
			require.Len(t, facts, 1)
			eventually(t, func() bool {
				for _, job := range customerNoticeJobs(t, a.world, rivertype.JobStateScheduled) {
					var args notice.Args
					require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
					if args.EventID == facts[0].ID && snoozed(job) {
						return true
					}
				}
				return false
			}, 20*time.Second, 20*time.Millisecond, "the captured reminder waits for publication")
			return a, sub, endpoint, func() {
				held.send(t, fleet)
				noticesDelivered(t, a.world)
				require.True(t, noticeJobsCompleted(t, a.world, facts[0].ID))
			}
		}

		t.Run("held-reminder-skips-after-cancellation", func(t *testing.T) {
			a, sub, endpoint, release := holdReminder(t)
			status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
			require.Equal(t, http.StatusOK, status, string(raw))
			canceled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.True(t, canceled.CancelAtPeriodEnd)
			release()
			var kinds []string
			for _, change := range endpoint.to(a.alice.ID) {
				kinds = append(kinds, change.Kind)
			}
			require.Contains(t, kinds, "openrails.subscription_canceled")
			require.NotContains(t, kinds, "openrails.subscription_renewal_upcoming", "the canceled renewal is no longer upcoming")
		})

		t.Run("held-reminder-skips-after-renewal-instant", func(t *testing.T) {
			a, sub, endpoint, release := holdReminder(t)
			before := len(endpoint.to(a.alice.ID))
			a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(time.Second))
			release()
			require.Len(t, endpoint.to(a.alice.ID), before, "the held reminder is too late to publish")
		})
	})

	t.Run("OR-J39-S96/non-annual-and-canceled-subscriptions-skip-annual-reminders-and-opt-in-lead-time-honors-config", func(t *testing.T) {
		t.Run("default-skips-monthly-and-canceled-annual", func(t *testing.T) {
			mail := &alertMailbox{}
			a, provider := newPaymentWorld(t, withDirectEmail(t, mail), alphaProfile)
			monthlyProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
				Key: "monthly-plan", DisplayName: "Monthly Plan", Entitlements: []string{"plan:monthly"},
			})
			require.NoError(t, err)
			monthlyPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
				ProductID: monthlyProd.ID, Key: "monthly-30d", Currency: "USD", Kind: "fixed",
				FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(30 * 24), AccessDurationHours: ptr(30 * 24)},
			})
			require.NoError(t, err)
			annualProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
				Key: "annual-plan", DisplayName: "Annual Plan", Entitlements: []string{"plan:annual"},
			})
			require.NoError(t, err)
			annualPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
				ProductID: annualProd.ID, Key: "annual-12m", Currency: "USD", Kind: "fixed",
				FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(99_000_000), BillingIntervalMonths: ptr(12)},
			})
			require.NoError(t, err)

			buy := func(priceID billing.PriceID, amount catalog.Decimal, key string) *billing.Subscription {
				token := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
				input := billing.CreateMyCheckoutSessionParams{
					Lines:         []billing.LineParams{{PriceID: priceID}},
					ExpectedTotal: ptr(amount),
					Reusable:      ptr(true),
					Payment:       &billing.PaymentParams{Token: token},
				}
				status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
				require.Equal(t, http.StatusCreated, status, string(raw))
				inv := paidCheckoutInvoiceOf(t, a.alpha, raw)
				require.NotNil(t, inv.Lines[0].SubscriptionID)
				s, err := a.alpha.Subscriptions().Get(t.Context(), *inv.Lines[0].SubscriptionID)
				require.NoError(t, err)
				return s
			}
			monthlySub := buy(monthlyPrice.ID, decUSD(10_000_000), "buy-monthly-default")
			annualSub := buy(annualPrice.ID, decUSD(99_000_000), "buy-annual-canceled")

			// Cancel the annual subscription at period end so it will not renew.
			status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+annualSub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
			require.Equal(t, http.StatusOK, status, string(raw))

			liveMoney(t, a.world)
			fleet := startFleet(t, a.world)

			// 5 days before monthly renewal: monthly reminders are off by default.
			a.clock.advanceTo(monthlySub.CurrentPeriodEndsAt.UTC().Add(-5 * 24 * time.Hour))
			require.False(t, runPass(t, fleet))
			messageJobsSettled(t, a.world, -1)
			require.Empty(t, ofCategory(mail.to(a.alice.Email), "subscription_renewal_upcoming"))

			// 20 days before canceled annual period end: canceled subscription must not remind.
			a.clock.advanceTo(annualSub.CurrentPeriodEndsAt.UTC().Add(-20 * 24 * time.Hour))
			require.False(t, runPass(t, fleet))
			messageJobsSettled(t, a.world, -1)
			require.Empty(t, ofCategory(mail.to(a.alice.Email), "subscription_renewal_upcoming"))
			require.Empty(t, scheduledNotices(t, a.alpha, "subscription_renewal_upcoming", monthlySub.CustomerID))
		})

		t.Run("opt-in-monthly-emits-at-configured-lead-time-with-default-locale", func(t *testing.T) {
			mail := &alertMailbox{}
			on := true
			leadDays := 10
			a, _, sub := purchasedMembershipWith(t, 30*24, withDirectEmail(t, mail), alphaProfile, func(w *world) {
				declareMessages(w, billing.MessageSettings{
					DefaultLocale: "fr",
					Events: map[string]billing.MessageEventSettings{
						"subscription_renewal_upcoming": {Enabled: &on, LeadDays: &leadDays},
					},
				})
			})
			renewalAt := sub.CurrentPeriodEndsAt.UTC()
			liveMoney(t, a.world)
			fleet := startFleet(t, a.world)
			sentAbout(t, a, mail, "subscription_started", "Your subscription to Alpha has started")

			// 12 days before renewal: outside configured 10-day lead window.
			a.clock.advanceTo(renewalAt.Add(-12 * 24 * time.Hour))
			require.False(t, runPass(t, fleet))
			messageJobsSettled(t, a.world, -1)
			require.Empty(t, ofCategory(mail.to(a.alice.Email), "subscription_renewal_upcoming"))

			// 9 days before renewal: inside configured 10-day lead window.
			a.clock.advanceTo(renewalAt.Add(-9 * 24 * time.Hour))
			require.False(t, runPass(t, fleet))
			reminder := sentAbout(t, a, mail, "subscription_renewal_upcoming", "Your subscription to Alpha renews soon")
			same(t, "fr", reminder.Locale, "merchant default_locale applies when customer has no checkout language")
			for key, want := range map[string]string{
				"product_name":           "Membership",
				"amount":                 "10.00 USD",
				"currency":               "USD",
				"period_ends_at":         renewalAt.Format("January 2, 2006"),
				"billing_interval":       "Every 30 days",
				"billing_interval_hours": "720",
				"reason":                 "upcoming",
				"subscription_id":        sub.ID.String(),
			} {
				same(t, want, reminder.Value(key), key)
			}

			// Re-running inside the same period emits no second reminder.
			a.clock.advanceTo(renewalAt.Add(-5 * 24 * time.Hour))
			require.False(t, runPass(t, fleet))
			messageJobsSettled(t, a.world, -1)
			require.Len(t, ofCategory(mail.to(a.alice.Email), "subscription_renewal_upcoming"), 1)
		})
	})
}

// declareMessages gives alpha the messages document s.
func declareMessages(w *world, s billing.MessageSettings) {
	declaration := cfgMerchant(w.cfg, "alpha")
	declaration.Messages = &s
	setCfgMerchant(&w.cfg, "alpha", declaration)
}

// alphaProfile gives alpha a profile with its support and billing pages and
// the address its mail is from.
func alphaProfile(w *world) {
	declaration := cfgMerchant(w.cfg, "alpha")
	declaration.Profile = &billing.MerchantProfile{SupportURL: "https://alpha.example/help", BillingURL: "https://alpha.example/billing", FromEmail: "billing@alpha.example"}
	setCfgMerchant(&w.cfg, "alpha", declaration)
}

// liveMoney declares alpha's PSPs live, as a live merchant's are, and marks
// the notices already queued live, as their facts would be recorded on a
// live PSP (notice.Args.Livemode): a world with test seams has test PSPs
// only, so a scenario calls it once its business is done and before its
// messages' jobs run.
func liveMoney(t *testing.T, w *world) {
	t.Helper()
	pspsGoLive(t, w)
	_, err := w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+
		" SET args = jsonb_set(args, '{livemode}', 'true') WHERE kind = 'openrails.customer_notice' AND args->>'merchant_id' = $1::text"+
		" AND state NOT IN ('completed', 'cancelled', 'discarded')", w.alpha.MerchantID().UUID())
	require.NoError(t, err)
}

// pspsGoLive declares alpha's PSPs live; the facts recorded before keep the
// livemode they were recorded with.
func pspsGoLive(t *testing.T, w *world) {
	t.Helper()
	_, err := w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "psps"}.Sanitize()+" SET environment = 'live' WHERE merchant_id = $1", w.alpha.MerchantID().UUID())
	require.NoError(t, err)
}

// sentAbout waits until alice has a message about eventType and every
// customer message job has settled, then requires one such message, titled
// title, and returns it.
func sentAbout(t *testing.T, a *authorityWorld, mail *alertMailbox, eventType, title string) message.Message {
	t.Helper()
	eventually(t, func() bool { return len(ofCategory(mail.to(a.alice.Email), eventType)) > 0 },
		30*time.Second, 20*time.Millisecond, "a %s message is sent", eventType)
	messageJobsSettled(t, a.world, -1)
	about := ofCategory(mail.to(a.alice.Email), eventType)
	require.Len(t, about, 1, "one message per fact")
	require.Equal(t, title, about[0].Title)
	return about[0]
}

// shownFields is m's shown fields as key=label, in order: the keys a host
// template reads (docs/architecture/customer-messages.md).
func shownFields(m message.Message) []string {
	var out []string
	for _, f := range m.Shown() {
		out = append(out, f.Key+"="+f.Label)
	}
	return out
}

// ofCategory is the messages about eventType.
func ofCategory(sent []message.Message, eventType string) []message.Message {
	var out []message.Message
	for _, m := range sent {
		if m.Category == messages.Category(eventType) {
			out = append(out, m)
		}
	}
	return out
}

// messageSale is a one-off price alpha sells, as invoice lines.
func messageSale(t *testing.T, a *authorityWorld) []billing.LineParams {
	t.Helper()
	return []billing.LineParams{{PriceID: hostProduct(t, a.alpha, "receipt-item").ID}}
}

// paidExternally creates an invoice of lines for customer and records its
// payment outside any PSP.
func paidExternally(t *testing.T, a *authorityWorld, customer billing.CustomerID, lines []billing.LineParams, key string) {
	t.Helper()
	invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: lines}, openrails.WithIdempotencyKey(key))
	require.NoError(t, err)
	_, err = invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(10_000_000), TransactionID: "bank-" + key})
	require.NoError(t, err)
}

// messageJobRow is one customer message job as River keeps it.
type messageJobRow struct {
	Args    notice.Args
	State   rivertype.JobState
	Attempt int
}

// messageJobs is w's alpha's customer message jobs, oldest first.
func messageJobs(t *testing.T, w *world) []messageJobRow {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT args, state::text, attempt FROM "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+
		" WHERE kind = 'openrails.customer_notice' AND args->>'merchant_id' = $1::text ORDER BY id", w.alpha.MerchantID().UUID())
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (messageJobRow, error) {
		var j messageJobRow
		var args []byte
		if err := row.Scan(&args, &j.State, &j.Attempt); err != nil {
			return j, err
		}
		return j, json.Unmarshal(args, &j.Args)
	})
	require.NoError(t, err)
	return out
}

// messageArgs is w's alpha's customer message jobs' args, oldest first.
func messageArgs(t *testing.T, w *world) []notice.Args {
	t.Helper()
	var out []notice.Args
	for _, j := range messageJobs(t, w) {
		out = append(out, j.Args)
	}
	return out
}

// messageJobsSettled waits until alpha has n customer message jobs (any
// number for n < 0) and none is outstanding, and returns them.
func messageJobsSettled(t *testing.T, w *world, n int) []messageJobRow {
	t.Helper()
	var jobs []messageJobRow
	eventually(t, func() bool {
		jobs = messageJobs(t, w)
		if n >= 0 && len(jobs) != n {
			return false
		}
		for _, j := range jobs {
			if !slices.Contains([]rivertype.JobState{rivertype.JobStateCompleted, rivertype.JobStateDiscarded, rivertype.JobStateCancelled}, j.State) {
				return false
			}
		}
		return true
	}, 30*time.Second, 20*time.Millisecond, "every customer message job settles")
	return jobs
}

// messageJob is the send job of alpha's one message and the service that
// works it, for a scenario that runs its attempts itself.
func messageJob(t *testing.T, a *authorityWorld) (notice.Args, *messages.Service) {
	t.Helper()
	all := messageArgs(t, a.world)
	require.Len(t, all, 1)
	return all[0], internalengine.Graph(a.engine).Runtime.Messages
}

// agedFact moves alpha's fact eventID's recording back by d. A notice's age
// is read on the database's clock, which a scenario cannot move, and the log
// is immutable but for this.
func agedFact(t *testing.T, w *world, eventID string, d time.Duration) {
	t.Helper()
	table := pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()
	tx, err := w.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), "ALTER TABLE "+table+" DISABLE TRIGGER eventlog_immutable")
	require.NoError(t, err)
	tag, err := tx.Exec(t.Context(), "UPDATE "+table+" SET recorded_at = recorded_at - make_interval(secs => $3::float8) WHERE merchant_id = $1 AND id = $2",
		w.alpha.MerchantID().UUID(), eventID, d.Seconds())
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected(), "fact %s", eventID)
	_, err = tx.Exec(t.Context(), "ALTER TABLE "+table+" ENABLE TRIGGER eventlog_immutable")
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
}

// heldFleet starts a fleet that holds customer message sends until the
// scenario sends them (heldMessages.send), and runs no periodic pass: a
// message queued with its fact waits, its job snoozed, until its PSP is live.
func heldFleet(t *testing.T, w *world) (*river.Client[pgx.Tx], *heldMessages) {
	t.Helper()
	held := &heldMessages{}
	fleet := engineRiver(t, w.engine, billingWorkers(2), func(c *river.Config) { c.Middleware = []rivertype.Middleware{held} })
	fleet.PeriodicJobs().Clear()
	require.NoError(t, w.engine.Start(t.Context()))
	return fleet, held
}

// heldMessages snoozes customer message jobs while closed.
type heldMessages struct {
	river.MiddlewareDefaults
	mu   sync.Mutex
	open bool
}

func (h *heldMessages) Work(ctx context.Context, job *rivertype.JobRow, doInner func(context.Context) error) error {
	h.mu.Lock()
	open := h.open
	h.mu.Unlock()
	if job.Kind == "openrails.customer_notice" && !open {
		return river.JobSnooze(time.Hour)
	}
	return doInner(ctx)
}

// send runs every held message's job and waits for each to settle, then
// holds the next ones.
func (h *heldMessages) send(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	h.mu.Lock()
	h.open = true
	h.mu.Unlock()
	eventually(t, func() bool {
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.customer_notice").States(rivertype.JobStateAvailable,
			rivertype.JobStatePending, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled))
		if err != nil {
			return false
		}
		for _, job := range jobs.Jobs {
			if job.State == rivertype.JobStateScheduled {
				_, _ = fleet.JobRetry(t.Context(), job.ID)
			}
		}
		return len(jobs.Jobs) == 0
	}, 30*time.Second, 20*time.Millisecond, "every held customer message job settles")
	h.mu.Lock()
	h.open = false
	h.mu.Unlock()
}

// messagesSettled waits until no customer message job is outstanding.
func messagesSettled(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	eventually(t, func() bool {
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.customer_notice").States(rivertype.JobStateAvailable,
			rivertype.JobStatePending, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled))
		return err == nil && len(jobs.Jobs) == 0
	}, 30*time.Second, 20*time.Millisecond, "every customer message job settles")
}

// factEmitted reports whether the merchant's internal event log holds the
// customer's non-erased notification fact.
func factEmitted(t *testing.T, client *openrails.Client, eventType string, customer billing.CustomerID) bool {
	t.Helper()
	rawWorld, ok := worldsByMerchant.Load(client.MerchantID())
	require.True(t, ok, "merchant world registered")
	w := rawWorld.(*world)
	var exists bool
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT EXISTS(SELECT 1 FROM "+pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()+
		" WHERE merchant_id = $1 AND source = 'notification' AND event_type = $2 AND subject_id = $3 AND erased_at IS NULL)",
		client.MerchantID().UUID(), eventType, customer.String()).Scan(&exists))
	return exists
}

// invoiceCompletedFor is whether client's log holds an invoice.paid
// fact naming customer.
func invoiceCompletedFor(t *testing.T, client *openrails.Client, customer billing.CustomerID) bool {
	t.Helper()
	page, err := invoke[*billing.EventPage](t.Context(), client, "ListEvents", billing.EventListParams{Types: []string{string(billing.HostEventInvoicePaid)}, Limit: 100})
	require.NoError(t, err)
	for _, e := range page.Data {
		var data struct {
			CustomerID string `json:"customer_id"`
		}
		require.NoError(t, json.Unmarshal(e.Data, &data))
		if data.CustomerID == customer.String() {
			return true
		}
	}
	return false
}

// smtpSender is helpers' email sender over SMTP to server, as the server
// builds it from email_smtp.
func smtpSender(t *testing.T, server *smtptest.Server) message.Sender {
	t.Helper()
	transport, err := smtp.New(smtp.Config{Host: server.Host, Port: server.Port, From: "Alpha <billing@alpha.example>", Timeout: 5 * time.Second})
	require.NoError(t, err)
	sender, err := email.New(email.Config{Transport: transport, Brand: email.Brand{Name: "Alpha"}})
	require.NoError(t, err)
	return sender
}
