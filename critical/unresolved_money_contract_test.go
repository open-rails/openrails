//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

func TestUnresolvedMoneyContracts(t *testing.T) {
	t.Run("OR-J29-S02/checkout-process-death-recovers-accepted-money-once", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		queue := hostFleet(t, a.world)
		child := startWorkerProcess(t, a.world, p, func(c *workerProcessConfig) {
			c.HTTPAuthTenant, c.HTTPAuthPrivate = a.tenant, a.privateSigner
		})
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		p.mu.Lock()
		p.responseGate = gate
		p.mu.Unlock()
		defer gate.unblock()
		body, err := json.Marshal(input)
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, child.url+"/v1/me/checkout-sessions", bytes.NewReader(body))
		require.NoError(t, err)
		present(t, a.auth, request, a.aliceToken)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", "checkout-process-death")
		done := make(chan error, 1)
		go func() {
			response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
			if response != nil {
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
			}
			done <- err
		}()
		select {
		case <-gate.arrived:
		case err := <-done:
			t.Fatalf("checkout finished before provider acceptance barrier: %v", err)
		case <-time.After(20 * time.Second):
			t.Fatal("checkout never reached its real external payment boundary")
		}
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 3000, p.effects(t)[0].Amount)
		sessions, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: customerOf(a.alice)})
		require.NoError(t, err)
		require.Len(t, sessions.Items, 1)
		session := sessions.Items[0]
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Equal(t, billing.PaymentIntentProcessing, session.Payment.Status)
		require.Nil(t, session.InvoiceID)
		jobs, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		require.NotEmpty(t, jobs.Jobs, "accepted checkout must have a durable recovery job before the external request")
		child.kill(t)
		gate.unblock()
		require.Error(t, <-done, "the buyer's connection must actually be lost")
		a.clock.Advance(20 * time.Minute)
		lapseClaims(t, a.world)
		replacement := startWorkerProcess(t, a.world, p)
		for _, old := range jobs.Jobs {
			for range 2 {
				_, err := queue.Insert(t.Context(), replayedOperation{Payload: old.EncodedArgs}, &river.InsertOpts{Queue: queueBilling})
				require.NoError(t, err)
			}
		}
		settled := settledSale(t, a, p, session.ID)
		require.Equal(t, &session.ID, settled.CheckoutSessionID)
		require.Len(t, p.core.Submitted("/v1/payment_intents"), 1, "a replacement process must observe the accepted debit, never create another")
		replacement.kill(t)
	})
	t.Run("OR-J29-S05/catalog-and-account-retirement-preserve-accepted-terms", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		_, session, _ := unknownSale(t, a, p)
		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{})
		require.NoError(t, err)
		require.Len(t, products.Items, 1)
		product := products.Items[0]
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "sale", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(99_000_000)}})
		require.NoError(t, err)
		_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", product.ID, billing.UpdateProductParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		// Manifest-owned credentials change through a deployment, not the
		// merchant API (which requires managed Vault configuration).
		require.NoError(t, a.engine.Close(t.Context()))
		// Owner decision (2026-12-06): Disabled (archived) PSPs stop all reads
		// and writes immediately; takes_new_payments=false is the draining control.
		m := cfgMerchant(a.cfg, "alpha")
		psp := m.PSPs["stripe"]
		psp.TakesNewPayments = ptr(false)
		m.PSPs["stripe"] = psp
		setCfgMerchant(&a.cfg, "alpha", m)
		a.engine, err = embedded.New(t.Context(), a.cfg, a.deps)
		require.NoError(t, err)
		a.alpha, err = declaredMerchant(a.engine, "alpha")
		require.NoError(t, err)
		queue := hostFleet(t, a.world)
		settled := recoverSale(t, a, p, queue, session.ID)
		require.Equal(t, decUSD(30_000_000), settled.Total)
		require.Equal(t, &session.ID, settled.CheckoutSessionID)
		current, err := invoke[*billing.Product](t.Context(), a.alpha, "GetProduct", product.ID)
		require.NoError(t, err)
		require.True(t, current.Archived)
		retired, err := invoke[*billing.PSP](t.Context(), a.alpha, "GetPSP", psps.Items[0].ID)
		require.NoError(t, err)
		require.False(t, retired.TakesNewPayments)
		require.Len(t, p.effects(t), 1)
	})
	t.Run("OR-J29-S06/retention-and-export-cannot-discard-unknown-money", func(t *testing.T) {
		a, p := newPaymentWorld(t, behindWall(400*24*time.Hour, "PostgreSQL's retention guard judges a row's age on its own clock"))
		queue, session, _ := unknownSale(t, a, p)
		require.True(t, session.CreatedAt.Before(time.Now().Add(-399*24*time.Hour)), "the pending checkout must actually predate the retention window")
		p.mu.Lock()
		p.evidenceUnavailable = true
		p.mu.Unlock()
		a.clock.Advance(400 * 24 * time.Hour)
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, queue.Start(t.Context()))
		for _, kind := range []string{"openrails.billing_pass", "openrails.cleanup_expired_data"} {
			runRegistered(t, queue, kind, 2)
		}
		retained, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentIntentProcessing, retained.Payment.Status)
		require.Equal(t, decUSD(30_000_000), retained.Total)
		var archive bytes.Buffer
		require.Error(t, exportArchive(t.Context(), a.alpha, &archive), "export cannot turn unresolved money into an apparently complete book")
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: session.CustomerID})
		require.NoError(t, err)
		require.Empty(t, payments.Items, "an unverified accepted debit is retained as pending work, not fabricated settled money")
		settleOperations(t, queue)
		p.mu.Lock()
		p.evidenceUnavailable = false
		p.mu.Unlock()
		// An ambiguous 400-day-old operation backs off to DefaultBackoff.Cap
		// after an inconclusive verify.
		a.clock.Advance(intents.DefaultBackoff.Cap + time.Minute)
		jobs, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		require.NotEmpty(t, jobs.Jobs)
		for _, row := range jobs.Jobs {
			if jobWaits(queue, row) {
				_, err = queue.JobRetry(t.Context(), row.ID)
				require.NoError(t, err)
			}
		}
		settledSale(t, a, p, session.ID)
	})
}
