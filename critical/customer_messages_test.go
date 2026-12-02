//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	eventloghelpers "github.com/open-rails/helpers/eventlog"
	riverhelpers "github.com/open-rails/helpers/river"
	"github.com/open-rails/helpers/smtp"
	"github.com/open-rails/helpers/smtp/smtptest"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/adapters/smtpmail"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingfact"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/messages"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

const receiptEvent = "one_off_purchase_completed"

type receiptMailbox struct {
	alertMailbox
	atSend  chan struct{}
	release <-chan struct{}
}

func (m *receiptMailbox) Send(ctx context.Context, email openrails.Email) error {
	m.atSend <- struct{}{}
	select {
	case <-m.release:
		return m.alertMailbox.Send(ctx, email)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestEventLog(t *testing.T) {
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
				return subscriptions.NewNotificationService(database.NewWithPgxTx(tx)).CreateIfAbsent(ctx, &fact)
			}))
		}
		require.NoError(t, database.DataPool().MerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
			return hostevents.Record(ctx, gen.New(tx), hostevents.Fact{
				MerchantID: mid.UUID(), EventType: string(billing.HostEventMandateRevoked), SubjectType: "mandate",
				SubjectID: uuid.New(), OccurredAt: time.Now(), Data: []byte(`{}`), DedupeKey: "after-notifications",
			})
		}))
		events := pgx.Identifier{w.schema, "eventlog_events"}.Sanitize()
		var positions []int64
		var ids []string
		require.NoError(t, w.pool.QueryRow(ctx, "SELECT array_agg(position ORDER BY position), array_agg(id ORDER BY position) FROM "+events+" WHERE merchant_id = $1 AND source = 'notification'", mid.UUID()).Scan(&positions, &ids))
		require.Len(t, positions, 2)
		page, err := eventlog.List(ctx, database, mid, billing.EventListParams{Limit: 1}, time.Now())
		require.NoError(t, err)
		require.Len(t, page.Events, 1)
		require.Equal(t, ids[0], page.Events[0].ID)
		require.True(t, page.HasMore, "the cursor rests on the first notification fact")

		setControl(t, w, "destructive_armed", true, mid)
		purge := func(out any, args ...string) {
			stdout, err := hostCLICommand(t, w, nil, append([]string{"merchant", "purge", "--merchant", "alpha", "--by", "critical operator"}, args...)...).Output()
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(stdout, out))
		}
		var inventory billing.MerchantPurgeInventory
		purge(&inventory)
		require.Equal(t, 2, inventory.RowCounts["eventlog_events"])
		var purged billing.MerchantPurge
		purge(&purged, "--inventory", inventory.ID.String(), "--confirm", inventory.ConfirmPhrase, "--expect-rows", fmt.Sprint(inventory.TotalRows))
		require.Equal(t, inventory.TotalRows, purged.Rows)

		next, err := eventlog.List(ctx, database, mid, billing.EventListParams{After: page.NextCursor}, time.Now())
		require.NoError(t, err, "a cursor resting on a purged notification fact reads on")
		require.Len(t, next.Events, 1)
		require.Equal(t, "host", next.Events[0].Source)
		require.Equal(t, hostevents.ID("after-notifications"), next.Events[0].ID)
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
		start, err := w.alpha.ListEvents(ctx, billing.EventListParams{})
		require.NoError(t, err)
		require.Empty(t, start.Events)
		require.NotEmpty(t, start.NextCursor)
		appendFact("old-1")
		appendFact("old-2")
		middle, err := w.alpha.ListEvents(ctx, billing.EventListParams{After: start.NextCursor, Limit: 1})
		require.NoError(t, err)
		require.Len(t, middle.Events, 1)
		require.Equal(t, hostevents.ID("old-1"), middle.Events[0].ID)
		appendFact("old-3")
		caughtUp, err := w.alpha.ListEvents(ctx, billing.EventListParams{After: middle.NextCursor})
		require.NoError(t, err)
		require.Len(t, caughtUp.Events, 2)
		require.Equal(t, hostevents.ID("old-3"), caughtUp.Events[1].ID)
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
				_, err := w.alpha.ListEvents(ctx, billing.EventListParams{After: cursor})
				var refusal *billing.StatusError
				require.ErrorAs(t, err, &refusal)
				require.Equal(t, http.StatusGone, refusal.Status)
				require.Equal(t, billing.CodeEventCursorExpired, refusal.Code)
			}
		}
		requireExpired()
		page, err := w.alpha.ListEvents(ctx, billing.EventListParams{After: caughtUp.NextCursor})
		require.NoError(t, err)
		require.Empty(t, page.Events)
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
		page, err = w.alpha.ListEvents(ctx, billing.EventListParams{After: caughtUp.NextCursor})
		require.NoError(t, err)
		require.Len(t, page.Events, 3)
		require.Equal(t, hostevents.ID("new-1"), page.Events[0].ID)
		require.Equal(t, hostevents.ID("new-2"), page.Events[1].ID)
		require.Equal(t, hostevents.ID("old-1"), page.Events[2].ID)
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
		} {
			for _, client := range []*openrails.Client{a.alphaRemote, a.alpha} {
				_, err := client.ListEvents(t.Context(), tc.query)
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
		product, price := publicSale(t, a, "typed-facts", 10_000_000, nil)
		publicPurchase(t, a, p, price.ID, 1, 10_000_000, "typed-paid")
		declined := billFor(t, a, "typed-declined", price.ID)
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+declined.ID.String()+"/pay", a.aliceToken,
			billing.PayParams{ExpectedTotal: 10_000_000, Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "0002", Decline: "insufficient_funds"})}},
			map[string]string{"Idempotency-Key": "typed-declined"})
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))
		_, err := a.alphaRemote.VoidInvoice(t.Context(), declined.ID)
		require.NoError(t, err)
		abandoned := openPurchase(t, a, price.ID, 1)
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+abandoned.ID.String()+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))

		meterForCapture(t, a.world)
		customer, _ := fundedCustomer(t, a.world)
		spend(t, a.alpha, customer, "typed-low", 400)
		spend(t, a.alpha, customer, "typed-depleted", 600)
		_, err = a.alpha.UpdateProduct(t.Context(), product.ID, billing.UpdateProductParams{Entitlements: catalog.Value([]string{"library:read", "library:write"})})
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
			billing.HostEventInvoiceVoided, billing.HostEventCheckoutSessionCompleted, billing.HostEventCheckoutSessionExpired,
			billing.HostEventBalanceLow, billing.HostEventBalanceDepleted, billing.HostEventProductEntitlementsChanged} {
			require.True(t, seen[kind], "missing %s", kind)
		}
	})
}

func requireTypedHostFacts(t *testing.T, events []billing.Event) {
	t.Helper()
	types := map[billing.HostEventType]func() any{
		billing.HostEventPaymentSettled:             func() any { return new(billing.PaymentSettledEvent) },
		billing.HostEventInvoicePaid:                func() any { return new(billing.InvoiceHostEvent) },
		billing.HostEventInvoiceRequiresAction:      func() any { return new(billing.InvoiceHostEvent) },
		billing.HostEventInvoicePaymentFailed:       func() any { return new(billing.InvoiceHostEvent) },
		billing.HostEventInvoiceVoided:              func() any { return new(billing.InvoiceHostEvent) },
		billing.HostEventCheckoutSessionCompleted:   func() any { return new(billing.CheckoutSessionHostEvent) },
		billing.HostEventCheckoutSessionExpired:     func() any { return new(billing.CheckoutSessionHostEvent) },
		billing.HostEventDelinquencyGrace:           func() any { return new(billing.DelinquencyHostEvent) },
		billing.HostEventDelinquencyEntered:         func() any { return new(billing.DelinquencyHostEvent) },
		billing.HostEventDelinquencyCleared:         func() any { return new(billing.DelinquencyHostEvent) },
		billing.HostEventBalanceLow:                 func() any { return new(billing.BalanceHostEvent) },
		billing.HostEventBalanceDepleted:            func() any { return new(billing.BalanceHostEvent) },
		billing.HostEventProductEntitlementsChanged: func() any { return new(billing.ProductEntitlementsChangedEvent) },
		billing.HostEventMandateRevoked:             func() any { return new(billing.MandateHostEvent) },
		billing.HostEventPSPStale:                   func() any { return new(billing.PSPHostEvent) },
		billing.HostEventPSPRecovered:               func() any { return new(billing.PSPHostEvent) },
		billing.HostEventDestructiveHoldOpened:      func() any { return new(billing.DestructiveHoldEvent) },
		billing.HostEventDestructiveHoldCleared:     func() any { return new(billing.DestructiveHoldEvent) },
	}
	for _, event := range events {
		if event.Source != "host" {
			continue
		}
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
		for key, value := range original {
			if key == "account_id" || key == "account_issuer" {
				continue
			}
			require.Contains(t, encoded, key, "%s", event.Type)
			require.Equal(t, value, encoded[key], "%s %s", event.Type, key)
		}
	}
}

func eventLog(t *testing.T, client *openrails.Client) []billing.Event {
	t.Helper()
	var events []billing.Event
	params := billing.EventListParams{Limit: 500}
	for {
		page, err := client.ListEvents(t.Context(), params)
		require.NoError(t, err)
		events = append(events, page.Events...)
		if !page.HasMore {
			return events
		}
		params.After = page.NextCursor
	}
}

func TestCustomerMessages(t *testing.T) {
	t.Run("OR-J39-S01/a-paid-invoice-sends-one-receipt-across-retries", func(t *testing.T) {
		mail := &alertMailbox{refuse: 1}
		a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		invoice, err := a.alpha.CreateInvoice(t.Context(), "receipt-invoice", billing.CreateInvoiceParams{CustomerID: alice, Lines: messageSale(t, a)})
		require.NoError(t, err)
		paid := billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 10_000_000, TransactionID: "receipt-bank-transfer"}
		first, err := a.alpha.RecordExternalPayment(t.Context(), paid)
		require.NoError(t, err)
		replay, err := a.alpha.RecordExternalPayment(t.Context(), paid)
		require.NoError(t, err)
		require.Equal(t, first.ID, replay.ID, "a replayed settlement is the same payment and the same fact")
		fleet := startFleet(t, a.world)
		require.Eventually(t, func() bool { return len(mail.to(a.alice.Email)) == 1 }, 30*time.Second, 20*time.Millisecond,
			"the job retries the send the mailbox refused")
		require.Equal(t, 1, mail.refusals())
		messagesSettled(t, fleet)
		sent := mail.to(a.alice.Email)
		require.Len(t, sent, 1, "one receipt, however often its fact and job repeat")
		require.Equal(t, "Your receipt from Alpha", sent[0].Subject)
		require.Equal(t, "Alpha", sent[0].From.Name)
		require.Contains(t, sent[0].Text, "Amount paid: 10.00 USD")
		log := settledMessages(t, a.world, alice, 1)
		require.Equal(t, receiptEvent, log[0].EventType)
		require.Equal(t, billing.MessageSent, log[0].Status)
		require.Equal(t, 2, log[0].Attempts)
		require.Equal(t, a.alice.Email, deref(log[0].Recipient))
		require.Nil(t, log[0].LastError)
	})
	t.Run("OR-J39-S32/competing-workers-that-saw-the-same-receipt-send-once", func(t *testing.T) {
		smtpAccepted := make(chan struct{})
		mail := &receiptMailbox{atSend: make(chan struct{}, 2), release: smtpAccepted}
		atRenderer := make(chan struct{}, 2)
		release := make(chan struct{})
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.Email = mail
			w.deps.MessageRenderer = func(ctx context.Context, _ billing.MessageData) (billing.MessageContent, bool, error) {
				atRenderer <- struct{}{}
				select {
				case <-release:
					return billing.MessageContent{}, false, nil
				case <-ctx.Done():
					return billing.MessageContent{}, false, ctx.Err()
				}
			}
		})
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		paidExternally(t, a, alice, messageSale(t, a), "competing-receipt")
		msgs, err := customerMessages(t, a.alpha, alice)
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		require.Equal(t, billing.MessageQueued, msgs[0].Status)
		args := billingfact.SendArgs{MerchantID: a.alpha.MerchantID().UUID(), MessageID: msgs[0].ID.UUID()}
		service := embedded.Graph(a.engine).Runtime.Messages
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		result := make(chan error, 2)
		for range 2 {
			go func() { result <- service.Send(ctx, args, false) }()
		}
		for range 2 {
			select {
			case <-atRenderer:
			case <-ctx.Done():
				t.Fatal("both workers did not reach the claim with the same receipt snapshot")
			}
		}
		close(release)
		select {
		case <-mail.atSend:
		case <-ctx.Done():
			t.Fatal("no worker reached the sender")
		}
		// Hold the accepted attempt in sending until its competitor returns.
		// Otherwise the first worker could finish before the second's claim.
		select {
		case <-mail.atSend:
			t.Fatal("both workers reached the sender for one receipt")
		case err := <-result:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("the stale worker did not return")
		}
		close(smtpAccepted)
		select {
		case err := <-result:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("the accepted attempt did not settle")
		}
		require.Len(t, mail.to(a.alice.Email), 1)
		log := settledMessages(t, a.world, alice, 1)
		require.Equal(t, billing.MessageSent, log[0].Status)
		require.Equal(t, 1, log[0].Attempts)
	})
	t.Run("OR-J39-S02/a-billing-restore-sends-customers-nothing-again", func(t *testing.T) {
		source := newWorld(t)
		merchantID := source.alpha.MerchantID()
		database := embedded.Graph(source.engine).Runtime.DB
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), merchantID), func(ctx context.Context, tx pgx.Tx) error {
			return subscriptions.NewNotificationService(database.NewWithPgxTx(tx)).CreateIfAbsent(ctx, &models.NotificationEvent{
				ID: uuid.New(), CustomerID: uuid.New(), EventType: receiptEvent,
			})
		}))
		count := func(w *world, query string) int {
			var n int
			require.NoError(t, w.pool.QueryRow(t.Context(), query, merchantID.UUID()).Scan(&n))
			return n
		}
		messages := "SELECT count(*) FROM " + pgx.Identifier{source.schema, "delivery_receipts"}.Sanitize() + " WHERE scope_id = $1"
		require.Equal(t, 1, count(source, messages), "the source logged the fact's message")
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source)
		_, err := client.ImportBillingArchive(t.Context(), bytes.NewReader(archive))
		require.NoError(t, err)
		require.Zero(t, count(target, "SELECT count(*) FROM "+pgx.Identifier{target.schema, "delivery_receipts"}.Sanitize()+" WHERE scope_id = $1"),
			"the restore logs no message")
		require.Zero(t, count(target, "SELECT count(*) FROM "+pgx.Identifier{target.schema + "_river", "river_job"}.Sanitize()+
			" WHERE kind = 'openrails.customer_message' AND args->>'merchant_id' = $1::text"), "and queues no send job")
	})
	t.Run("OR-J39-S03/a-customer-without-an-address-is-no-contact-and-the-fact-is-emitted", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
		stranger := billing.CustomerID(uuid.New())
		paidExternally(t, a, stranger, messageSale(t, a), "stranger-receipt")
		startFleet(t, a.world)
		log := settledMessages(t, a.world, stranger, 1)
		require.Equal(t, billing.MessageNoContact, log[0].Status)
		require.Nil(t, log[0].Recipient)
		require.Zero(t, log[0].Attempts)
		require.Empty(t, mail.all())
		require.True(t, factEmitted(t, a.alpha, receiptEvent, stranger), "the event is emitted whether or not a message is sent")
	})
	t.Run("OR-J39-S04/a-fact-on-a-test-psp-is-test-environment-and-the-fact-is-emitted", func(t *testing.T) {
		mail := &alertMailbox{}
		a, p := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, saleInput(t, a, p), map[string]string{"Idempotency-Key": "test-psp-receipt"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.Len(t, p.effects(t), 1, "the test PSP took the payment")
		startFleet(t, a.world)
		log := settledMessages(t, a.world, alice, 1)
		require.Equal(t, receiptEvent, log[0].EventType)
		require.Equal(t, billing.MessageTestEnvironment, log[0].Status)
		require.Nil(t, log[0].Recipient)
		require.Empty(t, mail.all(), "a test PSP's facts send no automatic email")
		require.True(t, factEmitted(t, a.alpha, receiptEvent, alice))
	})
	t.Run("OR-J39-S05/a-message-past-the-hourly-cap-waits-with-a-finding", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		lines := messageSale(t, a)
		for i := range 11 {
			paidExternally(t, a, alice, lines, fmt.Sprintf("capped-%02d", i))
		}
		fleet := startFleet(t, a.world)
		var log []billing.CustomerMessage
		require.Eventually(t, func() bool {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.customer_message").States(rivertype.JobStateScheduled))
			if err != nil || len(jobs.Jobs) != 1 {
				return false
			}
			log, err = customerMessages(t, a.alpha, alice)
			return err == nil && len(log) == 11 && len(ofStatus(log, billing.MessageSent)) == 10
		}, 30*time.Second, 20*time.Millisecond, "the message past the cap waits, its job snoozed")
		waiting := ofStatus(log, billing.MessageQueued)
		require.Len(t, waiting, 1)
		require.Zero(t, waiting[0].Attempts)
		require.Len(t, mail.to(a.alice.Email), 10)
		findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.customer.messages_rate_limited"})
		require.NoError(t, err)
		require.Len(t, findings.Items, 1)
		require.Equal(t, alice.String(), findings.Items[0].SubjectKey)
		require.Equal(t, billing.FindingStatus("requires_review"), findings.Items[0].Status)
	})
	t.Run("OR-J39-S41/mail-outages-wait-without-attempts-and-a-missing-sender-raises-a-finding", func(t *testing.T) {
		t.Run("an-outage-waits", func(t *testing.T) {
			sender := &swappableSender{to: &offlineMailbox{}}
			a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = sender })
			alice := customerOf(a.alice)
			paidExternally(t, a, alice, messageSale(t, a), "outage-receipt")
			args, service := messageJob(t, a, alice)
			for range 3 {
				var snooze *rivertype.JobSnoozeError
				require.ErrorAs(t, service.Send(t.Context(), args, true), &snooze, "even the last attempt waits")
				require.Equal(t, 15*time.Minute, snooze.Duration)
			}
			log, err := customerMessages(t, a.alpha, alice)
			require.NoError(t, err)
			require.Len(t, log, 1)
			require.Equal(t, billing.MessageQueued, log[0].Status)
			require.Equal(t, 3, log[0].Attempts)
			require.Equal(t, billing.MessageSendFailed, lastError(log[0]))
			findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.customer.messages_send_failing"})
			require.NoError(t, err)
			require.Len(t, findings.Items, 1)
			require.Equal(t, "deployment_sender", findings.Items[0].SubjectKey)
			require.EqualValues(t, 3, findings.Items[0].Evidence["attempts"])
			require.NotContains(t, findings.Items[0].Evidence, "recipient")
			mail := &alertMailbox{}
			sender.set(mail)
			require.NoError(t, service.Send(t.Context(), args, true))
			log = settledMessages(t, a.world, alice, 1)
			require.Equal(t, billing.MessageSent, log[0].Status)
			require.Equal(t, 4, log[0].Attempts)
			require.Len(t, mail.to(a.alice.Email), 1)
			findings, err = a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.customer.messages_send_failing"})
			require.NoError(t, err)
			require.Empty(t, findings.Items, "the accepted send resolves it")
		})
		t.Run("no-sender-is-a-finding", func(t *testing.T) {
			a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = nil })
			alice := customerOf(a.alice)
			paidExternally(t, a, alice, messageSale(t, a), "no-sender-receipt")
			args, service := messageJob(t, a, alice)
			require.NoError(t, service.Send(t.Context(), args, true))
			log := settledMessages(t, a.world, alice, 1)
			require.Equal(t, billing.MessageFailed, log[0].Status)
			require.Equal(t, billing.MessageNoSender, lastError(log[0]))
			findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.customer.messages_no_sender"})
			require.NoError(t, err)
			require.Len(t, findings.Items, 1)
			require.Equal(t, "no_sender", findings.Items[0].SubjectKey)
		})
	})
	t.Run("OR-J39-S42/a-message-past-the-cap-is-sent-once-the-window-passes", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
		alice := customerOf(a.alice)
		lines := messageSale(t, a)
		for i := range 11 {
			paidExternally(t, a, alice, lines, fmt.Sprintf("delayed-%02d", i))
		}
		log, err := customerMessages(t, a.alpha, alice)
		require.NoError(t, err)
		require.Len(t, log, 11)
		service := embedded.Graph(a.engine).Runtime.Messages
		for _, m := range log[:10] {
			require.NoError(t, service.Send(t.Context(), billingfact.SendArgs{MerchantID: a.alpha.MerchantID().UUID(), MessageID: m.ID.UUID()}, false))
		}
		args := billingfact.SendArgs{MerchantID: a.alpha.MerchantID().UUID(), MessageID: log[10].ID.UUID()}
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, service.Send(t.Context(), args, true), &snooze, "even the last attempt waits")
		require.Equal(t, messages.RateWindow/messages.RateCap, snooze.Duration)
		log, err = customerMessages(t, a.alpha, alice)
		require.NoError(t, err)
		require.Equal(t, billing.MessageQueued, log[10].Status)
		require.Zero(t, log[10].Attempts)
		require.Len(t, mail.to(a.alice.Email), 10)
		a.clock.Advance(messages.RateWindow + time.Second)
		require.NoError(t, service.Send(t.Context(), args, true))
		log = settledMessages(t, a.world, alice, 11)
		for _, m := range log {
			require.Equal(t, billing.MessageSent, m.Status)
			require.Equal(t, 1, m.Attempts)
		}
		require.Len(t, mail.to(a.alice.Email), 11)
	})
	t.Run("OR-J39-S43/an-enabled-renewal-email-shows-the-amount-charged", func(t *testing.T) {
		mail := &alertMailbox{}
		on := true
		a, p, sub := purchasedMembershipWith(t, 7*24, func(w *world) {
			w.deps.Email = mail
			declareMessages(w, billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"premium_renewed": {Enabled: &on}}})
		})
		executeEngineRenewal(t, a, sub)
		renewalSettled(t, a, p, sub, *sub.CurrentPeriodEndsAt)
		liveMoney(t, a.world)
		startFleet(t, a.world)
		receipt := sentAbout(t, a, mail, "premium_renewed", "Your subscription to Alpha has renewed")
		require.Contains(t, receipt.Text, "Amount: 10.00 USD")
	})
	t.Run("OR-J39-S44/access-ended-notices-are-deduplicated-per-product", func(t *testing.T) {
		w := newWorld(t, func(w *world) {
			w.posture = "full"
			publicPastClock(w, 0)
		})
		customer := billing.CustomerID(uuid.New())
		productA, err := w.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "pass-a", DisplayName: "Pass A"})
		require.NoError(t, err)
		productB, err := w.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "pass-b", DisplayName: "Pass B"})
		require.NoError(t, err)
		_, err = w.alpha.CreateProductAccess(t.Context(), "pass-a", []billing.CreateProductAccessParams{{CustomerID: customer, ProductID: productA.ID, Hours: ptr(1), Reason: billing.GrantReasonComp}})
		require.NoError(t, err)
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
		// A lapses untold; B's ending is told after A closed, as a
		// subscription end processed late is.
		w.clock.Advance(90 * time.Minute)
		now := w.clock.Now()
		require.NoError(t, subscriptions.NewNotificationService(database).RecordAccessEnded(ctx, customer.UUID(), productB.ID, billing.SubscriptionID{}, now, now, "critical"))
		require.Equal(t, 1, accessEndedNotices(t, w, customer))
		id := customer.UUID()
		_, err = converge.NewConvergeEngine(database, w.clock).Converge(ctx, converge.Scope{Merchant: w.alpha.MerchantID(), Customer: &id})
		require.NoError(t, err)
		require.Equal(t, 2, accessEndedNotices(t, w, customer), "B's ending does not stand in for A's")
	})
	t.Run("OR-J39-S46/a-data-refusal-raises-a-sender-finding-without-the-reply-text", func(t *testing.T) {
		a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = &dataRefusedMailbox{} })
		alice := customerOf(a.alice)
		paidExternally(t, a, alice, messageSale(t, a), "data-refused-receipt")
		args, service := messageJob(t, a, alice)
		err := service.Send(t.Context(), args, false)
		require.Error(t, err)
		var snooze *rivertype.JobSnoozeError
		require.False(t, errors.As(err, &snooze), "a DATA refusal may be about this message: it uses an attempt")
		log, err := customerMessages(t, a.alpha, alice)
		require.NoError(t, err)
		require.Len(t, log, 1)
		require.Equal(t, billing.MessageQueued, log[0].Status, "retried with its attempts")
		require.Equal(t, 1, log[0].Attempts)
		require.Equal(t, billing.MessageSendFailed, lastError(log[0]))
		findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.customer.messages_sender_refused"})
		require.NoError(t, err)
		require.Len(t, findings.Items, 1)
		require.Equal(t, "DATA", findings.Items[0].Evidence["step"])
		require.EqualValues(t, 554, findings.Items[0].Evidence["reply_code"])
		require.Empty(t, findings.Items[0].Evidence["reply"], "a DATA reply can quote the recipient")
	})
	t.Run("OR-J39-S47/a-misconfigured-sender-holds-a-message-until-it-is-too-old-then-fails-it-with-its-reason", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			sender func(*testing.T, *smtptest.Server) openrails.EmailSender
			code   billing.MessageError
			step   string
		}{
			{"wrong-credentials", func(t *testing.T, server *smtptest.Server) openrails.EmailSender {
				return smtpSender(t, server, "a-wrong-one")
			}, billing.MessageSenderRefused, "AUTH"},
			{"no-from-address", func(t *testing.T, server *smtptest.Server) openrails.EmailSender {
				sender, err := smtp.New(smtp.Config{Host: server.Host, Port: server.Port, Timeout: 5 * time.Second})
				require.NoError(t, err)
				return smtpmail.EmailSender(sender)
			}, billing.MessageNoFromAddress, "From"},
		} {
			t.Run(c.name, func(t *testing.T) {
				server := smtptest.Start(t, smtptest.Options{Username: "openrails", Password: "the-right-one"})
				a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = c.sender(t, server) })
				alice := customerOf(a.alice)
				paidExternally(t, a, alice, messageSale(t, a), "misconfigured-"+c.name)
				args, service := messageJob(t, a, alice)
				var snooze *rivertype.JobSnoozeError
				require.ErrorAs(t, service.Send(t.Context(), args, true), &snooze, "even the last attempt waits for the sender")
				require.Equal(t, 15*time.Minute, snooze.Duration)
				log, err := customerMessages(t, a.alpha, alice)
				require.NoError(t, err)
				require.Len(t, log, 1)
				require.Equal(t, billing.MessageQueued, log[0].Status)
				require.Equal(t, c.code, lastError(log[0]))
				findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.customer.messages_sender_refused"})
				require.NoError(t, err)
				require.Len(t, findings.Items, 1)
				require.Equal(t, c.step, findings.Items[0].Evidence["step"])

				// The receipt's age is read on the database's clock, which ran
				// on while the scenario's stood still.
				a.clock.Advance(messages.MaxWait + time.Hour)
				require.NoError(t, service.Send(t.Context(), args, false), "too old to wait again, it ends and its job completes")
				log, err = customerMessages(t, a.alpha, alice)
				require.NoError(t, err)
				require.Equal(t, billing.MessageFailed, log[0].Status)
				require.Equal(t, c.code, lastError(log[0]))
				require.Equal(t, 2, log[0].Attempts)
				require.NoError(t, service.Send(t.Context(), args, false), "an ended message is not tried again")
				log, err = customerMessages(t, a.alpha, alice)
				require.NoError(t, err)
				require.Equal(t, 2, log[0].Attempts)
				require.Empty(t, server.Messages())
			})
		}
	})
	t.Run("OR-J39-S48/an-outage-or-the-cap-ends-a-message-once-it-is-too-old-to-wait", func(t *testing.T) {
		t.Run("outage", func(t *testing.T) {
			a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = &offlineMailbox{} })
			alice := customerOf(a.alice)
			paidExternally(t, a, alice, messageSale(t, a), "outage-expires")
			args, service := messageJob(t, a, alice)
			var snooze *rivertype.JobSnoozeError
			require.ErrorAs(t, service.Send(t.Context(), args, true), &snooze)
			a.clock.Advance(messages.MaxWait + time.Hour)
			require.NoError(t, service.Send(t.Context(), args, false))
			log, err := customerMessages(t, a.alpha, alice)
			require.NoError(t, err)
			require.Len(t, log, 1)
			require.Equal(t, billing.MessageFailed, log[0].Status)
			require.Equal(t, billing.MessageSendFailed, lastError(log[0]))
			require.Equal(t, 2, log[0].Attempts)
		})
		t.Run("cap", func(t *testing.T) {
			mail := &alertMailbox{}
			a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
			alice := customerOf(a.alice)
			lines := messageSale(t, a)
			for i := range 21 {
				paidExternally(t, a, alice, lines, fmt.Sprintf("capped-expires-%02d", i))
			}
			log, err := customerMessages(t, a.alpha, alice)
			require.NoError(t, err)
			require.Len(t, log, 21)
			service := embedded.Graph(a.engine).Runtime.Messages
			send := func(m billing.CustomerMessage, last bool) error {
				return service.Send(t.Context(), billingfact.SendArgs{MerchantID: a.alpha.MerchantID().UUID(), MessageID: m.ID.UUID()}, last)
			}
			for _, m := range log[:10] {
				require.NoError(t, send(m, false))
			}
			var snooze *rivertype.JobSnoozeError
			require.ErrorAs(t, send(log[10], false), &snooze)
			// Past MaxWait, ten newer messages fill the window again.
			a.clock.Advance(messages.MaxWait + time.Hour)
			for _, m := range log[11:] {
				require.NoError(t, send(m, false))
			}
			require.NoError(t, send(log[10], false), "past the cap and too old to wait, it ends")
			after, err := customerMessages(t, a.alpha, alice)
			require.NoError(t, err)
			require.Equal(t, billing.MessageRateLimited, after[10].Status)
			require.Zero(t, after[10].Attempts)
			require.Len(t, ofStatus(after, billing.MessageSent), 20)
			require.Len(t, mail.to(a.alice.Email), 20)
		})
	})
	t.Run("OR-J39-S06/erasing-a-customer-erases-its-message-log", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			w.deps.Email = mail
		})
		provisioner, err := a.alphaRemote.CreateProvisioningToken(t.Context(), billing.CreateProvisioningTokenParams{Name: "owned directory"})
		require.NoError(t, err)
		id := uuid.NewString()
		user := map[string]any{"schemas": []string{hostSCIMUserSchema}, "externalId": id, "userName": "erased-customer", "displayName": "Erased Customer",
			"emails": []any{map[string]any{"value": "erased@directory.invalid", "primary": true}}, "active": true}
		status, raw := a.request(t, http.MethodPost, "/v1/app/scim/v2/Users", provisioner.Token, user)
		require.Equal(t, http.StatusCreated, status, string(raw))
		customer := billing.CustomerID(uuid.MustParse(id))
		paidExternally(t, a, customer, messageSale(t, a), "erased-receipt")
		startFleet(t, a.world)
		log := settledMessages(t, a.world, customer, 1)
		require.Equal(t, billing.MessageSent, log[0].Status)
		require.Len(t, mail.to("erased@directory.invalid"), 1)
		status, raw = a.request(t, http.MethodDelete, "/v1/app/scim/v2/Users/"+id, provisioner.Token, nil)
		require.Equal(t, http.StatusNoContent, status, string(raw))
		log, err = customerMessages(t, a.alpha, customer)
		require.NoError(t, err)
		require.Empty(t, log, "erasure deletes the customer's message log")
	})
	t.Run("OR-J39-S07/a-merchant-template-replaces-the-built-in-message", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.Email = mail
			declareMessages(w, billing.MessageSettings{Events: map[string]billing.MessageEventSettings{receiptEvent: {Templates: map[string]billing.MessageTemplate{"en": {
				Subject: "Thanks for shopping at {{.Merchant.Name}}",
				Text:    "You paid {{.Event.Amount}} for {{.Event.ProductName}}.",
				HTML:    "<p>You paid <b>{{.Event.Amount}}</b> for {{.Event.ProductName}}.</p>",
			}}}}})
		})
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		paidExternally(t, a, alice, messageSale(t, a), "custom-receipt")
		startFleet(t, a.world)
		require.Equal(t, billing.MessageSent, settledMessages(t, a.world, alice, 1)[0].Status)
		sent := mail.to(a.alice.Email)
		require.Len(t, sent, 1)
		require.Equal(t, "Thanks for shopping at Alpha", sent[0].Subject)
		require.Contains(t, sent[0].Text, "You paid 10.00 USD for receipt-item.")
		require.NotContains(t, sent[0].Text, "Amount paid", "the merchant's body replaces the built-in one")
		require.True(t, strings.HasSuffix(sent[0].Text, "\nAlpha\n"), "the built-in layout still wraps it:\n%s", sent[0].Text)
		require.Contains(t, sent[0].HTML, "<p>You paid <b>10.00 USD</b> for receipt-item.</p>")
	})
	t.Run("OR-J39-S08/a-messages-document-whose-template-does-not-render-is-refused-on-load", func(t *testing.T) {
		mail := &alertMailbox{}
		off := false
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.Email = mail
			declareMessages(w, billing.MessageSettings{Events: map[string]billing.MessageEventSettings{
				receiptEvent:       {Templates: map[string]billing.MessageTemplate{"en": {Subject: "Receipt", Text: "Total: {{.Event.Total}}"}}},
				"refund_completed": {Enabled: &off},
			}})
		})
		findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "consistency.merchant_config.not_served"})
		require.NoError(t, err)
		require.Len(t, findings.Items, 1)
		require.Equal(t, "messages", findings.Items[0].SubjectKey)
		reason := fmt.Sprint(findings.Items[0].Evidence["reason"])
		require.Contains(t, reason, "events."+receiptEvent+": text:", "the refusal names the event type")
		require.Contains(t, reason, "can't evaluate field Total", "and the error")
		// Nothing of the refused document is served: the receipt is the
		// built-in one.
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		paidExternally(t, a, alice, messageSale(t, a), "refused-document-receipt")
		startFleet(t, a.world)
		require.Equal(t, billing.MessageSent, settledMessages(t, a.world, alice, 1)[0].Status)
		sent := mail.to(a.alice.Email)
		require.Len(t, sent, 1)
		require.Equal(t, "Your receipt from Alpha", sent[0].Subject)
		require.Contains(t, sent[0].Text, "Amount paid: 10.00 USD")
	})
	t.Run("OR-J39-S09/each-cancellation-cause-sends-one-confirmation-in-its-words", func(t *testing.T) {
		t.Run("the-customer-canceled", func(t *testing.T) {
			mail := &alertMailbox{}
			a, _, sub := purchasedMembershipWith(t, 7*24, func(w *world) { w.deps.Email = mail; alphaProfile(w) })
			status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{"reason": "Moving on"})
			require.Equal(t, http.StatusOK, status, string(raw))
			liveMoney(t, a.world)
			startFleet(t, a.world)
			confirmation := sentAbout(t, a, mail, "subscription_canceled", "You canceled your subscription to Alpha")
			require.Contains(t, confirmation.Text, "This confirms that you canceled your subscription to Membership.")
			require.Contains(t, confirmation.Text, "You keep your access until ")
			require.Contains(t, confirmation.Text, "You won't be charged again.")
			require.Contains(t, confirmation.Text, "Changed your mind? You can resume it before it ends: https://alpha.example/billing")
		})
		t.Run("staff-canceled", func(t *testing.T) {
			mail := &alertMailbox{}
			a, _, sub := purchasedMembershipWith(t, 7*24, func(w *world) { w.deps.Email = mail; alphaProfile(w) })
			_, err := a.alpha.CancelSubscription(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "Merchant ends future service"})
			require.NoError(t, err)
			liveMoney(t, a.world)
			startFleet(t, a.world)
			confirmation := sentAbout(t, a, mail, "subscription_canceled", "Your subscription to Alpha was canceled")
			require.Contains(t, confirmation.Text, "Your subscription to Membership was canceled by Alpha.")
			require.Contains(t, confirmation.Text, "You won't be charged again.")
			require.Contains(t, confirmation.Text, "If you didn't expect this, please contact us: https://alpha.example/help")
			require.NotContains(t, confirmation.Text, "resume")
		})
		t.Run("a-usage-invoices-collection-stopped-after-failed-payments", func(t *testing.T) {
			mail := &alertMailbox{}
			a, p, customer := usageBillingWorld(t, false, func(w *world) { w.deps.Email = mail; alphaProfile(w) })
			p.core.SetDecline("4242", "252")
			oneUsage(t, a.alpha, usageInput(customer, "stolen-card-usage", 3))
			a.clock.Advance(time.Hour)
			// The collection's message is held until the PSP is live.
			fleet, held := heldFleet(t, a.world)
			runUsageDue(t, fleet)
			require.Eventually(t, func() bool {
				log, err := customerMessages(t, a.alpha, customer)
				return err == nil && len(ofType(log, "invoice_collection_stopped")) == 1
			}, 30*time.Second, 20*time.Millisecond, "the stopped collection queues its message")
			liveMoney(t, a.world)
			held.send(t, fleet)
			confirmation := sentAbout(t, a, mail, "invoice_collection_stopped", "We stopped charging your card for Alpha")
			require.Contains(t, confirmation.Text, "Your bank told us your card can no longer be charged, so we have stopped trying to collect the 30.00 USD you owe.")
			require.Contains(t, confirmation.Text, "Pay it or add another payment method: https://alpha.example/billing")
			// The collection attempt names its outcome's fact, so a replayed
			// outcome records the same one.
			log, err := customerMessages(t, a.alpha, customer)
			require.NoError(t, err)
			stopped := ofType(log, "invoice_collection_stopped")[0].EventID.UUID()
			rows, err := a.pool.Query(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+" WHERE merchant_id = $1", a.alpha.MerchantID().UUID())
			require.NoError(t, err)
			intents, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
			require.NoError(t, err)
			require.True(t, slices.ContainsFunc(intents, func(id uuid.UUID) bool { return uuidutil.ChildV7(id, "collection_outcome") == stopped }),
				"the fact's id derives from its collection attempt")
		})
	})
	t.Run("OR-J39-S10/a-scheduled-price-change-sends-its-notice", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _, sub := purchasedMembershipWith(t, 7*24, func(w *world) { w.deps.Email = mail; alphaProfile(w) })
		target, err := a.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: sub.ProductID, Key: "membership-week-repriced", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 12_000_000, BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)}})
		require.NoError(t, err)
		migration, err := a.alpha.CreatePriceMigration(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, EffectiveAt: *sub.CurrentPeriodEndsAt, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		require.Equal(t, 1, migration.Scheduled)
		liveMoney(t, a.world)
		startFleet(t, a.world)
		notice := sentAbout(t, a, mail, "subscription_reprice_scheduled", "The price of your subscription to Alpha is changing")
		require.Contains(t, notice.Text, "The price of your Membership subscription is changing from 10.00 USD to 12.00 USD, starting "+sub.CurrentPeriodEndsAt.UTC().Format("January 2, 2006")+".")
		require.Contains(t, notice.Text, "If you'd rather not continue, you can cancel before then: https://alpha.example/billing")
		require.Contains(t, notice.HTML, `href="https://alpha.example/billing"`)
	})
	t.Run("OR-J39-S11/a-refund-sends-one-refund-receipt", func(t *testing.T) {
		t.Run("staff-refund", func(t *testing.T) {
			mail := &alertMailbox{}
			a, p := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, saleInput(t, a, p), map[string]string{"Idempotency-Key": "refunded-purchase"})
			require.Equal(t, http.StatusCreated, status, string(raw))
			invoice := paidCheckoutInvoice(t, a, raw)
			require.NotNil(t, invoice.Payment.PaymentID)
			params := billing.RefundPaymentParams{Amount: 10_000_000, Reason: "Customer asked"}
			first, err := a.alpha.RefundPayment(t.Context(), "receipt-refund", *invoice.Payment.PaymentID, params)
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, first.Status)
			replay, err := a.alpha.RefundPayment(t.Context(), "receipt-refund", *invoice.Payment.PaymentID, params)
			require.NoError(t, err)
			require.Equal(t, first.ID, replay.ID)
			liveMoney(t, a.world)
			startFleet(t, a.world)
			receipt := sentAbout(t, a, mail, "refund_completed", "Your refund from Alpha")
			require.Contains(t, receipt.Text, "We refunded 10.00 USD for Sale.")
			require.True(t, factEmitted(t, a.alpha, "refund_completed", customerOf(a.alice)))
		})
		t.Run("provider-reported-refund", func(t *testing.T) {
			mail := &alertMailbox{}
			a := ccbillWebhookWorld(t, func(w *world) { w.deps.Email = mail; w.posture = "limited" })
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
			require.Contains(t, receipt.Text, "We refunded 3.00 USD")
		})
	})
	t.Run("OR-J39-S12/the-host-renderer-takes-precedence-for-the-messages-it-renders", func(t *testing.T) {
		mail := &alertMailbox{}
		var mu sync.Mutex
		var rendered []billing.MessageData
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.Email = mail
			declareMessages(w, billing.MessageSettings{Events: map[string]billing.MessageEventSettings{receiptEvent: {Templates: map[string]billing.MessageTemplate{"en": {
				Subject: "Merchant receipt", Text: "From the merchant's template.",
			}}}}})
			w.deps.MessageRenderer = func(_ context.Context, data billing.MessageData) (billing.MessageContent, bool, error) {
				mu.Lock()
				rendered = append(rendered, data)
				mu.Unlock()
				if data.Event.ProductName != "host-item" {
					return billing.MessageContent{}, false, nil
				}
				return billing.MessageContent{Subject: "Host receipt from " + data.Merchant.Name, Text: "The host rendered " + data.Event.Amount + "."}, true, nil
			}
		})
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		paidExternally(t, a, alice, []billing.LineParams{{PriceID: hostProduct(t, a.alpha, "host-item").ID}}, "host-rendered")
		paidExternally(t, a, alice, messageSale(t, a), "template-rendered")
		startFleet(t, a.world)
		for _, m := range settledMessages(t, a.world, alice, 2) {
			require.Equal(t, billing.MessageSent, m.Status)
		}
		subjects := map[string]string{}
		for _, email := range mail.to(a.alice.Email) {
			subjects[email.Subject] = email.Text
		}
		require.Len(t, subjects, 2)
		require.Equal(t, "The host rendered 10.00 USD.", subjects["Host receipt from Alpha"])
		require.Contains(t, subjects["Merchant receipt"], "From the merchant's template.", "a message the host declines is the merchant's template")
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, rendered, 2)
		for _, data := range rendered {
			require.Equal(t, billing.MessageDataVersion, data.Version)
			require.Equal(t, receiptEvent, data.EventType)
			require.Equal(t, "en", data.Language)
			require.Equal(t, alice.String(), data.Customer.ID)
			require.Equal(t, "Alpha", data.Merchant.Name)
			require.Equal(t, "10.00 USD", data.Event.Amount)
		}
	})
	t.Run("OR-J39-S13/a-subscription-ended-by-failed-payments-sends-one-confirmation", func(t *testing.T) {
		mail := &alertMailbox{}
		a, p, sub := purchasedMembershipWith(t, 7*24, func(w *world) { w.deps.Email = mail; alphaProfile(w) })
		enableLifecycleMaintenance(t, a)
		// The purchase's messages end on the test PSP; the decline's are held
		// until the PSP is live.
		fleet, held := heldFleet(t, a.world)
		held.send(t, fleet)
		p.core.SetDecline("4242", "stolen_card")
		a.clock.Advance(sub.CurrentPeriodEndsAt.Sub(a.clock.Now()))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "canceled")
		liveMoney(t, a.world)
		held.send(t, fleet)
		confirmation := sentAbout(t, a, mail, "premium_ended", "Your subscription to Alpha has ended")
		require.Contains(t, confirmation.Text, "Your bank told us your card can no longer be charged, so your subscription to Membership has ended.")
		require.Contains(t, confirmation.Text, "You won't be charged again.")
		require.Contains(t, confirmation.Text, "Subscribe again any time: https://alpha.example/billing")
		require.Len(t, mail.to(a.alice.Email), 1, "the ending is the one message")
		log, err := customerMessages(t, a.alpha, customerOf(a.alice))
		require.NoError(t, err)
		failed := ofType(log, "payment_method_failed")
		require.Len(t, failed, 1)
		require.Equal(t, billing.MessageDisabled, failed[0].Status, "the failure that ended it is confirmed by the ending")
	})
	t.Run("OR-J39-S14/a-staff-cancel-that-ends-access-now-sends-one-confirmation", func(t *testing.T) {
		mail := &alertMailbox{}
		// The cancel lands 200ns into the microsecond its period starts,
		// which the stored start loses: the period it saves still ends after
		// it starts.
		inMicrosecond := func(w *world) { w.clock.Advance(200 - time.Duration(w.clock.Now().Nanosecond()%1000)) }
		a, _, sub := purchasedMembershipWith(t, 7*24, func(w *world) { w.deps.Email = mail; alphaProfile(w) }, inMicrosecond)
		_, err := a.alpha.CancelSubscription(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "Terms violation", RevokeAccess: true})
		require.NoError(t, err)
		liveMoney(t, a.world)
		startFleet(t, a.world)
		confirmation := sentAbout(t, a, mail, "premium_ended", "Your subscription to Alpha was canceled")
		require.Contains(t, confirmation.Text, "Your subscription to Membership was canceled by Alpha.")
		require.Contains(t, confirmation.Text, "Your access ended on ")
		require.Contains(t, confirmation.Text, "You won't be charged again.")
		require.Contains(t, confirmation.Text, "If you didn't expect this, please contact us: https://alpha.example/help")
		log, err := customerMessages(t, a.alpha, customerOf(a.alice))
		require.NoError(t, err)
		require.Empty(t, ofType(log, "subscription_canceled"), "access ended with the cancel: one fact, one confirmation")
	})
	t.Run("OR-J39-S15/a-refund-that-revokes-access-sends-its-receipt-and-no-ending", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _, sub := purchasedMembershipWith(t, 7*24, func(w *world) { w.deps.Email = mail; alphaProfile(w) })
		a.clock.Advance(time.Hour)
		paid, err := a.alpha.ListPayments(t.Context(), billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		_, err = a.alpha.RefundPayment(t.Context(), "refund-not-cancel", paid.Items[0].ID, billing.RefundPaymentParams{Full: true, RevokeAccess: true, Reason: "Refund, not a cancel"})
		require.NoError(t, err)
		current := subscriptionState(t, a, sub.ID, "active")
		require.Nil(t, current.CanceledAt, "a refund never cancels")
		// The convergence notify pass records the revoked period's end.
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		alice := customerOf(a.alice).UUID()
		_, err = converge.NewConvergeEngine(database, a.clock).Converge(merchant.WithID(t.Context(), a.alpha.MerchantID()), converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &alice})
		require.NoError(t, err)
		liveMoney(t, a.world)
		startFleet(t, a.world)
		receipt := sentAbout(t, a, mail, "refund_completed", "Your refund from Alpha")
		require.Contains(t, receipt.Text, "We refunded 10.00 USD")
		var log []billing.CustomerMessage
		require.Eventually(t, func() bool {
			log, err = customerMessages(t, a.alpha, customerOf(a.alice))
			return err == nil && len(ofType(log, "premium_ended")) > 0
		}, 20*time.Second, 50*time.Millisecond, "the refunded period's access end is recorded")
		for _, end := range ofType(log, "premium_ended") {
			require.Equal(t, billing.MessageDisabled, end.Status, "a refund's access end confirms nothing by default")
		}
		require.Empty(t, ofType(log, "subscription_canceled"))
		for _, email := range mail.to(a.alice.Email) {
			require.NotContains(t, []string{"Your subscription to Alpha has ended", "Your subscription to Alpha was canceled", "Your subscription to Alpha is canceled"}, email.Subject)
		}
	})
	t.Run("OR-J39-S16/the-log-route-lists-a-customers-messages-with-their-statuses", func(t *testing.T) {
		mail := &alertMailbox{}
		a, p := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
		alice := customerOf(a.alice)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, saleInput(t, a, p), map[string]string{"Idempotency-Key": "logged-on-test-psp"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		paidExternally(t, a, alice, messageSale(t, a), "logged-receipt")
		startFleet(t, a.world)
		settledMessages(t, a.world, alice, 2)
		first, err := a.alphaRemote.ListCustomerMessages(t.Context(), alice, billing.CustomerMessageListParams{PageRequest: billing.PageRequest{Limit: 1}})
		require.NoError(t, err)
		require.Len(t, first.Items, 1)
		require.NotEmpty(t, first.Next)
		second, err := a.alphaRemote.ListCustomerMessages(t.Context(), alice, billing.CustomerMessageListParams{PageRequest: billing.PageRequest{Limit: 1, Cursor: first.Next}})
		require.NoError(t, err)
		require.Len(t, second.Items, 1)
		require.Empty(t, second.Next)
		sent, test := first.Items[0], second.Items[0]
		require.Equal(t, receiptEvent, sent.EventType)
		require.Equal(t, billing.MessageEmail, sent.Channel)
		require.Equal(t, billing.MessageSent, sent.Status, "newest first")
		require.Equal(t, 1, sent.Attempts)
		require.Equal(t, a.alice.Email, deref(sent.Recipient))
		require.NotNil(t, sent.SentAt)
		require.Nil(t, sent.LastError)
		require.Equal(t, alice, sent.CustomerID)
		require.Equal(t, billing.MessageTestEnvironment, test.Status)
		require.Zero(t, test.Attempts)
		require.Nil(t, test.Recipient)
		require.Nil(t, test.SentAt)
		events, err := a.alpha.ListEvents(t.Context(), billing.EventListParams{Types: []string{receiptEvent}, Limit: 100})
		require.NoError(t, err)
		var facts []string
		for _, e := range events.Events {
			facts = append(facts, e.ID)
		}
		require.ElementsMatch(t, []string{sent.EventID.String(), test.EventID.String()}, facts, "each names its fact in the event log")
		inProcess, err := a.alpha.ListCustomerMessages(t.Context(), alice, billing.CustomerMessageListParams{})
		require.NoError(t, err)
		require.Equal(t, []billing.CustomerMessage{sent, test}, inProcess.Items, "the in-process client answers alike")
		other, err := a.betaRemote.ListCustomerMessages(t.Context(), alice, billing.CustomerMessageListParams{})
		require.NoError(t, err)
		require.Empty(t, other.Items, "another merchant's credential reads its own log")
	})
	t.Run("OR-J39-S17/a-preview-renders-a-candidate-template-and-refuses-an-invalid-one", func(t *testing.T) {
		a, _ := newPaymentWorld(t, func(w *world) {
			alphaProfile(w)
			declareMessages(w, billing.MessageSettings{Events: map[string]billing.MessageEventSettings{receiptEvent: {Templates: map[string]billing.MessageTemplate{"en": {
				Subject: "Saved receipt", Text: "The saved template.",
			}}}}})
		})
		candidate := &billing.MessageTemplate{
			Subject: "Receipt for {{.Customer.Name}} from {{.Merchant.Name}}",
			Text:    "You paid {{.Event.Amount}} for {{.Event.ProductName}}.\nManage it: {{.Links.ManageBilling}}",
		}
		preview, err := a.alphaRemote.PreviewMessage(t.Context(), billing.PreviewMessageParams{EventType: receiptEvent, Template: candidate})
		require.NoError(t, err)
		require.Equal(t, receiptEvent, preview.EventType)
		require.Equal(t, "en", preview.Language)
		require.Equal(t, "Receipt for Ada Lovelace from Alpha", preview.Subject)
		require.NotNil(t, preview.Text)
		require.Contains(t, *preview.Text, "You paid 12.50 USD for Field guide.\nManage it: https://alpha.example/billing")
		require.Nil(t, preview.HTML, "the candidate has no html body")
		saved, err := a.alpha.PreviewMessage(t.Context(), billing.PreviewMessageParams{EventType: receiptEvent})
		require.NoError(t, err)
		require.Equal(t, "Saved receipt", saved.Subject, "a preview saves nothing")
		_, err = a.alphaRemote.PreviewMessage(t.Context(), billing.PreviewMessageParams{EventType: receiptEvent, Template: &billing.MessageTemplate{Subject: "Receipt", Text: "Total: {{.Event.Total}}"}})
		var refusal *billing.StatusError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, http.StatusBadRequest, refusal.Status)
		require.Equal(t, billing.CodeMessageTemplateInvalid, refusal.Code)
		require.Equal(t, "template", deref(refusal.Param))
		require.Contains(t, refusal.Message, "can't evaluate field Total")
		_, err = a.alphaRemote.PreviewMessage(t.Context(), billing.PreviewMessageParams{EventType: receiptEvent, Template: &billing.MessageTemplate{Subject: "Receipt", Text: "{{if lt .Event.AccessEnded true}}ended{{end}}"}})
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, billing.CodeMessageTemplateInvalid, refusal.Code)
		require.Contains(t, refusal.Message, "lt cannot order a bool", "a comparison it cannot make is named as one")
		_, err = a.alpha.PreviewMessage(t.Context(), billing.PreviewMessageParams{EventType: "invoice.paid"})
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		require.Equal(t, "event_type", deref(refusal.Param))
	})
	t.Run("OR-J39-S18/a-test-message-goes-only-to-the-alert-address", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.Email = mail
			alphaProfile(w)
			m := cfgMerchant(w.cfg, "alpha")
			m.AlertEmail = ptr("ops@alpha.example")
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		sent, err := a.alphaRemote.CreateTestMessage(t.Context(), billing.CreateTestMessageParams{EventType: "refund_completed"})
		require.NoError(t, err)
		require.Equal(t, "ops@alpha.example", sent.Recipient)
		require.Equal(t, "Your refund from Alpha", sent.Message.Subject)
		emails := mail.all()
		require.Len(t, emails, 1)
		require.Equal(t, "ops@alpha.example", emails[0].To)
		require.Equal(t, "Your refund from Alpha", emails[0].Subject)
		require.Contains(t, emails[0].Text, "We refunded 12.50 USD for Field guide.")
		require.Equal(t, "Alpha", emails[0].From.Name)
		// The request has no address to name: another field is refused.
		status, raw := a.request(t, http.MethodPost, "/v1/merchant/messages/test", a.alphaKey.Secret, map[string]any{"event_type": "refund_completed", "to": a.alice.Email})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeUnknownField))
		require.Len(t, mail.all(), 1)
		require.Empty(t, mail.to(a.alice.Email))
		log, err := customerMessages(t, a.alpha, customerOf(a.alice))
		require.NoError(t, err)
		require.Empty(t, log, "a test is not a customer message")
		// A merchant with no alert address is refused.
		_, err = a.betaRemote.CreateTestMessage(t.Context(), billing.CreateTestMessageParams{EventType: "refund_completed"})
		var refusal *billing.StatusError
		require.True(t, errors.As(err, &refusal), "%v", err)
		require.Equal(t, http.StatusConflict, refusal.Status)
		require.Equal(t, billing.CodeAlertEmailRequired, refusal.Code)
		require.Len(t, mail.all(), 1)
		// A merchant sends at most ten tests an hour.
		for range 9 {
			_, err := a.alphaRemote.CreateTestMessage(t.Context(), billing.CreateTestMessageParams{EventType: receiptEvent})
			require.NoError(t, err)
		}
		_, err = a.alphaRemote.CreateTestMessage(t.Context(), billing.CreateTestMessageParams{EventType: receiptEvent})
		require.True(t, errors.As(err, &refusal), "%v", err)
		require.Equal(t, http.StatusTooManyRequests, refusal.Status)
		require.Equal(t, billing.CodeRateLimitExceeded, refusal.Code)
		require.Len(t, mail.all(), 10, "the eleventh test is not sent")
	})
	t.Run("OR-J39-S19/only-a-refused-recipient-is-final-a-refused-sender-retries-with-a-finding", func(t *testing.T) {
		t.Run("recipient-refused", func(t *testing.T) {
			server := smtptest.Start(t, smtptest.Options{RefuseRecipient: func(string) string { return "550 5.1.1 no such user" }})
			a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = smtpSender(t, server, "") })
			alice := customerOf(a.alice)
			paidExternally(t, a, alice, messageSale(t, a), "refused-recipient")
			fleet := startFleet(t, a.world)
			log := settledMessages(t, a.world, alice, 1)
			messagesSettled(t, fleet)
			require.Equal(t, billing.MessageFailed, log[0].Status)
			require.Equal(t, billing.MessageRefused, lastError(log[0]))
			require.Equal(t, 1, log[0].Attempts, "a recipient refused for good is not retried")
			require.Empty(t, server.Messages())
		})
		t.Run("sender-refused", func(t *testing.T) {
			server := smtptest.Start(t, smtptest.Options{Username: "openrails", Password: "the-right-one"})
			sender := &swappableSender{to: smtpSender(t, server, "a-wrong-one")}
			a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = sender })
			alice := customerOf(a.alice)
			paidExternally(t, a, alice, messageSale(t, a), "refused-sender")
			fleet := startFleet(t, a.world)
			require.Eventually(t, func() bool {
				log, err := customerMessages(t, a.alpha, alice)
				return err == nil && len(log) == 1 && log[0].Status == billing.MessageQueued && log[0].Attempts >= 1 &&
					lastError(log[0]) == billing.MessageSenderRefused
			}, 30*time.Second, 20*time.Millisecond, "a refused sender waits")
			// Each finding change follows the attempt's settle, in a
			// transaction of its own.
			senderFindings := func() ([]billing.Finding, bool) {
				page, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.customer.messages_sender_refused"})
				if err != nil {
					return nil, false
				}
				return page.Items, true
			}
			var findings []billing.Finding
			require.Eventually(t, func() bool {
				found, ok := senderFindings()
				findings = found
				return ok && len(found) == 1
			}, 30*time.Second, 20*time.Millisecond, "a refused sender raises a finding")
			require.Equal(t, "deployment_sender", findings[0].SubjectKey)
			require.Equal(t, "AUTH", findings[0].Evidence["step"])
			require.EqualValues(t, 535, findings[0].Evidence["reply_code"])
			require.Empty(t, server.Messages())
			// Its credentials fixed, the sender takes a retry, which resolves
			// the finding.
			sender.set(smtpSender(t, server, "the-right-one"))
			require.Eventually(t, func() bool {
				jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.customer_message").States(rivertype.JobStateScheduled))
				return err == nil && len(jobs.Jobs) == 1
			}, 30*time.Second, 20*time.Millisecond, "the waiting message's job is snoozed")
			_, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()+
				" SET scheduled_at = now() WHERE kind = 'openrails.customer_message' AND state = 'scheduled'")
			require.NoError(t, err)
			require.Equal(t, billing.MessageSent, settledMessages(t, a.world, alice, 1)[0].Status)
			require.Len(t, server.Messages(), 1)
			require.Eventually(t, func() bool {
				found, ok := senderFindings()
				return ok && len(found) == 0
			}, 30*time.Second, 20*time.Millisecond, "the next send resolves it")
		})
	})
	t.Run("OR-J39-S20/a-last-attempt-whose-job-ends-mid-send-settles-failed", func(t *testing.T) {
		mail := &stalledMailbox{refuse: messageSendAttempts - 1, stalled: make(chan struct{})}
		a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
		alice := customerOf(a.alice)
		paidExternally(t, a, alice, messageSale(t, a), "stalled-receipt")
		fleet := promptFleet(t, a.world)
		select {
		case <-mail.stalled:
		case <-time.After(30 * time.Second):
			t.Fatal("the last attempt never reached the sender")
		}
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, fleet.StopAndCancel(stop), "the job's context ends while the sender holds its last attempt")
		log, err := customerMessages(t, a.alpha, alice)
		require.NoError(t, err)
		require.Len(t, log, 1)
		require.Equal(t, billing.MessageFailed, log[0].Status, "not left sending")
		require.Equal(t, billing.MessageSendFailed, lastError(log[0]))
		require.Equal(t, messageSendAttempts, log[0].Attempts)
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
			a := ccbillWebhookWorld(t, func(w *world) { w.deps.Email = mail; w.posture = "limited" })
			decline(t, a, "0912233445566778801")
			liveMoney(t, a.world)
			startFleet(t, a.world)
			log := settledMessages(t, a.world, customerOf(a.alice), 1)
			require.Equal(t, "payment_method_failed", log[0].EventType)
			require.Equal(t, billing.MessageDisabled, log[0].Status, "the checkout page told the customer")
			require.Empty(t, mail.all())
		})
		t.Run("turned-on-on-a-sandbox-psp", func(t *testing.T) {
			mail := &alertMailbox{}
			on := true
			a := ccbillWebhookWorld(t, func(w *world) {
				w.deps.Email = mail
				w.posture = "limited"
				declareMessages(w, billing.MessageSettings{Events: map[string]billing.MessageEventSettings{"payment_method_failed": {Enabled: &on}}})
			})
			decline(t, a, "0912233445566778802")
			startFleet(t, a.world)
			log := settledMessages(t, a.world, customerOf(a.alice), 1)
			require.Equal(t, billing.MessageTestEnvironment, log[0].Status, "the decline names its sandbox PSP")
			require.Empty(t, mail.all())
		})
	})
	t.Run("OR-J39-S22/a-refund-found-more-than-a-week-late-sends-no-receipt", func(t *testing.T) {
		// refundFound is alice's sale refunded at the provider and found late
		// after it by the refresh, which reads on from where its last pass,
		// at the sale, stopped; with its messages sent.
		refundFound := func(t *testing.T, late time.Duration) (*authorityWorld, *alertMailbox) {
			t.Helper()
			mail := &alertMailbox{}
			a, p := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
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
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "psp_refresh_watermarks"}.Sanitize()+" w JOIN "+
				pgx.Identifier{a.schema, "psps"}.Sanitize()+" p ON p.merchant_id = w.merchant_id AND p.id = w.psp_id"+
				" WHERE w.merchant_id = $1 AND w.event_domain = 'applied_events' AND p.rail = 'stripe'", merchant).Scan(&read))
			require.Equal(t, 1, read, "the refresh has read the Stripe account up to the sale")
			_, err := p.core.Refund(charge, 1000)
			require.NoError(t, err)
			// No pass runs until late after the refund; the next reads on
			// from the last one's watermark, the refund's window included.
			a.clock.Advance(late)
			refreshMerchant(t, fleet, merchant)
			paid, err := a.alpha.GetPayment(t.Context(), *invoice.Payment.PaymentID)
			require.NoError(t, err)
			require.Len(t, paid.Refunds, 1, "the refresh records the refund")
			liveMoney(t, a.world)
			held.send(t, fleet)
			return a, mail
		}
		t.Run("minutes-late", func(t *testing.T) {
			a, mail := refundFound(t, 10*time.Minute)
			receipt := sentAbout(t, a, mail, "refund_completed", "Your refund from Alpha")
			require.Contains(t, receipt.Text, "We refunded 10.00 USD")
		})
		t.Run("eight-days-late", func(t *testing.T) {
			a, mail := refundFound(t, 8*24*time.Hour)
			alice := customerOf(a.alice)
			log, err := customerMessages(t, a.alpha, alice)
			require.NoError(t, err)
			require.True(t, ended(log))
			require.Empty(t, ofType(log, "refund_completed"), "old news records no receipt")
			require.False(t, factEmitted(t, a.alpha, "refund_completed", alice))
			for _, email := range mail.to(a.alice.Email) {
				require.NotEqual(t, "Your refund from Alpha", email.Subject)
			}
		})
	})
	t.Run("OR-J39-S23/a-void-is-confirmed-as-a-canceled-charge", func(t *testing.T) {
		mail := &alertMailbox{}
		a := ccbillWebhookWorld(t, func(w *world) { w.deps.Email = mail; w.posture = "limited" })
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
		require.Contains(t, receipt.Text, "Your payment of 10.00 USD")
		require.Contains(t, receipt.Text, "was canceled; you weren't charged.")
		require.NotContains(t, receipt.Text, "refund")
	})
	t.Run("OR-J39-S24/a-subscriptions-first-payment-sends-its-receipt", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _, sub := purchasedMembershipWith(t, 7*24, func(w *world) { w.deps.Email = mail; alphaProfile(w) })
		liveMoney(t, a.world)
		startFleet(t, a.world)
		receipt := sentAbout(t, a, mail, "premium_started", "Your subscription to Alpha has started")
		day := func(at *time.Time) string { return at.UTC().Format("January 2, 2006") }
		require.Contains(t, receipt.Text, "Thank you for subscribing to Membership.")
		require.Contains(t, receipt.Text, "Amount paid: 10.00 USD\nBilling period: "+day(sub.CurrentPeriodStartsAt)+" to "+day(sub.CurrentPeriodEndsAt))
		require.Contains(t, receipt.HTML, "<strong>10.00 USD</strong>")
	})
	t.Run("OR-J39-S25/a-staff-refund-completed-a-week-late-sends-its-receipt", func(t *testing.T) {
		mail := &alertMailbox{}
		// Begun nine days ago: the refund settles eight days on, never in
		// the future.
		a, p := newPaymentWorld(t, func(w *world) { w.deps.Email = mail; w.clock.Advance(-9 * 24 * time.Hour) })
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, saleInput(t, a, p), map[string]string{"Idempotency-Key": "refunded-late-by-staff"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		payment := *invoice.Payment.PaymentID
		// The provider refunds, but its answer is lost: the refund completes
		// only when recovery finds it, eight days later.
		p.mu.Lock()
		p.lostRefundResponse = true
		p.mu.Unlock()
		_, _ = a.alpha.RefundPayment(t.Context(), "refund-completed-late", payment, billing.RefundPaymentParams{Amount: 10_000_000, Reason: "Customer asked"})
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
		require.Eventually(t, func() bool {
			read, err := a.alpha.GetPayment(t.Context(), payment)
			return err == nil && read.AmountRefunded == 10_000_000
		}, 30*time.Second, 20*time.Millisecond, "recovery completes the staff refund")
		liveMoney(t, a.world)
		held.send(t, fleet)
		receipt := sentAbout(t, a, mail, "refund_completed", "Your refund from Alpha")
		require.Contains(t, receipt.Text, "We refunded 10.00 USD")
	})
	t.Run("OR-J39-S26/a-facts-message-is-sent-with-no-dispatcher-running", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
		alice := customerOf(a.alice)
		paidExternally(t, a, alice, messageSale(t, a), "undispatched-receipt")
		// A fleet the engine never started: nothing listens for the fact's
		// commit, and no periodic pass runs.
		fleet := hostFleet(t, a.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, fleet.Start(t.Context()))
		log := settledMessages(t, a.world, alice, 1)
		require.Equal(t, receiptEvent, log[0].EventType)
		require.Equal(t, billing.MessageSent, log[0].Status, "the fact's commit queued its send job")
		require.Len(t, mail.to(a.alice.Email), 1)
	})
	t.Run("OR-J39-S27/a-fact-recorded-twice-queues-one-message-and-one-send-job", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		alice := customerOf(a.alice)
		database := embedded.Graph(a.engine).Runtime.DB
		fact := models.NotificationEvent{ID: uuid.New(), CustomerID: alice.UUID(), EventType: receiptEvent}
		for range 2 {
			again := fact
			require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
				return subscriptions.NewNotificationService(database.NewWithPgxTx(tx)).CreateIfAbsent(ctx, &again)
			}))
		}
		log, err := customerMessages(t, a.alpha, alice)
		require.NoError(t, err)
		require.Len(t, log, 1, "one message for the fact")
		require.Equal(t, billing.MessageQueued, log[0].Status, "queued with its send job")
		fleet := hostFleet(t, a.world)
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.customer_message"))
		require.NoError(t, err)
		require.Len(t, jobs.Jobs, 1, "one send job, queued in the fact's transaction")
	})
	t.Run("OR-J39-S30/erasing-a-customer-clears-its-notification-facts-from-the-event-log", func(t *testing.T) {
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			w.deps.Email = &alertMailbox{}
		})
		provisioner, err := a.alphaRemote.CreateProvisioningToken(t.Context(), billing.CreateProvisioningTokenParams{Name: "owned directory"})
		require.NoError(t, err)
		id := uuid.NewString()
		user := map[string]any{"schemas": []string{hostSCIMUserSchema}, "externalId": id, "userName": "erased-facts", "displayName": "Erased Facts",
			"emails": []any{map[string]any{"value": "erased-facts@directory.invalid", "primary": true}}, "active": true}
		status, raw := a.request(t, http.MethodPost, "/v1/app/scim/v2/Users", provisioner.Token, user)
		require.Equal(t, http.StatusCreated, status, string(raw))
		erased, alice := billing.CustomerID(uuid.MustParse(id)), customerOf(a.alice)
		paidExternally(t, a, erased, messageSale(t, a), "erased-facts")
		paidExternally(t, a, alice, messageSale(t, a), "kept-facts")
		receipts := billing.EventListParams{Types: []string{receiptEvent}, Limit: 1}
		page, err := a.alpha.ListEvents(t.Context(), receipts)
		require.NoError(t, err)
		require.Len(t, page.Events, 1)
		require.Equal(t, erased.String(), page.Events[0].Subject.ID)
		require.True(t, page.HasMore, "the reader's cursor rests on the erased customer's fact")
		require.True(t, invoiceCompletedFor(t, a.alpha, erased))
		status, raw = a.request(t, http.MethodDelete, "/v1/app/scim/v2/Users/"+id, provisioner.Token, nil)
		require.Equal(t, http.StatusNoContent, status, string(raw))
		require.False(t, factEmitted(t, a.alpha, receiptEvent, erased), "erasure clears the customer's notification facts from the log")
		require.True(t, factEmitted(t, a.alpha, receiptEvent, alice), "another customer's facts stay")
		require.True(t, invoiceCompletedFor(t, a.alpha, erased), "its billing facts stay")
		receipts.After = page.NextCursor
		next, err := a.alpha.ListEvents(t.Context(), receipts)
		require.NoError(t, err, "a cursor resting on an erased fact reads on")
		require.Len(t, next.Events, 1)
		require.Equal(t, alice.String(), next.Events[0].Subject.ID)
		database := embedded.Graph(a.engine).Runtime.DB
		replay := models.NotificationEvent{ID: uuid.MustParse(strings.TrimPrefix(page.Events[0].ID, "ntf_")), CustomerID: erased.UUID(), EventType: receiptEvent}
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
			return subscriptions.NewNotificationService(database.NewWithPgxTx(tx)).CreateIfAbsent(ctx, &replay)
		}))
		require.False(t, factEmitted(t, a.alpha, receiptEvent, erased), "a replay of an erased fact publishes nothing")
		log, err := customerMessages(t, a.alpha, erased)
		require.NoError(t, err)
		require.Empty(t, log, "and queues no message")
	})
}

// declareMessages gives alpha the messages document s.
func declareMessages(w *world, s billing.MessageSettings) {
	declaration := cfgMerchant(w.cfg, "alpha")
	declaration.Messages = &s
	setCfgMerchant(&w.cfg, "alpha", declaration)
}

// alphaProfile gives alpha a profile with its support and billing pages.
func alphaProfile(w *world) {
	declaration := cfgMerchant(w.cfg, "alpha")
	declaration.Profile = &billing.MerchantProfile{SupportURL: "https://alpha.example/help", BillingURL: "https://alpha.example/billing"}
	setCfgMerchant(&w.cfg, "alpha", declaration)
}

// liveMoney declares alpha's PSPs live, as a live merchant's are, so the
// messages of facts on them send: a world with test seams has test PSPs
// only. A scenario calls it once its business is done and before its
// messages' jobs run, so only the send job reads it.
func liveMoney(t *testing.T, w *world) {
	t.Helper()
	_, err := w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "psps"}.Sanitize()+" SET environment = 'live' WHERE merchant_id = $1", w.alpha.MerchantID().UUID())
	require.NoError(t, err)
}

// sentAbout waits until every one of alice's messages has ended, then
// requires one sent message about eventType and one email with subject,
// and returns the email.
func sentAbout(t *testing.T, a *authorityWorld, mail *alertMailbox, eventType, subject string) openrails.Email {
	t.Helper()
	alice := customerOf(a.alice)
	var log []billing.CustomerMessage
	require.Eventually(t, func() bool {
		rows, err := customerMessages(t, a.alpha, alice)
		if err != nil || len(ofType(rows, eventType)) == 0 || !ended(rows) {
			return false
		}
		log = rows
		return true
	}, 30*time.Second, 20*time.Millisecond, "every message ends")
	about := ofType(log, eventType)
	require.Len(t, about, 1, "one message per fact")
	require.Equal(t, billing.MessageSent, about[0].Status)
	var emails []openrails.Email
	for _, email := range mail.to(a.alice.Email) {
		if email.Subject == subject {
			emails = append(emails, email)
		}
	}
	require.Len(t, emails, 1, "one %q among %d emails", subject, len(mail.to(a.alice.Email)))
	return emails[0]
}

// ofType is the log's messages about eventType.
func ofType(log []billing.CustomerMessage, eventType string) []billing.CustomerMessage {
	var out []billing.CustomerMessage
	for _, m := range log {
		if m.EventType == eventType {
			out = append(out, m)
		}
	}
	return out
}

// ended reports whether every message of the log has ended.
func ended(log []billing.CustomerMessage) bool {
	for _, m := range log {
		if m.Status == billing.MessageQueued || m.Status == billing.MessageSending {
			return false
		}
	}
	return true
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
	invoice, err := a.alpha.CreateInvoice(t.Context(), key, billing.CreateInvoiceParams{CustomerID: customer, Lines: lines})
	require.NoError(t, err)
	_, err = a.alpha.RecordExternalPayment(t.Context(), billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: 10_000_000, TransactionID: "bank-" + key})
	require.NoError(t, err)
}

// customerMessages is the customer's message log as client's route lists
// it, every page, oldest first.
func customerMessages(t *testing.T, client *openrails.Client, customer billing.CustomerID) ([]billing.CustomerMessage, error) {
	var out []billing.CustomerMessage
	var params billing.CustomerMessageListParams
	for {
		page, err := client.ListCustomerMessages(t.Context(), customer, params)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Items...)
		if page.Next == "" {
			break
		}
		params.Cursor = page.Next
	}
	slices.Reverse(out)
	return out, nil
}

// settledMessages waits for n of alpha's messages to the customer and for
// each to end.
func settledMessages(t *testing.T, w *world, customer billing.CustomerID, n int) []billing.CustomerMessage {
	t.Helper()
	var log []billing.CustomerMessage
	require.Eventually(t, func() bool {
		rows, err := customerMessages(t, w.alpha, customer)
		if err != nil || len(rows) != n || !ended(rows) {
			return false
		}
		log = rows
		return true
	}, 30*time.Second, 20*time.Millisecond, "every message ends")
	return log
}

// heldFleet starts a fleet that holds customer message sends until the
// scenario sends them (heldMessages.send), and runs no periodic pass: a
// message queued with its fact waits, its job snoozed, until its PSP is live.
func heldFleet(t *testing.T, w *world) (*river.Client[pgx.Tx], *heldMessages) {
	t.Helper()
	held := &heldMessages{}
	fleet, err := riverhelpers.New(t.Context(), w.pool, &river.Config{Schema: w.schema + "_river", Queues: map[string]river.QueueConfig{openrails.QueueBilling: {MaxWorkers: 2}},
		Middleware: []rivertype.Middleware{held}}, w.engine.RiverJobs())
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = fleet.StopAndCancel(ctx)
	})
	fleet.PeriodicJobs().Clear()
	require.NoError(t, fleet.Start(t.Context()))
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
	if job.Kind == "openrails.customer_message" && !open {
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
	require.Eventually(t, func() bool {
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.customer_message").States(rivertype.JobStateAvailable,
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
	require.Eventually(t, func() bool {
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.customer_message").States(rivertype.JobStateAvailable,
			rivertype.JobStatePending, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled))
		return err == nil && len(jobs.Jobs) == 0
	}, 30*time.Second, 20*time.Millisecond, "every customer message job settles")
}

// factEmitted reports whether the event log holds the customer's fact.
func factEmitted(t *testing.T, client *openrails.Client, eventType string, customer billing.CustomerID) bool {
	t.Helper()
	page, err := client.ListEvents(t.Context(), billing.EventListParams{Types: []string{eventType}, Limit: 100})
	require.NoError(t, err)
	for _, e := range page.Events {
		if e.Subject.ID == customer.String() {
			return true
		}
	}
	return false
}

// invoiceCompletedFor is whether client's log holds an invoice.paid
// fact naming customer.
func invoiceCompletedFor(t *testing.T, client *openrails.Client, customer billing.CustomerID) bool {
	t.Helper()
	page, err := client.ListEvents(t.Context(), billing.EventListParams{Types: []string{string(billing.HostEventInvoicePaid)}, Limit: 100})
	require.NoError(t, err)
	for _, e := range page.Events {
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

// to is what the mailbox delivered to address.
func (m *alertMailbox) to(address string) []openrails.Email {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []openrails.Email
	for _, email := range m.sent {
		if email.To == address {
			out = append(out, email)
		}
	}
	return out
}

// all is everything the mailbox delivered.
func (m *alertMailbox) all() []openrails.Email {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]openrails.Email(nil), m.sent...)
}

// messageSendAttempts is a message's tries (messages.SendAttempts).
const messageSendAttempts = 10

// smtpSender is helpers/smtp to server through adapters/smtpmail, as the
// server builds it from email_smtp, signing in with password when the server
// asks for one.
func smtpSender(t *testing.T, server *smtptest.Server, password string) openrails.EmailSender {
	t.Helper()
	cfg := smtp.Config{Host: server.Host, Port: server.Port, From: "billing@alpha.example", Timeout: 5 * time.Second}
	if password != "" {
		cfg.Username, cfg.Password = "openrails", password
	}
	sender, err := smtp.New(cfg)
	require.NoError(t, err)
	return smtpmail.EmailSender(sender)
}

// swappableSender sends through to, which a scenario replaces.
type swappableSender struct {
	mu sync.Mutex
	to openrails.EmailSender
}

func (s *swappableSender) sender() openrails.EmailSender {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.to
}

func (s *swappableSender) set(to openrails.EmailSender) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.to = to
}

func (s *swappableSender) Send(ctx context.Context, m openrails.Email) error {
	return s.sender().Send(ctx, m)
}

func (s *swappableSender) CheckHealth(ctx context.Context) error { return s.sender().CheckHealth(ctx) }

// stalledMailbox refuses its first refuse sends, then holds the next until
// its context ends.
type stalledMailbox struct {
	mu      sync.Mutex
	refuse  int
	held    bool
	stalled chan struct{}
}

func (m *stalledMailbox) Send(ctx context.Context, _ openrails.Email) error {
	m.mu.Lock()
	refuse := m.refuse > 0
	if refuse {
		m.refuse--
	} else if !m.held {
		m.held = true
		close(m.stalled)
	}
	m.mu.Unlock()
	if refuse {
		return errors.New("critical mailbox is unavailable")
	}
	<-ctx.Done()
	return ctx.Err()
}

func (m *stalledMailbox) CheckHealth(context.Context) error { return nil }

// dataRefusedMailbox's mail server refuses every message at DATA.
type dataRefusedMailbox struct{ alertMailbox }

func (*dataRefusedMailbox) Send(context.Context, openrails.Email) error {
	return fmt.Errorf("smtp: DATA: %w", &textproto.Error{Code: 554, Msg: "5.7.1 rejected for a@example.test"})
}

// offlineMailbox's mail server cannot be reached.
type offlineMailbox struct{ alertMailbox }

func (*offlineMailbox) Send(context.Context, openrails.Email) error {
	return fmt.Errorf("smtp: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")})
}

// promptFleet is a fleet that retries a failed job at once and runs no
// periodic pass, so a message reaches its last attempt within a scenario.
func promptFleet(t *testing.T, w *world) *river.Client[pgx.Tx] {
	t.Helper()
	fleet, err := riverhelpers.New(t.Context(), w.pool, &river.Config{Schema: w.schema + "_river", Queues: map[string]river.QueueConfig{openrails.QueueBilling: {MaxWorkers: 2}},
		RetryPolicy: retryAtOnce{}, FetchCooldown: 5 * time.Millisecond, FetchPollInterval: 20 * time.Millisecond}, w.engine.RiverJobs())
	require.NoError(t, err)
	fleet.PeriodicJobs().Clear()
	require.NoError(t, fleet.Start(t.Context()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = fleet.StopAndCancel(ctx)
	})
	return fleet
}

type retryAtOnce struct{}

func (retryAtOnce) NextRetry(*rivertype.JobRow) time.Time {
	return time.Now().Add(10 * time.Millisecond)
}

// messageJob is the send job of the customer's one message and the service
// that works it, for a scenario that runs its attempts itself.
func messageJob(t *testing.T, a *authorityWorld, customer billing.CustomerID) (billingfact.SendArgs, *messages.Service) {
	t.Helper()
	log, err := customerMessages(t, a.alpha, customer)
	require.NoError(t, err)
	require.Len(t, log, 1)
	return billingfact.SendArgs{MerchantID: a.alpha.MerchantID().UUID(), MessageID: log[0].ID.UUID()}, embedded.Graph(a.engine).Runtime.Messages
}

// ofStatus is log's messages in status.
func ofStatus(log []billing.CustomerMessage, status billing.MessageStatus) []billing.CustomerMessage {
	var out []billing.CustomerMessage
	for _, m := range log {
		if m.Status == status {
			out = append(out, m)
		}
	}
	return out
}

// lastError is m's last error; empty after a send.
func lastError(m billing.CustomerMessage) billing.MessageError {
	if m.LastError == nil {
		return ""
	}
	return *m.LastError
}
