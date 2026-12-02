//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	riverhelpers "github.com/open-rails/helpers/river"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func hostFleet(t *testing.T, w *world, concurrency ...int) *river.Client[pgx.Tx] {
	t.Helper()
	workers := 2
	if len(concurrency) > 0 {
		workers = concurrency[0]
	}
	// River logs to the host's logger, as a host's fleet does.
	fleet, err := riverhelpers.New(t.Context(), w.pool, &river.Config{Schema: w.schema + "_river", Logger: w.deps.Logger, Queues: map[string]river.QueueConfig{openrails.QueueBilling: {MaxWorkers: workers}}}, w.engine.RiverJobs())
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, fleet.StopAndCancel(ctx))
	})
	return fleet
}

func TestProviderRecovery(t *testing.T) {
	t.Run("OR-J11-S01/accepted-payment-response-loss-recovers-without-new-debit", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		fleet := hostFleet(t, a.world)
		input := saleInput(t, a, p)
		p.interruptPaymentResponses()
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "ambiguous-purchase"})
		t.Logf("caller response after provider acceptance/loss: HTTP%d", status)
		require.NotEqual(t, http.StatusUnauthorized, status, string(raw))
		effects := p.effects(t)
		require.Len(t, effects, 1)
		require.EqualValues(t, 3000, effects[0].Amount)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		sessions, err := a.alpha.ListCheckoutSessions(t.Context(), billing.CheckoutSessionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, sessions.Items, 1)
		session := sessions.Items[0]
		require.Equal(t, billing.CheckoutSessionOpen, session.Status, "the network cut must actually leave an unresolved accepted payment")
		require.Nil(t, session.InvoiceID)
		require.Equal(t, billing.InvoicePaymentProcessing, session.Payment.Status, "an ambiguous accepted debit is not a card decline")
		p.restorePaymentResponses()
		access, err := a.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"sale:owned"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["sale:owned"], "unverified money does not grant access")
		a.clock.Advance(20 * time.Minute)
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		require.NotEmpty(t, jobs.Jobs, "accepted financial work must have a durable host-queue job")
		for _, job := range jobs.Jobs {
			if job.State != rivertype.JobStateCompleted {
				_, err = fleet.JobRetry(t.Context(), job.ID)
				require.NoError(t, err)
			}
		}
		finished, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
		defer unsubscribe()
		require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
		require.NoError(t, fleet.Start(t.Context()))
		timer := time.NewTimer(20 * time.Second)
		defer timer.Stop()
		completed := false
		for !completed {
			select {
			case event := <-finished:
				if event.Job.Kind != "openrails.provider_operation" {
					continue
				}
				require.Equal(t, river.EventKindJobCompleted, event.Kind, "financial recovery worker must complete, not fail")
				completed = true
			case <-timer.C:
				snapshot, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
				require.NoError(t, err)
				t.Fatalf("accepted operation failed to recover through the actual fleet: %+v", snapshot.Jobs)
			}
		}
		settled, err := a.alpha.GetCheckoutSession(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionComplete, settled.Status)
		require.NotNil(t, settled.InvoiceID)
		recovered, err := a.alpha.GetInvoice(t.Context(), *settled.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, recovered.Status)
		require.Equal(t, &session.ID, recovered.CheckoutSessionID)
		require.NotNil(t, recovered.Payment.PaymentID)
		payment, err := a.alpha.GetPayment(t.Context(), *recovered.Payment.PaymentID)
		require.NoError(t, err)
		require.EqualValues(t, 30_000_000, payment.Amount)
		require.Equal(t, billing.PaymentSucceeded, payment.Status)
		require.Len(t, p.effects(t), 1, "readback/recovery must not add another external economic debit")
		calls := p.core.Submitted("/v1/payment_intents")
		require.NotEmpty(t, calls)
		key := calls[0].IdempotencyKey
		require.NotEmpty(t, key)
		for _, call := range calls {
			require.Equal(t, key, call.IdempotencyKey, "a retry retains the accepted provider identity")
		}
		access, err = a.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"sale:owned"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["sale:owned"])
	})
	t.Run("OR-J11-S02/unavailable-evidence-keeps-money-unresolved", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		fleet := hostFleet(t, a.world, 1)
		input := saleInput(t, a, p)
		p.interruptPaymentResponses()
		p.unavailableEvidence(true)
		_, _ = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "unavailable-evidence-purchase"})
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		sessions, err := a.alpha.ListCheckoutSessions(t.Context(), billing.CheckoutSessionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, sessions.Items, 1)
		session := sessions.Items[0]
		require.Equal(t, billing.CheckoutSessionOpen, session.Status)
		require.Equal(t, billing.InvoicePaymentProcessing, session.Payment.Status)
		require.Nil(t, session.InvoiceID)
		require.Len(t, p.effects(t), 1)
		a.clock.Advance(20 * time.Minute)
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		require.NotEmpty(t, jobs.Jobs)
		_, err = fleet.JobRetry(t.Context(), jobs.Jobs[0].ID)
		require.NoError(t, err)
		finished, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobSnoozed, river.EventKindJobFailed)
		defer unsubscribe()
		require.NoError(t, a.engine.Start(t.Context(), openrails.WithRiverClient(fleet)))
		require.NoError(t, fleet.Start(t.Context()))
		select {
		case <-p.evidenceRequested:
		case <-time.After(15 * time.Second):
			t.Fatal("actual provider verifier did not request evidence")
		}
		for {
			select {
			case event := <-finished:
				if event.Job.ID != jobs.Jobs[0].ID {
					continue
				}
				require.NotEqual(t, river.EventKindJobFailed, event.Kind)
			case <-time.After(15 * time.Second):
				t.Fatal("financial job never durably retained its unresolved outcome")
			}
			break
		}
		held, err := a.alpha.GetCheckoutSession(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaymentProcessing, held.Payment.Status)
		require.Equal(t, billing.CheckoutSessionOpen, held.Status)
		require.Nil(t, held.InvoiceID)
		access, err := a.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"sale:owned"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["sale:owned"])
		require.Len(t, p.effects(t), 1)
		p.unavailableEvidence(false)
		p.restorePaymentResponses()
		a.clock.Advance(time.Hour)
		jobs, err = fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		for _, job := range jobs.Jobs {
			if job.State != rivertype.JobStateCompleted {
				_, err = fleet.JobRetry(t.Context(), job.ID)
				require.NoError(t, err)
			}
		}
		deadline := time.NewTimer(20 * time.Second)
		defer deadline.Stop()
		var settled *billing.CheckoutSession
		for {
			settled, err = a.alpha.GetCheckoutSession(t.Context(), session.ID)
			require.NoError(t, err)
			if settled.Status == billing.CheckoutSessionComplete {
				break
			}
			select {
			case event := <-finished:
				if event.Job.Kind == "openrails.provider_operation" {
					require.NotEqual(t, river.EventKindJobFailed, event.Kind)
				}
			case <-deadline.C:
				t.Fatal("restored provider evidence did not resolve the existing checkout")
			}
		}
		require.NotNil(t, settled.InvoiceID)
		invoice, err := a.alpha.GetInvoice(t.Context(), *settled.InvoiceID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Equal(t, &session.ID, invoice.CheckoutSessionID)
		require.Len(t, p.effects(t), 1, "restoring evidence resolves the original economic effect")
	})

}
