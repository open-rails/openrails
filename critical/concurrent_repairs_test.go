//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	striperail "github.com/open-rails/openrails/internal/rails/stripe"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/stripemock"
)

// Repairs and provider facts that race another replica's write of the same
// record: each decides from the record as it stands under its lock.
func TestConcurrentRepairs(t *testing.T) {
	t.Run("OR-J29-S301/a-convergence-grant-held-before-its-repair-grants-from-the-revoke-that-committed-meanwhile", func(t *testing.T) {
		a, _, sub := nmiMembership(t)
		customer := billing.CustomerID(uuid.New())
		now := a.clock.Now().UTC().Truncate(time.Microsecond)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		// Drift no writer makes: a member whose grant is missing, written as found.
		var drift uuid.UUID
		require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)", a.alpha.MerchantID().UUID(), customer.UUID()); err != nil {
				return err
			}
			return tx.QueryRow(ctx, "INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, card_subscription, rail_subscription_id, psp_id,"+
				" started_at, current_period_starts_at, current_period_ends_at, access_duration_hours_snapshot, provider_access_default_snapshot, created_at, updated_at)"+
				" SELECT merchant_id, $3, product_id, price_id, 'active', rail, collection_policy, card_subscription, 'grant-drift', psp_id, $4, $4, $5, access_duration_hours_snapshot, provider_access_default_snapshot, $4, $4"+
				" FROM billing.subscriptions WHERE merchant_id = $1 AND id = $2 RETURNING id",
				a.alpha.MerchantID().UUID(), sub.ID.UUID(), customer.UUID(), now.Add(-time.Hour), now.Add(30*24*time.Hour)).Scan(&drift)
		}))

		// Replica one's convergence detects the missing grant and stops before
		// its repair.
		arrived, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.BeforeRepair && site.Kind == "subscription.missing" && site.Subscription == drift {
				once.Do(func() { close(arrived) })
				<-release
			}
			return nil
		}))
		converged := make(chan error, 1)
		go func() {
			id := customer.UUID()
			_, err := converge.NewConvergeEngine(database, a.clock).Converge(context.WithoutCancel(ctx), converge.Scope{Merchant: a.alpha.MerchantID(), Customer: &id})
			converged <- err
		}()
		select {
		case <-arrived:
		case <-time.After(20 * time.Second):
			t.Fatal("convergence never reached the grant's repair")
		}
		// Replica two's staff cancel revokes the membership now.
		_, err = a.alpha.Subscriptions().Cancel(t.Context(), billing.SubscriptionID(drift), billing.CancelSubscriptionParams{Reason: "account under review", RevokeAccess: true})
		require.NoError(t, err)
		close(release)
		select {
		case err := <-converged:
			require.NoError(t, err)
		case <-time.After(20 * time.Second):
			t.Fatal("convergence did not finish")
		}

		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"nmi:member"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["nmi:member"], "the repair grants from the revoked period, not the scanned one")
		var live int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+
			" WHERE merchant_id = $1 AND source_type = 'subscription' AND source_id = $2 AND deleted_at IS NULL AND revoked_at IS NULL AND (ends_at IS NULL OR ends_at > $3)",
			a.alpha.MerchantID().UUID(), drift.String(), a.clock.Now()).Scan(&live))
		require.Zero(t, live, "no live window of the revoked membership")
	})
	t.Run("OR-J15-S301/a-psp-read-run-that-cannot-tell-whether-another-run-reads-the-psp-waits", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		psp := onlyPSP(t, a.alpha)
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: psp, Subscriptions: []billing.SubscriptionID{sub.ID}})
		require.NoError(t, err)
		queued := func() int {
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "psp_reads"}.Sanitize()+" WHERE merchant_id = $1 AND subscription_id = $2",
				a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&n))
			return n
		}
		require.Equal(t, 1, queued(), "a person's Read now waits for its run")
		before := p.core.Reads()

		// A run whose advisory lock session cannot be dialed cannot tell
		// whether another run is reading the PSP: it waits even though its
		// query pool is healthy.
		pooledCfg := a.pool.Config()
		pooledCfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheDescribe
		pooled, err := pgxpool.NewWithConfig(t.Context(), pooledCfg)
		require.NoError(t, err)
		defer pooled.Close()
		badSession := a.pool.Config()
		badSession.ConnConfig.Host = "127.0.0.1"
		badSession.ConnConfig.Port = 1
		badSession.ConnConfig.Fallbacks = nil
		badSession.ConnConfig.ConnectTimeout = 250 * time.Millisecond
		uncheckableDB, err := db.NewWithPGXPoolAndSessions(slog.Default(), pooled, a.schema, badSession)
		require.NoError(t, err)
		v := worldVerifier(a.world)
		v.DB = uncheckableDB

		args := jobargs.PSPReadsArgs{MerchantID: a.alpha.MerchantID().UUID(), PSPID: psp.UUID()}
		raw, err := json.Marshal(args)
		require.NoError(t, err)
		attempted := a.clock.Now()
		job := &river.Job[jobargs.PSPReadsArgs]{JobRow: &rivertype.JobRow{ID: 1 << 40, Kind: jobargs.KindPSPReads, EncodedArgs: raw, AttemptedAt: &attempted}, Args: args}
		err = (&riverjobs.PSPReadsWorker{Verifier: v}).Work(merchant.WithID(t.Context(), a.alpha.MerchantID()), job)
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, err, &snooze, "a run that cannot tell waits")
		require.Equal(t, before, p.core.Reads(), "it reads nothing from NMI")
		require.Equal(t, 1, queued(), "the read stays queued for the run that can tell")
	})
	t.Run("OR-J25-S301/a-stop-naming-no-instant-after-a-replica-ahead-posted-the-charge-stops-where-it-was-posted", func(t *testing.T) {
		w := runningChargeWorld(t)
		customer, _ := fundedCustomer(t, w)
		input := billing.StartUsageSessionParams{Reference: "skewed-stop", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600)}
		_, err := w.alpha.UsageSessions().Start(t.Context(), input)
		require.NoError(t, err)
		w.clock.Advance(600 * time.Second)
		// Replica one's clock runs two seconds ahead: its billing (an
		// agreement's end) takes the charge through its own now.
		money := internalengine.Graph(w.engine).Runtime.LedgerService
		invoice, err := money.BillUsageNow(merchant.WithID(t.Context(), w.alpha.MerchantID()), customer.UUID(), walletUnit, w.clock.Now().Add(2*time.Second))
		require.NoError(t, err)
		require.NotNil(t, invoice)
		require.EqualValues(t, 602, invoice.Total)
		posted, err := w.alpha.UsageSessions().Get(t.Context(), input.Reference)
		require.NoError(t, err)
		require.EqualValues(t, 602, parseCredits(t, posted.PostedAmount))
		// Replica two's host stops it at once, naming no instant.
		stopped, err := w.alpha.UsageSessions().Stop(t.Context(), input.Reference, billing.StopUsageSessionParams{})
		require.NoError(t, err, "a stop is never refused for another replica's clock")
		require.Equal(t, billing.UsageSessionStopped, stopped.Status)
		require.EqualValues(t, 602, parseCredits(t, stopped.ChargedAmount))
		w.clock.Advance(time.Hour)
		final, err := w.alpha.UsageSessions().Get(t.Context(), input.Reference)
		require.NoError(t, err)
		require.EqualValues(t, 602, parseCredits(t, final.ChargedAmount), "a stopped charge accrues nothing more")
		require.EqualValues(t, 602, parseCredits(t, final.PostedAmount))
	})
	t.Run("OR-J22-S301/a-spend-replayed-at-its-key-after-its-grant-emptied-draws-nothing-more", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		soon := w.clock.Now().Add(24 * time.Hour)
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{
			{CustomerID: customer, Currency: walletUnit, Amount: decCredits(100), Source: "critical", SourceID: "sooner", ExpiresAt: &soon},
			{CustomerID: customer, Currency: walletUnit, Amount: decCredits(100), Source: "critical", SourceID: "later"},
		})
		require.NoError(t, err)
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
		key := ledger.Coord{Operation: ledger.OpSpend, Source: "critical", SourceID: "replayed-spend"}
		spend := func() bool {
			t.Helper()
			var applied bool
			require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				var err error
				applied, err = ledger.NewBook(database.NewWithPgxTx(tx).Gen(ctx), w.alpha.MerchantID().UUID(), w.clock.Now).
					Spend(ctx, customer.UUID(), walletUnit, 100, customer.String(), "", key)
				return err
			}))
			return applied
		}
		// The spend empties the sooner grant; its replay finds the later grant
		// live, at a key of its own.
		require.True(t, spend())
		require.False(t, spend(), "a replay at the spend's key is that spend")
		b, err := invoke[*billing.CreditBalance](t.Context(), w.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: walletUnit})
		require.NoError(t, err)
		require.EqualValues(t, 100, parseCredits(t, b.Balance), "one spend of 100")
		var legs int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "credit_transactions"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2 AND type = 'spend' AND source_id = $3", w.alpha.MerchantID().UUID(), customer.UUID(), key.SourceID).Scan(&legs))
		require.Equal(t, 1, legs, "one leg, from the grant the spend drew")
	})
	t.Run("OR-J15-S302/a-stripe-signup-canceled-before-its-first-converge-keeps-its-paid-charge", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		// Stripe's own end is applied, not held for review.
		armWorldDestructive(t, tw.world, true)
		tw.stripe.AddProduct("prod_gold", "Gold")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_gold", Product: "prod_gold", Amount: 1500, Interval: "month"})
		tw.mapStripe(t, tw.stripeProduct(t, "gold", "member:gold"), "stripe-gold", "price_gold")
		start := tw.clock.Now().Add(-time.Hour)
		customer := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
		sub := tw.stripe.AddSubscription(customer, "pm_alice", "price_gold", 1500, start, start.AddDate(0, 1, 0))
		tw.stripe.TagSubscription(sub, "user_id", tw.alice.ID, start)
		// She cancels at Stripe inside the debounce of her paid signup's
		// converge: its first read sees it paid and already canceled.
		tw.stripe.CancelSubscription(sub)
		tw.invoicePaid(t, sub)
		completedOnce(t, tw.fleet, kindConverge)

		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), tw.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customerOf(tw.alice)})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1, "the charge she paid is recorded")
		require.EqualValues(t, 15_000_000, parseUSD(t, payments.Items[0].Amount))
		subs := tw.subscriptions(t, customerOf(tw.alice))
		require.Len(t, subs, 1, "her subscription is recorded")
		require.Equal(t, billing.SubscriptionCanceled, subs[0].Status, "as Stripe ended it")
	})
	t.Run("OR-J46-S301/an-rdr-case-and-its-refund-on-two-replicas-book-one-return-and-a-read-of-the-refund-books-none", func(t *testing.T) {
		m := newDisputedMembership(t)
		arrived, release := make(chan struct{}), make(chan struct{})
		var once, released sync.Once
		unblock := func() { released.Do(func() { close(release) }) }
		defer unblock()
		t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.BeforeComplete && site.Kind == striperail.PreventionRefundFailpointKind {
				once.Do(func() { close(arrived) })
				<-release
			}
			return nil
		}))
		caseBody := stripeNotice(t, "evt_rdr_race", "charge.dispute.created", m.dispute("dp_rdr_race", "lost", "resolution", "subscription_canceled"))
		refundBody := stripeNotice(t, "evt_rdr_race_refund", "refund.created", stripemock.Object{"id": "re_rdr_race", "object": "refund", "amount": int64(1000), "currency": "usd",
			"charge": m.charge, "payment_intent": m.intent, "status": "succeeded", "reason": "fraudulent", "created": m.a.clock.Now().Unix(), "metadata": map[string]string{}})

		// Replica one's notice of the RDR case found no Stripe refund to take
		// and is about to book its own.
		caseDone := deliverStripe(m.a, caseBody)
		select {
		case <-arrived:
		case <-time.After(20 * time.Second):
			t.Fatal("the case's notice never reached its booking")
		}
		// Replica two's notice of Stripe's refund of the same charge either
		// finishes or waits on the case's locks.
		refundDone := deliverStripe(m.a, refundBody)
		var refund *stripeAnswer
		eventually(t, func() bool {
			select {
			case answer := <-refundDone:
				refund = &answer
				return true
			default:
			}
			return lockWaits(t, m.a.world) > 0
		}, 20*time.Second, 20*time.Millisecond)
		unblock()
		for _, done := range []<-chan stripeAnswer{caseDone, refundDone} {
			if done == refundDone && refund != nil {
				continue
			}
			select {
			case answer := <-done:
				require.NoError(t, answer.err)
				require.Equal(t, http.StatusOK, answer.status, answer.body)
			case <-time.After(20 * time.Second):
				t.Fatal("a notice did not finish")
			}
		}
		if refund != nil {
			require.NoError(t, refund.err)
			require.Equal(t, http.StatusOK, refund.status, refund.body)
		}
		require.Len(t, m.reversals(t), 1, "one return of the money, whichever notice booked it")
		require.Equal(t, "re_rdr_race", absorbedRefund(t, m.a, "dp_rdr_race"), "the case took Stripe's refund as its own")

		// The provider read then lists Stripe's refund: it is the case's
		// return, booked already.
		paid, err := m.a.alpha.Payments().Get(t.Context(), m.payment)
		require.NoError(t, err)
		require.NotNil(t, paid.PSPID)
		psp, original := paid.PSPID.UUID(), m.payment.UUID()
		var sub *uuid.UUID
		if paid.SubscriptionID != nil {
			id := paid.SubscriptionID.UUID()
			sub = &id
		}
		rt := internalengine.Graph(m.a.engine).Runtime
		changed, err := (&reconcile.PGLocalWriter{DB: rt.DB, Now: m.a.clock.Now}).RecordRefund(merchant.WithID(t.Context(), m.a.alpha.MerchantID()), reconcile.RecordRefundAction{
			PspID: &psp, Rail: "stripe", TransactionID: "re_rdr_race", AmountCents: 1000, Currency: "USD", PurchasedAt: m.a.clock.Now(),
			RefundedPaymentID: &original, SubscriptionID: sub, CustomerID: paid.CustomerID.UUID(),
			Metadata: map[string]any{"reconcile_refund_backfill": true, "provider": "stripe"}})
		require.NoError(t, err, "the read neither books a second return nor stalls on one")
		require.False(t, changed)
		require.Len(t, m.reversals(t), 1)
	})
	t.Run("OR-J34-S301/read-batches-on-two-replicas-in-one-hour-share-the-merchants-cancellation-cap", func(t *testing.T) {
		w := newWorld(t, fullWrites)
		armWorldDestructive(t, w, true)
		database, err := producerDB(w.pool, w.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
		psp := uuid.New()
		gate := func(planned int) bool {
			t.Helper()
			return reconcile.CancelsHeld(reconcile.GateCancelPass(ctx, database, w.alpha.MerchantID(), reconcile.ProviderNMI, psp, planned))
		}
		// Each batch plans three cancellations, within one pass's cap; two
		// batches in one hour would apply six.
		require.False(t, gate(3), "the first batch's cancellations apply")
		require.True(t, gate(3), "the hour's cap holds the second batch's")
		capped, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), w.alpha, "ListIncidents", billing.IncidentListParams{Type: "pull.cancellation.capped"})
		require.NoError(t, err)
		require.Len(t, capped.Items, 1, "the held batch raises the cancellation cap")
		// The hour runs on the database's clock: it is over once its start is.
		_, err = w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "merchant_cancel_windows"}.Sanitize()+
			" SET cancel_window_started_at = now() - interval '61 minutes' WHERE merchant_id = $1", w.alpha.MerchantID().UUID())
		require.NoError(t, err)
		require.False(t, gate(3), "the next hour admits them")
	})
}

type stripeAnswer struct {
	status int
	body   string
	err    error
}

// deliverStripe posts a signed Stripe notice to the world's webhook route on
// its own goroutine.
func deliverStripe(a *authorityWorld, body []byte) <-chan stripeAnswer {
	done := make(chan stripeAnswer, 1)
	signature := stripeSignature(body, "whsec_critical_fixture")
	go func() {
		r, err := http.NewRequestWithContext(context.Background(), http.MethodPost, a.server.URL+"/v1/webhooks/stripe/acct_e2e", bytes.NewReader(body))
		if err != nil {
			done <- stripeAnswer{err: err}
			return
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Stripe-Signature", signature)
		res, err := a.server.Client().Do(r)
		if err != nil {
			done <- stripeAnswer{err: err}
			return
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		done <- stripeAnswer{status: res.StatusCode, body: string(raw), err: err}
	}()
	return done
}

// lockWaits counts the world's statements waiting on a row or advisory lock.
func lockWaits(t *testing.T, w *world) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND strpos(query, $1) > 0", w.schema).Scan(&n))
	return n
}
