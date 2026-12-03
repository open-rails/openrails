//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// writeRecord is what a provider_intents row records of its write.
type writeRecord struct {
	ID             uuid.UUID
	Kind           string
	Status         string
	Attempts       int32
	Origin         string
	Actor          *string
	Rail           string
	PSPID          *uuid.UUID
	SubscriptionID *uuid.UUID
	Lease          *time.Time
	CreatedAt      time.Time
	ExecutedAt     *time.Time
	Reason         *string
	Evidence       []byte
}

const writeRecordColumns = "id, intent_type, status, attempts, origin, actor, rail, psp_id, subscription_id, lease_expires_at, created_at, executed_at, last_failure_reason, result_evidence"

func scanWriteRecord(row pgx.CollectableRow) (writeRecord, error) {
	var r writeRecord
	err := row.Scan(&r.ID, &r.Kind, &r.Status, &r.Attempts, &r.Origin, &r.Actor, &r.Rail, &r.PSPID, &r.SubscriptionID, &r.Lease, &r.CreatedAt, &r.ExecutedAt, &r.Reason, &r.Evidence)
	return r, err
}

// writeRecordOf reads one intent's record on its own connection: what any
// other process sees committed.
func writeRecordOf(t *testing.T, w *world, id uuid.UUID) writeRecord {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT "+writeRecordColumns+" FROM "+pgx.Identifier{w.schema, "provider_intents"}.Sanitize()+" WHERE id = $1", id)
	require.NoError(t, err)
	r, err := pgx.CollectExactlyOneRow(rows, scanWriteRecord)
	require.NoError(t, err)
	return r
}

// intentAttempt is an intent's status, claimed attempts and the attempt the
// breaker sent.
func intentAttempt(t *testing.T, w *world, id uuid.UUID) (status string, attempts int32, sent *int32) {
	t.Helper()
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT status, attempts, sent_attempt FROM "+pgx.Identifier{w.schema, "provider_intents"}.Sanitize()+" WHERE id = $1", id).
		Scan(&status, &attempts, &sent))
	return status, attempts, sent
}

func TestOperationsHistory(t *testing.T) {
	t.Run("OR-J43-S08/a-provider-writes-claim-commits-before-its-call-and-survives-a-crash", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		a.clock.Advance(due.Sub(a.clock.Now()))
		// Stripe takes the renewal's charge; its answer is held while the
		// worker that sent it dies.
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		p.mu.Lock()
		p.responseGate = gate
		p.mu.Unlock()
		defer gate.unblock()
		queue := hostFleet(t, a.world)
		prior, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		known := map[string]bool{}
		for _, job := range prior.Jobs {
			var args map[string]string
			require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
			known[args["intent_id"]] = true
		}
		child := startWorkerProcess(t, a.world, p)
		_, err = queue.Insert(t.Context(), registeredJob{KindName: "openrails.billing_pass"}, &river.InsertOpts{Queue: queueBilling})
		require.NoError(t, err)
		select {
		case <-gate.arrived:
		case <-time.After(15 * time.Second):
			t.Fatal("the renewal never reached Stripe")
		}
		jobs, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		var running *rivertype.JobRow
		var intent uuid.UUID
		for _, job := range jobs.Jobs {
			var args map[string]string
			require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
			if job.State == rivertype.JobStateRunning && !known[args["intent_id"]] {
				running, intent = job, uuid.MustParse(args["intent_id"])
			}
		}
		require.NotNil(t, running, "the renewal runs as a durable operation")

		// Stripe holds the charge and OpenRails has no answer: the claim is
		// already committed, visible to every other connection.
		held := writeRecordOf(t, a.world, intent)
		require.Equal(t, "in_flight", held.Status, "claimed before the call")
		require.Positive(t, held.Attempts)
		require.NotNil(t, held.Lease)
		require.Equal(t, "system", held.Origin, "a renewal is the system's")
		require.Equal(t, "stripe", held.Rail)
		require.NotNil(t, held.PSPID)
		require.NotNil(t, held.SubscriptionID)
		require.Equal(t, sub.ID.UUID(), *held.SubscriptionID)
		require.Nil(t, held.ExecutedAt)

		child.kill(t)
		gate.unblock()
		orphaned := writeRecordOf(t, a.world, intent)
		require.Equal(t, "in_flight", orphaned.Status, "the claim outlives the process that made it")
		require.Equal(t, held.Attempts, orphaned.Attempts)

		a.clock.Advance(20 * time.Minute)
		lapseClaims(t, a.world)
		startWorkerProcess(t, a.world, p)
		replay, err := queue.Insert(t.Context(), replayedOperation{Payload: running.EncodedArgs}, &river.InsertOpts{Queue: queueBilling})
		require.NoError(t, err)
		renewalSettled(t, a, p, sub, due)
		require.Eventually(t, func() bool {
			job, err := queue.JobGet(t.Context(), replay.Job.ID)
			if err == nil && jobWaits(job) {
				_, _ = queue.JobRetry(t.Context(), replay.Job.ID)
			}
			return err == nil && job.State == rivertype.JobStateCompleted
		}, 20*time.Second, 20*time.Millisecond, "the recovered operation completes")
		done := writeRecordOf(t, a.world, intent)
		require.Equal(t, "succeeded", done.Status, "the charge Stripe took is recorded as taken, never as failed")
		require.Equal(t, held.Attempts, done.Attempts, "recovery read Stripe back; it sent nothing again")
		require.NotNil(t, done.ExecutedAt)
		require.Nil(t, done.Reason)
		require.True(t, done.CreatedAt.Equal(held.CreatedAt))
	})

	t.Run("OR-J43-S09/a-subscriptions-history-lists-its-provider-writes-with-their-outcome", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		a.clock.Advance(due.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewalSettled(t, a, p, sub, due)

		rows, err := a.pool.Query(t.Context(), "SELECT "+writeRecordColumns+" FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 ORDER BY created_at DESC, id DESC", a.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.NoError(t, err)
		written, err := pgx.CollectRows(rows, scanWriteRecord)
		require.NoError(t, err)
		require.NotEmpty(t, written, "the renewal is a provider write")

		var operations []billing.SubscriptionHistoryEntry
		for page := (billing.PageRequest{Limit: 2}); ; {
			history, err := invoke[*billing.SubscriptionHistory](t.Context(), a.alpha, "GetSubscriptionHistory", sub.ID, page)
			require.NoError(t, err)
			for _, e := range history.Events.Items {
				if e.Kind == "provider_operation" {
					operations = append(operations, e)
				}
			}
			require.Contains(t, history.Coverage.Sources, "provider_operation")
			if history.Events.Next == "" {
				break
			}
			page.Cursor = history.Events.Next
		}
		require.Len(t, operations, len(written), "every provider write of the subscription, once, a page at a time")
		succeeded := 0
		for i, w := range written {
			read := operations[i]
			require.Equal(t, "provider_operation:"+w.ID.String(), read.ID)
			require.True(t, read.At.Equal(w.CreatedAt), "listed at its creation")
			require.NotNil(t, read.Operation)
			require.Equal(t, billing.ProviderIntentID(w.ID), read.Operation.ID)
			require.Equal(t, w.Kind, read.Operation.Kind)
			require.Equal(t, billing.ProviderIntentStatus(w.Status), read.Operation.Status)
			if w.ExecutedAt == nil {
				require.Nil(t, read.Operation.ExecutedAt)
			} else {
				require.NotNil(t, read.Operation.ExecutedAt)
				require.True(t, read.Operation.ExecutedAt.Equal(*w.ExecutedAt))
				succeeded++
			}
			if w.Reason == nil {
				require.Empty(t, read.Operation.Reason)
			} else {
				require.Equal(t, *w.Reason, read.Operation.Reason)
			}
			require.NotNil(t, read.Attribution)
			require.Equal(t, w.Origin, read.Attribution.Origin, "who asked")
			require.NotNil(t, read.Attribution.OperationID)
			require.Equal(t, billing.ProviderIntentID(w.ID), *read.Attribution.OperationID, "the same pin_ id as the operation")
		}
		require.Positive(t, succeeded, "the renewal's charge, with when Stripe took it")
	})

	t.Run("OR-J43-S16/a-decline-is-one-transition-and-one-attempt-naming-its-renewal-invoice", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.Advance(due.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		declined := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, declined.Dunning)

		// A decline is one transition and one attempt naming the renewal
		// invoice its case runs on; the schedule is the invoice's, not a
		// change of the subscription.
		var transition, attempt *billing.SubscriptionHistoryEntry
		for page := (billing.PageRequest{Limit: 1}); ; {
			history, err := invoke[*billing.SubscriptionHistory](t.Context(), a.alpha, "GetSubscriptionHistory", sub.ID, page)
			require.NoError(t, err)
			for _, e := range history.Events.Items {
				switch {
				case e.Transition != nil && e.Transition.ToStatus == billing.SubscriptionPastDue:
					require.Nil(t, transition, "one transition to past_due")
					transition = &e
				case e.Attempt != nil && e.Attempt.Outcome == billing.AttemptOutcome("declined"):
					require.Nil(t, attempt, "one declined attempt")
					attempt = &e
				case e.Change != nil:
					require.NotEqual(t, "retry_schedule", e.Change.Kind, "no retry schedule change")
				}
			}
			if history.Events.Next == "" {
				break
			}
			page.Cursor = history.Events.Next
		}
		require.NotNil(t, transition, "the decline's status change")
		require.NotNil(t, attempt, "and the attempt it answered")
		require.NotNil(t, declined.Dunning.InvoiceID)
		require.NotNil(t, attempt.Attempt.InvoiceID)
		require.Equal(t, *declined.Dunning.InvoiceID, *attempt.Attempt.InvoiceID, "the attempt names the case's invoice")
	})

	t.Run("OR-J43-S10/a-price-keys-moves-are-configuration-history-with-their-revisions", func(t *testing.T) {
		a := newAuthorityWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "tiered", DisplayName: "Tiered"})
		require.NoError(t, err)
		first, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 5_000_000, BillingIntervalMonths: ptr(1)}})
		require.NoError(t, err)
		a.clock.Advance(time.Hour)
		// New terms on the key: a new version, which the key moves to.
		second, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 7_000_000, BillingIntervalMonths: ptr(1)}})
		require.NoError(t, err)
		require.NotEqual(t, first.ID, second.ID)
		a.clock.Advance(time.Hour)
		_, err = invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{Archived: catalog.Field[bool]{Set: true, Value: true}})
		require.NoError(t, err)
		a.clock.Advance(time.Hour)
		_, err = invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{Archived: catalog.Field[bool]{Set: true, Value: false}})
		require.NoError(t, err)
		current, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", second.ID)
		require.NoError(t, err)

		entries := objectHistory(t, a.alphaRemote, billing.LogObjectPrice, "tiered:monthly")
		require.Equal(t, []billing.LogAction{billing.LogActionMove, billing.LogActionMove, billing.LogActionUpdate, billing.LogActionCreate}, actions(entries), "one entry per price change, with standalone moves for product changes")
		var moves []billing.LogEntry
		for _, e := range entries {
			if e.Action == billing.LogActionMove || changeOf(t, e).Move != nil {
				moves = append(moves, e)
			}
		}
		type move struct {
			price    billing.PriceID
			archived bool
			revision int64
		}
		var got []move
		for _, e := range moves {
			require.True(t, strings.HasPrefix(string(e.Actor), "staff:"), e.Actor)
			require.Equal(t, billing.LogSourceAPI, e.Source)
			c := changeOf(t, e)
			require.NotNil(t, c.Revision, "a move carries its key's revision")
			revision := *c.Revision
			if c.Move != nil {
				c = *c.Move
			}
			got = append(got, move{c.PriceID, c.Archived, revision})
		}
		require.Equal(t, []move{
			{second.ID, false, current.Revision}, // the product unarchived: the key names its price again
			{second.ID, true, current.Revision},  // the product archived: it names none
			{second.ID, false, second.Revision},
			{first.ID, false, first.Revision},
		}, got, "newest first")
		all := historyOf(t, a.alphaRemote, billing.LogListParams{})
		require.Contains(t, all, moves[0], "moves list with every other change")

		history, err := invoke[*billing.ListPage[billing.PriceKeyMovement]](t.Context(), a.alphaRemote, "ListPriceHistory", second.ID, billing.PageRequest{})
		require.NoError(t, err)
		require.Len(t, history.Items, len(moves), "the price's history is its key's moves")
		for i, item := range history.Items {
			require.True(t, item.EffectiveAt.Equal(moves[i].OccurredAt))
			require.Equal(t, got[i].price, item.Price.ID)
			require.Equal(t, got[i].archived, item.Archived)
		}
		paged, err := invoke[*billing.ListPage[billing.PriceKeyMovement]](t.Context(), a.alphaRemote, "ListPriceHistory", first.ID, billing.PageRequest{Limit: 3})
		require.NoError(t, err)
		require.Len(t, paged.Items, 3)
		require.NotEmpty(t, paged.Next)
		rest, err := invoke[*billing.ListPage[billing.PriceKeyMovement]](t.Context(), a.alphaRemote, "ListPriceHistory", first.ID, billing.PageRequest{Limit: 3, Cursor: paged.Next})
		require.NoError(t, err)
		require.Len(t, rest.Items, 1)
		require.Equal(t, first.ID, rest.Items[0].Price.ID, "either version reads its key's whole history")

		// Standalone movements already stored remain readable beside folded ones.
		legacy, err := json.Marshal(map[string]any{"version": 1, "revision": first.Revision, "price_id": first.ID, "archived": false})
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "merchant_config_changes"}.Sanitize()+" (merchant_id, occurred_at, actor, source, object_type, object_id, action, changes) VALUES ($1, $2, 'system', 'api', 'price', 'tiered:monthly', 'move', $3)", a.alpha.MerchantID().UUID(), moves[len(moves)-1].OccurredAt.Add(-time.Hour), legacy)
		require.NoError(t, err)
		mixed, err := invoke[*billing.ListPage[billing.PriceKeyMovement]](t.Context(), a.alphaRemote, "ListPriceHistory", second.ID, billing.PageRequest{})
		require.NoError(t, err)
		require.Len(t, mixed.Items, 5)
		require.Equal(t, first.ID, mixed.Items[4].Price.ID)
		require.False(t, mixed.Items[4].Archived)
	})

	t.Run("OR-J43-S11/the-breaker-marks-an-attempt-sent-before-its-provider-call", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		enableLifecycleMaintenance(t, a)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		vaults := journal.core.Vaults()
		require.Len(t, vaults, 1)

		// What the database holds while NMI has the delete.
		type observed struct {
			intent   uuid.UUID
			status   string
			attempts int32
			sent     *int32
		}
		var mu sync.Mutex
		var seen []observed
		intents := pgx.Identifier{a.schema, "provider_intents"}.Sanitize()
		journal.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/v5/customers/"+vaults[0].ID)
		}, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
			var o observed
			_ = a.pool.QueryRow(r.Context(), "SELECT id, status, attempts, sent_attempt FROM "+intents+" WHERE intent_type = 'nmi_vault_delete' AND payload->>'payment_method_id' = $1",
				method.ID.UUID().String()).Scan(&o.intent, &o.status, &o.attempts, &o.sent)
			mu.Lock()
			seen = append(seen, o)
			mu.Unlock()
			return next(), nil
		})
		status, raw = a.request(t, http.MethodDelete, "/v1/me/payment-methods/"+method.ID.String(), a.aliceToken, nil)
		journal.core.ClearIntercepts()
		require.Equal(t, http.StatusNoContent, status, string(raw))
		require.Empty(t, journal.core.Vaults())

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, seen, 1, "one delete reached NMI")
		during := seen[0]
		require.NotEqual(t, uuid.Nil, during.intent)
		require.Equal(t, "in_flight", during.status, "claimed before NMI saw it")
		require.NotNil(t, during.sent, "the breaker admitted the attempt before NMI saw it")
		require.Equal(t, during.attempts, *during.sent, "the attempt in flight is the one sent")

		// The intent is the delete's record: the customer's, sent to the
		// card's PSP, executed, with NMI's answer.
		done := writeRecordOf(t, a.world, during.intent)
		require.Equal(t, "succeeded", done.Status)
		require.Equal(t, "nmi_vault_delete", done.Kind)
		require.Equal(t, "user", done.Origin, "a customer's own card removal is the customer's")
		require.NotNil(t, done.Actor)
		require.NotEmpty(t, *done.Actor)
		require.Equal(t, "nmi", done.Rail)
		require.Equal(t, psps.Items[0].ID.UUID(), *done.PSPID)
		require.Equal(t, during.attempts, done.Attempts, "sent once")
		require.NotNil(t, done.ExecutedAt)
		require.NotEmpty(t, done.Evidence, "NMI's answer is kept")
		_, _, sent := intentAttempt(t, a.world, during.intent)
		require.Equal(t, during.sent, sent)
	})

	t.Run("OR-J43-S12/a-price-migrations-source-archive-waits-for-the-catalog-lock", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		target := migrationPrice(t, a, sub, "held-target", 30_000_000)
		// Another catalog writer holds the catalog lock.
		holder, err := a.pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = holder.Rollback(context.Background()) }()
		var revision int64
		require.NoError(t, holder.QueryRow(t.Context(), "SELECT catalog_revision FROM "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" WHERE id = $1 FOR UPDATE",
			a.alpha.MerchantID().UUID()).Scan(&revision))
		done := make(chan error, 1)
		go func() {
			_, err := a.alphaRemote.Catalog().Migrate(context.Background(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
			done <- err
		}()
		select {
		case err := <-done:
			t.Fatalf("the migration archived its source under another writer's catalog lock: %v", err)
		case <-time.After(2 * time.Second):
		}
		source, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", *sub.PriceID)
		require.NoError(t, err)
		require.False(t, source.Archived, "the source sells until the lock is free")
		require.NoError(t, holder.Rollback(t.Context()))
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(20 * time.Second):
			t.Fatal("the migration never finished once the lock was free")
		}
		source, err = invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", *sub.PriceID)
		require.NoError(t, err)
		require.True(t, source.Archived)

		entries := objectHistory(t, a.alphaRemote, billing.LogObjectPrice, "membership:membership-day")
		var archives, retired []billing.LogEntry
		for _, e := range entries {
			if e.Action == billing.LogActionArchive {
				archives = append(archives, e)
			}
			if c := changeOf(t, e); c.Move != nil && c.Move.Archived {
				retired = append(retired, e)
			}
		}
		require.Len(t, archives, 1, "the archive is recorded once")
		require.Len(t, retired, 1, "and the key's move to nothing once")
		require.Equal(t, archives[0], retired[0], "the archive carries its move")
		require.Equal(t, billing.LogActionArchive, entries[0].Action, "the archive is the migration's latest")
		for _, e := range []billing.LogEntry{archives[0], retired[0]} {
			require.True(t, strings.HasPrefix(string(e.Actor), "staff:"), "the migration's own actor: %s", e.Actor)
			require.EqualValues(t, source.Revision, *changeOf(t, e).Revision)
		}
		require.Equal(t, source.ID, changeOf(t, retired[0]).Move.PriceID)
	})

	t.Run("OR-J43-S13/a-parked-or-stale-claim-never-counts-as-sent", func(t *testing.T) {
		a, journal := newNMIWorld(t)
		enableLifecycleMaintenance(t, a)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID, Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		vaults := journal.core.Vaults()
		require.Len(t, vaults, 1)
		// NMI holds the delete the breaker admitted.
		arrived, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		journal.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/v5/customers/"+vaults[0].ID)
		}, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
			once.Do(func() { close(arrived) })
			<-release
			return next(), nil
		})
		defer journal.core.ClearIntercepts()
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			_, _, _ = a.do(context.Background(), http.MethodDelete, "/v1/me/payment-methods/"+method.ID.String(), a.aliceToken, nil)
		}()
		select {
		case <-arrived:
		case <-time.After(15 * time.Second):
			t.Fatal("the delete never reached NMI")
		}
		var intent uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+
			" WHERE intent_type = 'nmi_vault_delete' AND payload->>'payment_method_id' = $1", method.ID.UUID().String()).Scan(&intent))
		state, attempts, sent := intentAttempt(t, a.world, intent)
		require.Equal(t, "in_flight", state)
		require.NotNil(t, sent)
		require.Equal(t, attempts, *sent)

		// The queries the breaker and the runner run: an executor whose claim
		// is gone marks nothing, and a park of the admitted attempt, as the
		// runner parks one its handler refused before the wire, clears the mark.
		store, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		q := store.Gen(ctx)
		stale, err := q.MarkProviderIntentSent(ctx, gen.MarkProviderIntentSentParams{MerchantID: a.alpha.MerchantID().UUID(), ID: intent, Attempt: attempts + 1})
		require.NoError(t, err)
		require.Zero(t, stale, "a claim of another attempt marks nothing")
		again, err := q.MarkProviderIntentSent(ctx, gen.MarkProviderIntentSentParams{MerchantID: a.alpha.MerchantID().UUID(), ID: intent, Attempt: attempts})
		require.NoError(t, err)
		require.Zero(t, again, "nor does a second executor holding the attempt already sent")
		claimed, err := q.GetProviderIntent(ctx, gen.GetProviderIntentParams{MerchantID: a.alpha.MerchantID().UUID(), ID: intent})
		require.NoError(t, err)
		parked, err := q.ParkProviderIntent(ctx, gen.ParkProviderIntentParams{MerchantID: a.alpha.MerchantID().UUID(), ID: intent, NextAttemptAt: a.clock.Now().Add(time.Hour), Reason: ptr("refused before the wire"), ClaimToken: claimed.ClaimToken})
		require.NoError(t, err)
		require.EqualValues(t, 1, parked)
		state, after, sent := intentAttempt(t, a.world, intent)
		require.Equal(t, "pending", state)
		require.Equal(t, attempts-1, after, "a park refunds the attempt")
		require.Nil(t, sent, "so its next claim of the same attempt is not counted as sent")

		unblock()
		select {
		case <-finished:
		case <-time.After(20 * time.Second):
			t.Fatal("the held delete never returned")
		}
	})
}
