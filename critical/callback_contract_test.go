//go:build integration

package critical_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// These bytes/signatures are produced on the external provider side, without
// calling OpenRails' signature parser or settlement code to build the oracle.
func stripeNotice(t *testing.T, id, kind string, object stripemock.Object) []byte {
	t.Helper()
	if strings.HasPrefix(kind, "charge.dispute.") {
		object = stripeFixtureBalanceTransactions(t, object, 0)
	}
	body, err := json.Marshal(map[string]any{"id": id, "object": "event", "type": kind, "created": time.Now().Unix(), "livemode": false, "data": map[string]any{"object": object}})
	require.NoError(t, err)
	return body
}

// stripeFixtureBalanceTransactions supplies Stripe's cash evidence for the
// ordinary full-dispute fixtures. Scenarios about claim-only or partial
// movements set their own balance_transactions.
func stripeFixtureBalanceTransactions(t *testing.T, obj stripemock.Object, creditedAt int64) stripemock.Object {
	t.Helper()
	if _, explicit := obj["balance_transactions"]; explicit {
		return obj
	}
	status, _ := obj["status"].(string)
	if status != "needs_response" && status != "under_review" && status != "lost" && status != "won" {
		return obj
	}
	raw, err := json.Marshal(obj)
	require.NoError(t, err)
	var d struct {
		ID                   string
		Amount               int64
		Currency             string
		Created              int64
		PaymentMethodDetails struct {
			Card struct {
				CaseType string `json:"case_type"`
			}
		} `json:"payment_method_details"`
	}
	require.NoError(t, json.Unmarshal(raw, &d))
	if d.ID == "" || d.Amount <= 0 || d.PaymentMethodDetails.Card.CaseType == "resolution" || d.PaymentMethodDetails.Card.CaseType == "block" {
		return obj
	}
	moves := []stripemock.Object{{"id": "txn_fixture_debit_" + d.ID, "amount": -d.Amount, "currency": d.Currency, "created": d.Created, "reporting_category": "dispute"}}
	if status == "won" {
		if creditedAt == 0 {
			creditedAt = d.Created
		}
		moves = append(moves, stripemock.Object{"id": "txn_fixture_credit_" + d.ID, "amount": d.Amount, "currency": d.Currency, "created": creditedAt, "reporting_category": "dispute_reversal"})
	}
	var out stripemock.Object
	require.NoError(t, json.Unmarshal(raw, &out))
	out["balance_transactions"] = moves
	return out
}

// stripeFixtureWin keeps the original withdrawal date and dates the issuer
// credit after any intervening refund.
func stripeFixtureWin(t *testing.T, a *authorityWorld, dispute stripemock.Object) stripemock.Object {
	t.Helper()
	a.clock.Advance(time.Second)
	dispute["status"] = "won"
	return stripeFixtureBalanceTransactions(t, dispute, a.clock.Now().Unix())
}

func stripeSignature(body []byte, secret string) string {
	at := fmt.Sprint(time.Now().Unix())
	h := hmac.New(sha256.New, []byte(secret))
	_, _ = h.Write([]byte(at + "."))
	_, _ = h.Write(body)
	return "t=" + at + ",v1=" + hex.EncodeToString(h.Sum(nil))
}

func callback(t *testing.T, a *authorityWorld, account string, body []byte, signature string) (int, string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.server.URL+"/v1/webhooks/stripe/"+account, bytes.NewReader(body))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")
	if signature != "" {
		r.Header.Set("Stripe-Signature", signature)
	}
	response, err := a.server.Client().Do(r)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(raw)
}

func unknownSale(t *testing.T, a *authorityWorld, p *providerLedger) (*river.Client[pgx.Tx], billing.CheckoutSession, stripemock.Object) {
	t.Helper()
	fleet := hostFleet(t, a.world)
	input := saleInput(t, a, p)
	p.interruptPaymentResponses()
	_, _ = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "accepted-unknown-sale"})
	sessions, err := invoke[*billing.ListPage[billing.CheckoutSession]](t.Context(), a.alpha, "ListCheckoutSessions", billing.CheckoutSessionListParams{CustomerID: customerOf(a.alice)})
	require.NoError(t, err)
	require.Len(t, sessions.Items, 1)
	session := sessions.Items[0]
	require.Equal(t, billing.CheckoutSessionOpen, session.Status)
	require.Equal(t, billing.PaymentIntentProcessing, session.Payment.Status)
	require.Nil(t, session.InvoiceID)
	effects := p.effects(t)
	require.Len(t, effects, 1)
	require.EqualValues(t, 3000, effects[0].Amount)
	p.restorePaymentResponses()
	return fleet, session, p.core.PaymentIntent(effects[0].Operation)
}

func recoverSale(t *testing.T, a *authorityWorld, p *providerLedger, fleet *river.Client[pgx.Tx], id billing.CheckoutSessionID) *billing.Invoice {
	t.Helper()
	a.clock.Advance(20 * time.Minute)
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
	require.NoError(t, err)
	require.NotEmpty(t, jobs.Jobs)
	for _, row := range jobs.Jobs {
		if jobWaits(fleet, row) {
			_, err := fleet.JobRetry(t.Context(), row.ID)
			require.NoError(t, err)
		}
	}
	require.NoError(t, a.engine.Start(t.Context()))
	require.NoError(t, fleet.Start(t.Context()))
	return settledSale(t, a, p, id)
}

func waitForCheckoutInvoice(t *testing.T, a *authorityWorld, id billing.CheckoutSessionID) *billing.Invoice {
	t.Helper()
	var session *billing.CheckoutSession
	eventually(t, func() bool {
		var err error
		session, err = a.alpha.Checkouts().Get(t.Context(), id)
		return err == nil && session.Status == billing.CheckoutSessionComplete && session.InvoiceID != nil
	}, 20*time.Second, 20*time.Millisecond)
	invoice, err := a.alpha.Invoices().Get(t.Context(), *session.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.Equal(t, &session.ID, invoice.CheckoutSessionID)
	return invoice
}

func settledSale(t *testing.T, a *authorityWorld, p *providerLedger, id billing.CheckoutSessionID) *billing.Invoice {
	t.Helper()
	invoice := waitForCheckoutInvoice(t, a, id)
	require.NotNil(t, invoice.Payment.PaymentID)
	payment, err := a.alpha.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
	require.NoError(t, err)
	require.Equal(t, decUSD(30_000_000), payment.Amount)
	require.Equal(t, billing.PaymentSucceeded, payment.Status)
	events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled", "invoice.paid"}, Limit: 100})
	require.NoError(t, err)
	require.Len(t, events.Data, 2)
	require.Len(t, p.effects(t), 1)
	require.EqualValues(t, 3000, p.effects(t)[0].Amount)
	return invoice
}

// A signed callback must itself commit a new wakeup. Starting the real host
// workers at the unchanged business clock then proves that the callback
// released verification; no manual retry or fallback sweep can make it pass.
func callbackSettlesSale(t *testing.T, a *authorityWorld, p *providerLedger, queue *river.Client[pgx.Tx], session billing.CheckoutSession, deliver func()) *billing.Invoice {
	t.Helper()
	before, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
	require.NoError(t, err)
	at := a.clock.Now()
	deliver()
	after, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
	require.NoError(t, err)
	require.Len(t, after.Jobs, len(before.Jobs)+1, "the signed notice must durably wake the original accepted operation")
	sameInstant(t, at, a.clock.Now())
	require.NoError(t, a.engine.Start(t.Context()))
	require.NoError(t, queue.Start(t.Context()))
	return settledSale(t, a, p, session.ID)
}

// nmiScheduleNotice delivers NMI's signed recurring.subscription.update notice
// for a schedule.
func nmiScheduleNotice(t *testing.T, a *authorityWorld, id, schedule string) {
	t.Helper()
	status, raw := nmiSignedNotice(t, a, id, schedule, fmt.Sprint(time.Now().Unix()))
	require.Equal(t, http.StatusOK, status, raw)
}

// nmiSignedNotice posts that notice signed under nonce.
func nmiSignedNotice(t *testing.T, a *authorityWorld, id, schedule, nonce string) (int, string) {
	t.Helper()
	return nmiSignedDelivery(t, a, map[string]any{"event_id": id, "event_type": "recurring.subscription.update", "event_body": map[string]any{"subscription_id": schedule, "merchant": map[string]string{"id": "critical-gateway"}}}, nonce)
}

// nmiSignedDelivery posts event signed under nonce, as NMI signs:
// HMAC-SHA256 over "<nonce>.<body>", sent as "t=<nonce>,s=<hex>".
func nmiSignedDelivery(t *testing.T, a *authorityWorld, event map[string]any, nonce string) (int, string) {
	t.Helper()
	body, err := json.Marshal(event)
	require.NoError(t, err)
	return nmiSignedBody(t, a, body, nonce)
}

// nmiSignedBody posts body signed under nonce.
func nmiSignedBody(t *testing.T, a *authorityWorld, body []byte, nonce string) (int, string) {
	t.Helper()
	h := hmac.New(sha256.New, []byte("critical-nmi-webhook"))
	_, _ = h.Write([]byte(nonce + "."))
	_, _ = h.Write(body)
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.server.URL+"/v1/webhooks/nmi/critical-gateway", bytes.NewReader(body))
	require.NoError(t, err)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Webhook-Signature", "t="+nonce+",s="+hex.EncodeToString(h.Sum(nil)))
	response, err := a.server.Client().Do(r)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(raw)
}

func TestCallbackContracts(t *testing.T) {
	t.Run("OR-J28-S05/callback-during-fetch-keeps-a-follow-up-until-new-evidence-is-read", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		due := *sub.CurrentPeriodEndsAt
		a.clock.advanceTo(due.Add(time.Hour))
		queue := hostFleet(t, a.world)
		queue.PeriodicJobs().Clear()
		gate := p.core.Hold(func(r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/query.php") {
				return false
			}
			_ = r.ParseForm()
			return r.Form.Get("report_type") == "transaction" && r.Form.Get("subscription_id") == *sub.RailSubscriptionID
		}, nmimock.HoldResponse)
		defer gate.Release()
		notice := func(id string) { nmiScheduleNotice(t, a, id, *sub.RailSubscriptionID) }
		notice("evt_before_fetch")
		jobs, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.subscription_converge"))
		require.NoError(t, err)
		require.Len(t, jobs.Jobs, 1)
		first := jobs.Jobs[0]
		_, err = queue.JobRetry(t.Context(), first.ID)
		require.NoError(t, err)
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, queue.Start(t.Context()))
		select {
		case <-gate.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("first fetch never captured its provider snapshot")
		}
		p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		require.NoError(t, p.persist(t.Context()))
		notice("evt_while_fetch_running")
		jobs, err = queue.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.subscription_converge"))
		require.NoError(t, err)
		require.Len(t, jobs.Jobs, 2, "a callback cannot disappear into the already captured snapshot")
		var follow *rivertype.JobRow
		for _, job := range jobs.Jobs {
			if job.ID != first.ID {
				follow = job
			}
		}
		require.NotNil(t, follow)
		var followArgs struct {
			After int64 `json:"after"`
		}
		require.NoError(t, json.Unmarshal(follow.EncodedArgs, &followArgs))
		require.Equal(t, first.ID, followArgs.After)
		gate.Release()
		eventually(t, func() bool {
			job, err := queue.JobGet(t.Context(), first.ID)
			return err == nil && job.State == rivertype.JobStateCompleted
		}, 20*time.Second, 20*time.Millisecond)
		_, err = queue.JobRetry(t.Context(), follow.ID)
		require.NoError(t, err)
		eventually(t, func() bool {
			job, err := queue.JobGet(t.Context(), follow.ID)
			return err == nil && job.State == rivertype.JobStateCompleted
		}, 20*time.Second, 20*time.Millisecond)
		nmiRenewalReadback(t, a, p, sub)
	})
	t.Run("OR-J28-S01/signed-account-bound-evidence-settles-the-original-invoice", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		fleet, session, object := unknownSale(t, a, p)
		body := stripeNotice(t, "evt_account_bound", "payment_intent.succeeded", object)
		callbackSettlesSale(t, a, p, fleet, session, func() {
			status, raw := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
			require.Equal(t, http.StatusOK, status, raw)
		})
		foreign, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.beta, "ListPayments", billing.PaymentListParams{})
		require.NoError(t, err)
		require.Empty(t, foreign.Items)
	})
	t.Run("OR-J28-S02/invalid-signature-and-account-cannot-admit-money", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		fleet, session, object := unknownSale(t, a, p)
		body := stripeNotice(t, "evt_refused", "payment_intent.succeeded", object)
		beforeJobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		for _, profile := range []struct {
			name, account, signature string
			body                     []byte
		}{
			{"missing", "acct_e2e", "", body},
			{"wrong-secret", "acct_e2e", stripeSignature(body, "whsec_foreign"), body},
			{"tampered", "acct_e2e", stripeSignature(body, "whsec_critical_fixture"), append(append([]byte(nil), body...), ' ')},
			{"foreign-account", "acct_other", stripeSignature(body, "whsec_critical_fixture"), body},
		} {
			t.Run(profile.name, func(t *testing.T) {
				status, raw := callback(t, a, profile.account, profile.body, profile.signature)
				require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, status, raw)
				current, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
				require.NoError(t, err)
				require.Equal(t, billing.PaymentIntentProcessing, current.Payment.Status)
				require.Nil(t, current.InvoiceID)
				facts, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled", "invoice.paid"}, Limit: 100})
				require.NoError(t, err)
				require.Empty(t, facts.Data)
				require.Len(t, p.effects(t), 1)
				jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
				require.NoError(t, err)
				require.Len(t, jobs.Jobs, len(beforeJobs.Jobs), "a refused notice cannot wake financial work")
			})
		}
		callbackSettlesSale(t, a, p, fleet, session, func() {
			status, raw := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
			require.Equal(t, http.StatusOK, status, raw)
		})
	})
	t.Run("OR-J28-S03/previous-signing-secret-expires-at-the-declared-deadline", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			psp := m.PSPs["stripe"]
			psp.RetiringWebhookSecrets = []billing.RetiringSecret{{
				Value:     "whsec_previous_fixture",
				ExpiresAt: w.clock.Now().Add(time.Hour),
			}}
			m.PSPs["stripe"] = psp
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		fleet, session, object := unknownSale(t, a, p)
		body := stripeNotice(t, "evt_overlap", "payment_intent.succeeded", object)
		callbackSettlesSale(t, a, p, fleet, session, func() {
			status, raw := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_previous_fixture"))
			require.Equal(t, http.StatusOK, status, raw)
		})
		a.clock.Advance(time.Hour)
		status, raw := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_previous_fixture"))
		require.Equal(t, http.StatusUnauthorized, status, raw)
		status, raw = callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
		require.Equal(t, http.StatusOK, status, raw)
		settledSale(t, a, p, session.ID)
	})
	t.Run("OR-J28-S04/duplicate-and-old-observations-cannot-regress-settlement", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		fleet, session, object := unknownSale(t, a, p)
		body := stripeNotice(t, "evt_once", "payment_intent.succeeded", object)
		settled := callbackSettlesSale(t, a, p, fleet, session, func() {
			for range 2 {
				status, raw := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
				require.Equal(t, http.StatusOK, status, raw)
			}
		})
		object["status"] = "processing"
		old := stripeNotice(t, "evt_older_processing", "payment_intent.processing", object)
		for _, notice := range [][]byte{old, body, old} {
			status, raw := callback(t, a, "acct_e2e", notice, stripeSignature(notice, "whsec_critical_fixture"))
			require.Equal(t, http.StatusOK, status, raw)
		}
		require.Equal(t, settled.Payment.PaymentID, settledSale(t, a, p, session.ID).Payment.PaymentID)
	})
	t.Run("OR-J28-S08/a-thin-checkout-session-event-hydrates-and-settles-its-invoice", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			psp := m.PSPs["stripe"]
			psp.Secrets["webhook_signing_secret_thin"] = "whsec_critical_thin"
			m.PSPs["stripe"] = psp
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		// No pass runs: only the thin notice can settle the invoice.
		quietFleet(t, a.world)
		p.core.SendThinEventsTo(a.server.URL+"/v1/webhooks/stripe/acct_e2e", "whsec_critical_thin")
		sale := saleInput(t, a, p)
		hosted := billing.CreateMyCheckoutSessionParams{Lines: sale.Lines, ExpectedTotal: sale.ExpectedTotal, Payment: &billing.PaymentParams{ReturnURL: alphaSite + "/paid"}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, hosted, map[string]string{"Idempotency-Key": "thin-hosted"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		checkout := readCheckout(t, raw)
		require.Nil(t, checkout.InvoiceID)
		require.NotNil(t, checkout.Payment.NextAction)
		require.Equal(t, "redirect_to_url", checkout.Payment.NextAction.Type)
		session := strings.TrimPrefix(*checkout.Payment.NextAction.URL, stripemock.CheckoutURL)

		event, err := p.core.CompleteCheckoutSession(t.Context(), session)
		require.NoError(t, err, "the thin checkout.session.completed is read back from Stripe and acknowledged")
		require.Equal(t, 1, p.core.Reads("/v2/core/events/"+event))
		require.Positive(t, p.core.Reads("/v1/checkout/sessions/"+session), "the session is read at its canonical URL")
		settled := waitForCheckoutInvoice(t, a, checkout.ID)
		require.NotNil(t, settled.Payment.PaymentID)
		payment, err := a.alpha.Payments().Get(t.Context(), *settled.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, payment.Status)
		require.Equal(t, decUSD(30_000_000), payment.Amount)

		require.NoError(t, p.core.Redeliver(t.Context(), event))
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1, "a redelivered thin event settles nothing twice")
		effects := p.effects(t)
		require.Len(t, effects, 1)
		require.EqualValues(t, 3000, effects[0].Amount)
	})
}
