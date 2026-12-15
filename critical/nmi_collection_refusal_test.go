//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func TestNMICollectionRefusal(t *testing.T) {
	t.Run("OR-J26-S55/a-never-sent-collection-retains-its-proof", func(t *testing.T) {
		for _, interrupted := range []bool{false, true} {
			name := "ordinary-completion"
			if interrupted {
				name = "interrupted-completion"
			}
			t.Run(name, func(t *testing.T) {
				a, p, customer := usageBillingWorld(t, false)
				psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
				require.NoError(t, err)
				require.Len(t, psps.Items, 1)
				psp := psps.Items[0]
				client, err := nmi.NewAccountClient(slog.Default(), a.alpha.MerchantID().UUID(), psp.ID.UUID(), psp.GatewayID, &billing.NMIPSP{SecurityKey: "critical-nmi-key", Environment: billing.EnvironmentTest})
				require.NoError(t, err)
				key := client.PostureKey()
				restore := func() {
					providerposture.Process().Verify(t.Context(), key, func(context.Context) (providerposture.Verdict, error) { return providerposture.Simulated, nil })
				}
				t.Cleanup(restore)
				status := providerposture.Process().Verify(t.Context(), key, func(context.Context) (providerposture.Verdict, error) { return providerposture.Live, nil })
				require.False(t, status.Armed(), "a real-money verdict cannot arm a test account")
				if interrupted {
					_, err := a.pool.Exec(t.Context(), "CREATE FUNCTION "+pgx.Identifier{a.schema, "refuse_collection_finish"}.Sanitize()+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.intent_type='invoice_collection' AND NEW.status='failed_terminal' THEN RAISE EXCEPTION 'critical collection completion fault'; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_collection_finish BEFORE UPDATE ON "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" FOR EACH ROW EXECUTE FUNCTION "+pgx.Identifier{a.schema, "refuse_collection_finish"}.Sanitize()+"()")
					require.NoError(t, err)
					t.Cleanup(func() {
						_, err := a.pool.Exec(context.Background(), "DROP TRIGGER IF EXISTS refuse_collection_finish ON "+pgx.Identifier{a.schema, "actions"}.Sanitize())
						require.NoError(t, err)
					})
				}
				oneUsage(t, a.alpha, usageInput(customer, "unsent-collection", 3))
				a.clock.Advance(time.Second)
				fleet := startFleet(t, a.world)
				runUsageDue(t, fleet)
				var state string
				var evidence []byte
				// A refused collection leaves the invoice due at once, so each
				// usage scan that finds it open queues another. Every scan has
				// run once the fleet's start-up pass ends, and the invoice is
				// open again once none of their collections is running.
				operations := pgx.Identifier{a.schema, "actions"}.Sanitize()
				eventually(t, func() bool {
					passes, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.billing_pass").States(rivertype.JobStateCompleted, rivertype.JobStateDiscarded).First(1))
					if err != nil || len(passes.Jobs) == 0 {
						return false
					}
					var running int
					err = a.pool.QueryRow(t.Context(), "SELECT (SELECT count(*) FROM "+operations+" WHERE merchant_id=$1 AND intent_type=$2 AND status IN ('pending','in_flight')),status,result_evidence FROM "+operations+" WHERE merchant_id=$1 AND intent_type=$2 ORDER BY created_at,id LIMIT 1", a.alpha.MerchantID().UUID(), intents.TypeInvoiceCollection).Scan(&running, &state, &evidence)
					return err == nil && running == 0
				}, 20*time.Second, 20*time.Millisecond, "the registered worker must finish its first collection")
				p.money(t, 0, 0)
				var proof struct {
					NotExecuted bool   `json:"not_executed"`
					Code        string `json:"not_executed_code"`
				}
				require.NoError(t, json.Unmarshal(evidence, &proof))
				if interrupted {
					require.Equal(t, intents.StatusUnknownNeedsVerify, state)
					var retained struct {
						SubmittedAt string          `json:"submitted_at"`
						Qualified   json.RawMessage `json:"qualified_collection_nonexecution"`
					}
					require.NoError(t, json.Unmarshal(evidence, &retained))
					require.NotEmpty(t, retained.SubmittedAt)
					require.NotEmpty(t, retained.Qualified, "the qualified refusal must survive a failed local completion")
					_, err := a.pool.Exec(t.Context(), "DROP TRIGGER refuse_collection_finish ON "+pgx.Identifier{a.schema, "actions"}.Sanitize())
					require.NoError(t, err)
					a.clock.Advance(time.Hour)
					eventually(t, func() bool {
						wakeJobs(t, fleet, "openrails.provider_operation")
						err := a.pool.QueryRow(t.Context(), "SELECT status,result_evidence FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE merchant_id=$1 AND intent_type=$2 ORDER BY created_at,id LIMIT 1", a.alpha.MerchantID().UUID(), intents.TypeInvoiceCollection).Scan(&state, &evidence)
						return err == nil && state == intents.StatusFailedTerminal
					}, 15*time.Second, 20*time.Millisecond)
					p.money(t, 0, 0)
					require.NoError(t, json.Unmarshal(evidence, &proof))
				}
				require.Equal(t, intents.StatusFailedTerminal, state, "a proven unsent charge must not wait for a nonexistent provider receipt")
				require.True(t, proof.NotExecuted)
				require.Equal(t, "not_dispatched", proof.Code)
				invoice := oneUsageInvoice(t, a, customer)
				require.Equal(t, billing.InvoiceOpen, invoice.Status)
				require.Equal(t, decUSD(0), invoice.Usage.AmountPaid)
				require.Equal(t, decUSD(30_000_000), invoice.Usage.AmountDue)
				restore()
				runUsageDue(t, fleet)
				eventually(t, func() bool { return oneUsageInvoice(t, a, customer).Status == billing.InvoicePaid }, 15*time.Second, 20*time.Millisecond)
				runUsageDue(t, fleet)
				p.money(t, 1, 3000)
			})
		}
	})
}

// subscriptionCollections counts the engine collections admitted for a subscription.
func subscriptionCollections(t *testing.T, a *authorityWorld, id billing.SubscriptionID) int {
	t.Helper()
	var n int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE subscription_id=$1 AND intent_type='subscription_collection'", id.UUID()).Scan(&n))
	return n
}

// executeEngineRenewal admits and executes the due obligation through its normal runner.
func executeEngineRenewal(t *testing.T, a *authorityWorld, sub *billing.Subscription) gen.BillingAction {
	t.Helper()
	a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
	rt := internalengine.Graph(a.engine).Runtime
	var row gen.BillingAction
	require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		var err error
		row, err = rt.Collector.AdmitDueSubscriptionCollection(ctx, sub.ID.UUID(), a.clock.Now())
		if err != nil {
			return err
		}
		row, err = rt.IntentRunner().ExecuteNowByID(ctx, row.ID)
		return err
	}))
	return row
}

func TestNMIEngineRenewalRecovery(t *testing.T) {
	t.Run("OR-J14-S08/gateway-refusals-settle-through-dunning", func(t *testing.T) {
		for _, code := range []int{300, 461} {
			t.Run(fmt.Sprint(code), func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				p.core.SetDecline("4242", fmt.Sprint(code))
				calls := 0
				p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
					calls++
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(fmt.Sprintf("response=3&response_code=%d&responsetext=Invalid+Customer+Vault+Id", code)))}, nil
				})
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusFailedTerminal, row.Status)
				require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
				refusal, found, err := intents.LoadRecurringDecline(row)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, code, refusal.ResponseCode)
				require.Empty(t, refusal.Reference)
				require.Empty(t, refusal.Issuer.IssuerCode)
				dunningState := "retrying"
				if code == 461 {
					dunningState = "awaiting_method"
				}
				current := subscriptionSubState(t, a, sub.ID, "past_due", dunningState)
				require.NotNil(t, current.Dunning)
				if code != 461 {
					require.NotNil(t, current.Dunning.NextRetryAt)
				}
				require.Empty(t, incidentsOf(t, a.alpha, incidents.OperationUnsettled, incidents.OperationSubmission, ""))
				require.Equal(t, 1, calls)
				p.money(t, 1, 1000)
			})
		}
	})
	t.Run("OR-J14-S71/merchant-side-refusals-skip-dunning", func(t *testing.T) {
		for _, code := range []int{410, 411, 440, 441, 460} {
			t.Run(fmt.Sprint(code), func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				p.core.SetDecline("4242", fmt.Sprint(code))
				p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(fmt.Sprintf("response=3&response_code=%d&responsetext=Merchant+request+refused", code)))}, nil
				})
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusFailedTerminal, row.Status)
				require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
				refusal, found, err := intents.LoadRecurringDecline(row)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, code, refusal.ResponseCode)
				current := subscriptionState(t, a, sub.ID, "active")
				require.Nil(t, current.Dunning)
				sameInstant(t, *sub.CurrentPeriodEndsAt, *current.CurrentPeriodEndsAt)
				require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
				require.False(t, factEmitted(t, a.alpha, "payment_method_failed", sub.CustomerID))
				p.money(t, 1, 1000)

				// Include the refusal in the rules' half-open window.
				a.clock.Advance(time.Second)
				fleet := quietFleet(t, a.world)
				runRegistered(t, fleet, "openrails.signal_rules", 1)
				rule, severity := "renewals_refused:", "high"
				if code == 410 || code == 411 {
					rule, severity = "credentials_refused:", "critical"
				}
				failing := incidentsOf(t, a.alpha, incidents.PaymentsFailing, "", "")
				require.Len(t, failing, 1, "one rule holds for the refusal")
				require.True(t, strings.HasPrefix(failing[0].Subject, rule), failing[0].Subject)
				require.Equal(t, severity, failing[0].Severity)
				require.EqualValues(t, 1, failing[0].Evidence["count"])
				require.Equal(t, map[string]any{fmt.Sprint(code): float64(1)}, failing[0].Evidence["codes"], "the code says what to fix")
				require.EqualValues(t, 26*60, failing[0].Evidence["window_minutes"])
				a.clock.Advance(25 * time.Hour)
				runRegistered(t, fleet, "openrails.signal_rules", 1)
				failing = incidentsOf(t, a.alpha, incidents.PaymentsFailing, rule, "")
				require.Len(t, failing, 1, "the refusal stays open through the longest wait between sends")
				require.Equal(t, severity, failing[0].Severity)
				require.Contains(t, *failing[0].Action, "in the last 26 hours")
				require.Contains(t, *failing[0].Action, fmt.Sprint(code)+" ")
				require.NoError(t, fleet.StopAndCancel(t.Context()))

				require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
				current = subscriptionState(t, a, sub.ID, "active")
				require.Nil(t, current.Dunning)
				require.False(t, factEmitted(t, a.alpha, "payment_method_failed", sub.CustomerID))
				if code != 411 && code != 440 {
					return
				}
				accepted, err := subscriptions.DecodeSubscriptionCollectionPayload(row)
				require.NoError(t, err)
				p.core.SetDecline("4242", "")
				p.core.ClearIntercepts()
				rt := internalengine.Graph(a.engine).Runtime
				require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
					var err error
					row, err = rt.Collector.AdmitDueSubscriptionCollection(ctx, sub.ID.UUID(), a.clock.Now())
					if err != nil {
						return err
					}
					row, err = rt.IntentRunner().ExecuteNowByID(ctx, row.ID)
					return err
				}))
				require.Equal(t, intents.StatusSucceeded, row.Status)
				next, err := subscriptions.DecodeSubscriptionCollectionPayload(row)
				require.NoError(t, err)
				require.Equal(t, 1, next.Attempt)
				require.Equal(t, accepted.OrderReference, next.OrderReference)
				current = subscriptionState(t, a, sub.ID, "active")
				sameInstant(t, *sub.CurrentPeriodEndsAt, *current.CurrentPeriodStartsAt)
				require.True(t, current.CurrentPeriodEndsAt.After(*sub.CurrentPeriodEndsAt))
				require.Nil(t, current.Dunning)
				p.money(t, 2, 2000)
			})
		}
		t.Run("past-due-retry-410", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t)
			p.core.SetDecline("4242", "202")
			row := executeEngineRenewal(t, a, sub)
			require.Equal(t, intents.StatusFailedTerminal, row.Status)
			current := subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, current.Dunning)
			require.Equal(t, 1, current.Dunning.Attempts)
			require.NotNil(t, current.Dunning.LastFailureReason)
			reason := *current.Dunning.LastFailureReason
			require.True(t, factEmitted(t, a.alpha, "payment_method_failed", sub.CustomerID))
			notices := troubleNotices(t, a.world, []billing.CustomerID{sub.CustomerID})
			p.core.SetDecline("4242", "")
			p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("response=3&response_code=410&responsetext=Invalid+merchant+configuration"))}, nil
			})
			require.NotNil(t, current.Dunning.NextRetryAt)
			a.clock.advanceTo(*current.Dunning.NextRetryAt)
			rt := internalengine.Graph(a.engine).Runtime
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
				var err error
				row, err = rt.Collector.AdmitDueSubscriptionCollection(ctx, sub.ID.UUID(), a.clock.Now())
				if err != nil {
					return err
				}
				row, err = rt.IntentRunner().ExecuteNowByID(ctx, row.ID)
				return err
			}))
			require.Equal(t, intents.StatusFailedTerminal, row.Status)
			require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
			refusal, found, err := intents.LoadRecurringDecline(row)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, 410, refusal.ResponseCode)
			attempts, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID, Kind: []string{"dunning_retry"}})
			require.NoError(t, err)
			require.Len(t, attempts.Items, 1)
			require.Equal(t, "410", attempts.Items[0].ResponseCode)
			current = subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, current.Dunning)
			require.Equal(t, 1, current.Dunning.Attempts)
			require.NotNil(t, current.Dunning.LastFailureReason)
			require.Equal(t, reason, *current.Dunning.LastFailureReason)
			require.Equal(t, notices, troubleNotices(t, a.world, []billing.CustomerID{sub.CustomerID}))
		})
		t.Run("customer-retry-440", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t)
			p.core.SetDecline("4242", "202")
			row := executeEngineRenewal(t, a, sub)
			require.Equal(t, intents.StatusFailedTerminal, row.Status)
			current := subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, current.Dunning)
			require.Equal(t, 1, current.Dunning.Attempts)
			invoice := myRenewalInvoice(t, a, sub.ID)
			p.core.SetDecline("4242", "")
			p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("response=3&response_code=440&responsetext=Invalid+transaction+information"))}, nil
			})
			payMyRenewal(t, a, invoice, chargedCard(t, a, sub), "customer-retry-440")
			attempts, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID, Kind: []string{"customer_retry"}})
			require.NoError(t, err)
			require.Len(t, attempts.Items, 1)
			require.Equal(t, "customer_retry", attempts.Items[0].Kind)
			require.Equal(t, "440", attempts.Items[0].ResponseCode)
			current = subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, current.Dunning)
			require.Equal(t, 1, current.Dunning.Attempts)

			a.clock.Advance(time.Second)
			fleet := quietFleet(t, a.world)
			runRegistered(t, fleet, "openrails.signal_rules", 1)
			failing := incidentsOf(t, a.alpha, incidents.PaymentsFailing, "renewals_refused:", "")
			require.Len(t, failing, 1)
			require.Equal(t, "high", failing[0].Severity)
			require.EqualValues(t, 1, failing[0].Evidence["count"])
			require.Equal(t, map[string]any{"440": float64(1)}, failing[0].Evidence["codes"])
		})
		t.Run("lost-answer-440", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t)
			p.core.SetDecline("4242", "440")
			p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
				response := serve()
				require.NoError(t, response.Body.Close())
				return nil, fmt.Errorf("lost refusal response")
			})
			row := executeEngineRenewal(t, a, sub)
			require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
			a.clock.Advance(intents.LostSubmissionSettle)
			rt := internalengine.Graph(a.engine).Runtime
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
				var err error
				row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
				return err
			}))
			require.Equal(t, intents.StatusFailedTerminal, row.Status)
			require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
			refusal, found, err := intents.LoadRecurringDecline(row)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, 440, refusal.ResponseCode)
			current := subscriptionState(t, a, sub.ID, "active")
			require.Nil(t, current.Dunning)
			require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
			require.False(t, factEmitted(t, a.alpha, "payment_method_failed", sub.CustomerID))
			p.money(t, 1, 1000)
		})
		t.Run("gateway-visible-refusal-retries-through-the-billing-pass-after-its-backoff", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t)
			p.core.SetDecline("4242", "410")
			p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
				response := serve()
				require.NoError(t, response.Body.Close())
				response.Body = io.NopCloser(strings.NewReader("response=3&response_code=410&transactionid=" + p.core.LastDecline().TransactionID + "&responsetext=Merchant+request+refused"))
				return response, nil
			})
			row := executeEngineRenewal(t, a, sub)
			require.Equal(t, intents.StatusFailedTerminal, row.Status)
			require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
			accepted, err := subscriptions.DecodeSubscriptionCollectionPayload(row)
			require.NoError(t, err)
			p.core.SetDecline("4242", "")
			p.core.ClearIntercepts()
			a.clock.Advance(time.Hour)
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			require.Equal(t, 1, subscriptionCollections(t, a, sub.ID), "the next pass waits for the backoff")
			a.clock.Advance(time.Hour)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			eventually(t, func() bool {
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && current.Status == "active" && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(*sub.CurrentPeriodEndsAt) && current.CurrentPeriodEndsAt != nil && current.CurrentPeriodEndsAt.After(*sub.CurrentPeriodEndsAt)
			}, 20*time.Second, 20*time.Millisecond)
			var payload []byte
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT payload FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE subscription_id=$1 AND intent_type='subscription_collection' AND id<>$2", sub.ID.UUID(), row.ID).Scan(&payload))
			var next subscriptions.SubscriptionCollectionPayload
			require.NoError(t, json.Unmarshal(payload, &next))
			require.Equal(t, 1, next.Attempt)
			require.Equal(t, accepted.OrderReference, next.OrderReference)
			require.Len(t, p.core.Attempts(), 3)
			p.money(t, 2, 2000)
		})
		t.Run("suspend-a-proven-nonexecution-after-a-refusal-restores-the-allowance", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t, func(w *world) {
				suspendHeld(w)
				m := cfgMerchant(w.cfg, "alpha")
				m.MerchantSettings.DunningPolicy.AccessDuringDunning = billing.DunningAccessSuspend
				setCfgMerchant(&w.cfg, "alpha", m)
			})
			p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("response=3&response_code=411&responsetext=Merchant+account+is+inactive"))}, nil
			})
			row := executeEngineRenewal(t, a, sub)
			require.Equal(t, intents.StatusFailedTerminal, row.Status)
			require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
			p.core.ClearIntercepts()
			p.core.LoseSales(1)
			a.clock.Advance(intents.MerchantRefusalBackoff.Base)
			rt := internalengine.Graph(a.engine).Runtime
			ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
			require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
				var err error
				row, err = rt.Collector.AdmitDueSubscriptionCollection(ctx, sub.ID.UUID(), a.clock.Now())
				if err != nil {
					return err
				}
				row, err = rt.IntentRunner().ExecuteNowByID(ctx, row.ID)
				return err
			}))
			require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
			payload, err := subscriptions.DecodeSubscriptionCollectionPayload(row)
			require.NoError(t, err)
			require.Equal(t, 1, payload.Attempt)
			sameInstant(t, *sub.CurrentPeriodEndsAt, payload.PreviousPeriodEnd)
			a.clock.Advance(intents.LostSubmissionSettle)
			require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
				var err error
				row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
				return err
			}))
			require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
			require.NotEmpty(t, intents.EvidenceString(row, "unresolved_renewal_grace_at"))
			setControl(t, a.world, "writes", "limited", a.alpha.MerchantID())
			require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
				var err error
				row, err = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Confirmed empty order"})
				return err
			}))
			require.Equal(t, intents.StatusFailedTerminal, row.Status)
			require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
			require.Equal(t, "not_executed", intents.EvidenceString(row, "not_executed_code"))
			a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(25*time.Hour + time.Second))
			require.False(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"), "proven nonexecution restores the held-renewal allowance")
			current := subscriptionState(t, a, sub.ID, "active")
			require.Nil(t, current.Dunning)
			p.money(t, 1, 1000)
		})
	})
	t.Run("OR-J14-S72/suspend-ends-access-at-the-allowance-after-a-merchant-refusal", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t, suspendHeld)
		var sends atomic.Int32 // the pass's sends run on a worker
		p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			sends.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("response=3&response_code=410&responsetext=Invalid+merchant+configuration"))}, nil
		})
		due := *sub.CurrentPeriodEndsAt
		allowance, err := subscriptions.EngineRenewalGrace(7 * 24 * time.Hour)
		require.NoError(t, err)
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		refusal, found, err := intents.LoadRecurringDecline(row)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, 410, refusal.ResponseCode)
		require.EqualValues(t, 1, sends.Load())

		fleet := quietFleet(t, a.world)
		a.clock.advanceTo(due.Add(time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		require.Equal(t, 1, subscriptionCollections(t, a, sub.ID), "the next pass sends nothing")
		require.EqualValues(t, 1, sends.Load())
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"), "access holds through the allowance")

		// After its backoff the renewal is sent again, and refused again.
		a.clock.advanceTo(due.Add(intents.MerchantRefusalBackoff.Base + time.Second))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			var settled int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE subscription_id=$1 AND intent_type='subscription_collection' AND status=$2", sub.ID.UUID(), intents.StatusFailedTerminal).Scan(&settled))
			return settled == 2
		}, 20*time.Second, 20*time.Millisecond)
		require.EqualValues(t, 2, sends.Load())

		a.clock.advanceTo(due.Add(allowance - time.Minute))
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
		a.clock.advanceTo(due.Add(allowance + time.Second))
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"), "suspend ends a held renewal's access at its allowance")
		current := subscriptionState(t, a, sub.ID, "active")
		require.Nil(t, current.Dunning)
		require.False(t, factEmitted(t, a.alpha, "payment_method_failed", sub.CustomerID))
		require.Zero(t, troubleNotices(t, a.world, []billing.CustomerID{sub.CustomerID}))
		p.money(t, 1, 1000)
	})
	t.Run("OR-J14-S17/a-vanished-vault-raises-one-incident-and-keeps-retrying", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", sub.CustomerID, billing.PaymentMethodListParams{})
		require.NoError(t, err)
		require.Len(t, methods.Items, 1)
		method := methods.Items[0]
		attempts := len(p.core.Attempts())
		p.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/customers/")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"type":"notFound","error_code":"E_NOT_FOUND","message":"not found"}`))}, nil
		})
		row := executeEngineRenewal(t, a, sub)
		rt := internalengine.Graph(a.engine).Runtime
		methodTable := pgx.Identifier{a.schema, "payment_methods"}.Sanitize()
		var incidentID billing.IncidentID
		for run := 0; run < 3; run++ {
			if run > 0 {
				a.clock.Advance(intents.ParkRetryInterval + time.Second)
				require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
					row, err = rt.IntentRunner().ExecuteNowByID(ctx, row.ID)
					return err
				}))
			}
			require.Equal(t, intents.StatusPending, row.Status)
			require.Len(t, p.core.Attempts(), attempts)
			var cardStatus string
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+methodTable+" WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), method.ID.UUID()).Scan(&cardStatus))
			require.Equal(t, "active", cardStatus)
			subscriptionState(t, a, sub.ID, "active")
			missing := incidentsOf(t, a.alpha, incidents.CardMissing, checkout.RenewalVaultMissing, "")
			require.Len(t, missing, 1)
			incident := missing[0]
			if run == 0 {
				incidentID = incident.ID
			}
			require.Equal(t, incidentID, incident.ID)
			require.Equal(t, billing.IncidentOpen, incident.Status)
			require.True(t, incident.NeedsPerson)
			require.Equal(t, "high", incident.Severity)
			require.Equal(t, row.ID.String(), incident.ItemKey)
			require.NotNil(t, incident.PSPID, "the incident groups under the PSP whose key reads the card missing")
			require.Equal(t, sub.PSPID, *incident.PSPID)
			require.Equal(t, map[string]any{"operation_id": row.ID.String(), "subscription_id": sub.ID.UUID().String(), "payment_method_id": method.ID.UUID().String(), "psp_id": sub.PSPID.UUID().String()}, incident.Evidence, "the incident carries ids only")
		}
		p.core.ClearIntercepts()
		a.clock.Advance(intents.ParkRetryInterval + time.Second)
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			row, err = rt.IntentRunner().ExecuteNowByID(ctx, row.ID)
			return err
		}))
		require.Equal(t, intents.StatusSucceeded, row.Status)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.CardMissing, checkout.RenewalVaultMissing, ""))
		resolved := incidentsOf(t, a.alpha, incidents.CardMissing, checkout.RenewalVaultMissing, billing.IncidentResolved)
		require.Len(t, resolved, 1)
		require.Equal(t, incidentID, resolved[0].ID)
	})
	t.Run("OR-J14-S18/an-unconfirmed-vault-read-raises-no-incident", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"bare-404", http.StatusNotFound, `{"message":"no route"}`},
			{"unavailable", http.StatusServiceUnavailable, `{"message":"unavailable"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), a.alpha, "ListPaymentMethods", sub.CustomerID, billing.PaymentMethodListParams{})
				require.NoError(t, err)
				require.Len(t, methods.Items, 1)
				p.core.Intercept(func(r *http.Request) bool {
					return r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/customers/")
				}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
					return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				})
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusPending, row.Status)
				var cardStatus string
				methodTable := pgx.Identifier{a.schema, "payment_methods"}.Sanitize()
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+methodTable+" WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), methods.Items[0].ID.UUID()).Scan(&cardStatus))
				require.Equal(t, "active", cardStatus)
				var raised int
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "incidents"}.Sanitize()+" WHERE merchant_id=$1 AND type=$2 AND subject=$3", a.alpha.MerchantID().UUID(), incidents.CardMissing, checkout.RenewalVaultMissing).Scan(&raised))
				require.Zero(t, raised)
			})
		}
	})
}

// An NMI renewal OpenRails cannot confirm stays unknown until an operator
// resolves it.
func TestNMIEngineRenewalResolution(t *testing.T) {
	t.Run("OR-J14-S09/duplicate-and-ambiguous-renewals-stay-unknown", func(t *testing.T) {
		for _, code := range []string{"duplicate", "duplicate-report", "duplicate-older-report", "duplicate-lost-report", "420", "421", "430", "transport"} {
			t.Run(code, func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				if code == "duplicate" {
					p.core.RefuseDuplicates(1)
				} else if strings.HasPrefix(code, "duplicate-") {
					p.core.SetDecline("4242", "300")
					p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
						response := serve()
						require.NoError(t, response.Body.Close())
						if code == "duplicate-lost-report" {
							return nil, fmt.Errorf("lost duplicate response")
						}
						response.Body = io.NopCloser(strings.NewReader("response=3&response_code=300&responsetext=Duplicate+transaction+REFID:3187654321"))
						return response, nil
					})
					p.core.Intercept(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/query.php") }, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
						response := serve()
						body, err := io.ReadAll(response.Body)
						require.NoError(t, err)
						require.NoError(t, response.Body.Close())
						report := strings.ReplaceAll(string(body), "<response_text>DECLINE</response_text>", "<response_text>Duplicate transaction REFID:3187654321</response_text>")
						if code == "duplicate-older-report" {
							report = strings.ReplaceAll(report, "<order_description>", "<order_description>older-")
						}
						response.Body = io.NopCloser(strings.NewReader(report))
						return response, nil
					})
				} else if code == "transport" {
					p.core.LoseSales(1)
				} else {
					p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("response=3&response_code=" + code))}, nil
					})
				}
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				if strings.HasPrefix(code, "duplicate-") {
					_, marked := intents.DuplicateRefusedAt(row)
					require.Equal(t, code != "duplicate-lost-report", marked)
				}
				rt := internalengine.Graph(a.engine).Runtime
				a.clock.Advance(25 * time.Hour)
				require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
					if strings.HasPrefix(code, "duplicate-") {
						attempts, err := intents.ReadNMIOrderAttempts(ctx, row, rt.Rails)
						require.NoError(t, err)
						require.Zero(t, attempts.Transactions, "a duplicate refusal did not process a charge")
						require.False(t, attempts.Declined)
					}
					var err error
					row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
					return err
				}))
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				require.NoError(t, err)
				require.Nil(t, current.Dunning)
				p.money(t, 1, 1000)
				require.LessOrEqual(t, len(p.core.Attempts()), 2, "enrollment and at most one renewal")
				if strings.HasPrefix(code, "duplicate-") {
					require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
						var err error
						row, err = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Confirmed only duplicate refusals under the order"})
						return err
					}))
					require.Equal(t, intents.StatusFailedTerminal, row.Status)
					require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
					require.Contains(t, string(row.ResultEvidence), `"operator_resolution"`)
					p.money(t, 1, 1000)
				}
			})
		}
	})
	t.Run("OR-J14-S207/nmi-processor-errors-reach-the-incident-and-keep-the-renewal-held", func(t *testing.T) {
		for _, code := range []int{400, 420} {
			t.Run(fmt.Sprint(code), func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				p.core.SetDecline("4242", fmt.Sprint(code))
				p.core.Intercept(nmiSaleRequest, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
					response := serve()
					require.NoError(t, response.Body.Close())
					response.Body = io.NopCloser(strings.NewReader(fmt.Sprintf("response=3&response_code=%d&responsetext=private+processor+text", code)))
					return response, nil
				})
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				require.Len(t, p.core.Attempts(), 2, "enrollment and one renewal")

				rt := internalengine.Graph(a.engine).Runtime
				a.clock.Advance(6 * time.Minute)
				require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
					runner := rt.IntentRunner()
					var err error
					row, err = runner.VerifyByID(ctx, row.ID)
					if err != nil {
						return err
					}
					_, err = runner.Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Only a failed sale is visible"})
					require.ErrorIs(t, err, intents.ErrResolutionRejected)
					return nil
				}))
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				unsettled := incidentsOf(t, a.alpha, incidents.OperationUnsettled, incidents.OperationSubmission, "")
				require.Len(t, unsettled, 1)
				require.Equal(t, float64(code), unsettled[0].Evidence["nmi_submission_response_code"])
				require.Equal(t, float64(code), unsettled[0].Evidence["nmi_order_response_code"])
				items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", unsettled[0].ID, billing.IncidentItemListParams{})
				require.NoError(t, err)
				require.Len(t, items.Items, 1)
				require.Equal(t, row.ID.String(), items.Items[0].Key)
				require.Equal(t, float64(code), items.Items[0].Body["nmi_submission_response_code"])
				require.Equal(t, float64(code), items.Items[0].Body["nmi_order_response_code"])
				require.NotContains(t, string(row.ResultEvidence), "private processor text")
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				require.NoError(t, err)
				require.Nil(t, current.Dunning)
				require.Len(t, p.core.Attempts(), 2, "verification and resolution send nothing")
				p.money(t, 1, 1000)
			})
		}
	})
	t.Run("OR-J14-S10/operator-qualifies-the-exact-renewal-receipt", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		p.core.HideSales(1)
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		rt := internalengine.Graph(a.engine).Runtime
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		a.clock.Advance(6 * time.Minute)
		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
			var err error
			row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
			return err
		}))
		unsettled := incidentsOf(t, a.alpha, incidents.OperationUnsettled, incidents.OperationSubmission, "")
		require.Len(t, unsettled, 1)
		require.Contains(t, *unsettled[0].Action, "openrails intents resolve --intent "+row.ID.String())
		candidate, found, err := intents.LoadCollectionCandidate(row)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, p.core.LastSale().TransactionID, candidate.TransactionID)
		before := row.ResultEvidence
		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
			_, err := rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Order search is empty"})
			require.ErrorIs(t, err, intents.ErrResolutionRejected)
			require.ErrorContains(t, err, "--receipt")
			for _, reference := range []string{"unknown-transaction", p.core.Sales()[0].TransactionID} {
				_, err := rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{ProviderReference: reference, Actor: "operator", Reason: "Checked receipt"})
				require.ErrorIs(t, err, intents.ErrResolutionRejected)
			}
			_, err = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{Step: "charge", ProviderReference: p.core.LastSale().TransactionID, Actor: "operator", Reason: "Checked receipt"})
			require.ErrorIs(t, err, intents.ErrResolutionRejected)
			current, err := intents.NewStore(rt.DB).Get(ctx, row.ID)
			require.Equal(t, intents.StatusUnknownNeedsVerify, current.Status)
			require.JSONEq(t, string(before), string(current.ResultEvidence))
			return err
		}))
		p.core.Reveal()
		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
			_, err := rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Checked order"})
			require.ErrorIs(t, err, intents.ErrResolutionRejected)
			receipt, found, err := intents.ReadNMICollectionReceipt(ctx, row, rt.Rails, p.core.LastSale().TransactionID)
			require.NoError(t, err)
			require.True(t, found)
			_, err = intents.NewStore(rt.DB).RetainCollectedReceipt(ctx, row, receipt)
			require.NoError(t, err)
			_, err = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Checked order"})
			require.ErrorIs(t, err, intents.ErrResolutionRejected)
			row, err = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{ProviderReference: p.core.LastSale().TransactionID, Actor: "operator", Reason: "Checked receipt"})
			return err
		}))
		require.Equal(t, intents.StatusSucceeded, row.Status)
		require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		sameInstant(t, *sub.CurrentPeriodEndsAt, *current.CurrentPeriodStartsAt)
		require.Len(t, incidentsOf(t, a.alpha, incidents.OperationUnsettled, incidents.OperationSubmission, billing.IncidentResolved), 1)
		require.Contains(t, string(row.ResultEvidence), `"operator_resolution"`)
		p.money(t, 2, 2000)
	})
	t.Run("OR-J14-S11/operator-releases-empty-renewal-order-for-next-attempt", func(t *testing.T) {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprint(late), func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				p.core.LoseSales(1)
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				accepted, err := subscriptions.DecodeSubscriptionCollectionPayload(row)
				require.NoError(t, err)
				rt := internalengine.Graph(a.engine).Runtime
				ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
				resolution := intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Checked empty NMI order and attest release"}
				p.core.QueryUnavailable(true)
				require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
					_, err := rt.IntentRunner().Resolve(ctx, row.ID, resolution)
					require.ErrorIs(t, err, intents.ErrResolutionRejected)
					return nil
				}))
				p.core.QueryUnavailable(false)
				require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
					err := rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
						outcome := intents.TerminalWithEvidence("unproven", map[string]any{"not_executed": true, "not_executed_code": "not_executed", "declined": false})
						return intents.NewStore(rt.DB.NewWithPgxTx(tx)).CompleteSubscriptionCollection(ctx, row, outcome, a.clock.Now())
					})
					require.ErrorContains(t, err, "no qualified nonexecution proof")
					return nil
				}))
				require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
					var err error
					row, err = rt.IntentRunner().Resolve(ctx, row.ID, resolution)
					return err
				}))
				require.Equal(t, intents.StatusFailedTerminal, row.Status)
				require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
				unattested := row
				var terminal map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(row.ResultEvidence, &terminal))
				delete(terminal, "operator_resolution")
				unattested.ResultEvidence, err = json.Marshal(terminal)
				require.NoError(t, err)
				require.Error(t, intents.ValidateSubscriptionCollectionTerminal(unattested))
				var evidence struct {
					NotExecuted bool `json:"not_executed"`
					Operator    struct {
						Actor       string `json:"actor"`
						Reason      string `json:"reason"`
						NotExecuted bool   `json:"not_executed"`
					} `json:"operator_resolution"`
				}
				require.NoError(t, json.Unmarshal(row.ResultEvidence, &evidence))
				require.True(t, evidence.NotExecuted)
				require.True(t, evidence.Operator.NotExecuted)
				require.Equal(t, resolution.Actor, evidence.Operator.Actor)
				require.Equal(t, resolution.Reason, evidence.Operator.Reason)
				invoice, err := a.alpha.Invoices().Get(t.Context(), billing.InvoiceID(accepted.InvoiceID))
				require.NoError(t, err)
				require.Equal(t, billing.InvoiceOpen, invoice.Status)

				if late {
					p.core.AddSale(nmimock.Sale{Vault: accepted.Instrument.RailCustomerRef, OrderID: accepted.OrderReference, Amount: "10.00", At: a.clock.Now()})
					require.NoError(t, p.persist(t.Context()))
				}
				fleet := quietFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				eventually(t, func() bool {
					current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
					return err == nil && current.CurrentPeriodStartsAt.Equal(*sub.CurrentPeriodEndsAt)
				}, 20*time.Second, 20*time.Millisecond)
				var payload []byte
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT payload FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE subscription_id=$1 AND intent_type='subscription_collection' AND id<>$2", sub.ID.UUID(), row.ID).Scan(&payload))
				var next subscriptions.SubscriptionCollectionPayload
				require.NoError(t, json.Unmarshal(payload, &next))
				require.Equal(t, 1, next.Attempt)
				require.Equal(t, accepted.OrderReference, next.OrderReference)
				p.money(t, 2, 2000)
				attempts := 2
				if late {
					attempts = 1
				}
				require.Len(t, p.core.Attempts(), attempts, "a late charge must be recovered before another send")
				archive := archiveBytes(t, a.alpha)
				target, restored := archiveTarget(t, a.world)
				_, err = importArchive(t.Context(), restored, bytes.NewReader(archive))
				require.NoError(t, err)
				var restoredEvidence []byte
				require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT result_evidence FROM "+pgx.Identifier{target.schema, "actions"}.Sanitize()+" WHERE id=$1", row.ID).Scan(&restoredEvidence))
				require.JSONEq(t, string(row.ResultEvidence), string(restoredEvidence))
			})
		}
	})
	t.Run("OR-J14-S12/operator-retains-the-orders-definitive-decline", func(t *testing.T) {
		for _, code := range []int{202, 410} {
			t.Run(fmt.Sprint(code), func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				p.core.SetDecline("4242", fmt.Sprint(code))
				p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
					response := serve()
					response.StatusCode = http.StatusBadGateway
					p.core.QueryUnavailable(true)
					return response, nil
				})
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				p.core.QueryUnavailable(false)
				rt := internalengine.Graph(a.engine).Runtime
				require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
					p.core.EditSale(p.core.LastDecline().TransactionID, func(s *nmimock.Sale) { s.Condition = "pending" })
					_, err := rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Unsettled order"})
					require.ErrorIs(t, err, intents.ErrResolutionRejected)
					p.core.EditSale(p.core.LastDecline().TransactionID, func(s *nmimock.Sale) { s.Condition = "" })
					row, err = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Confirmed NMI decline"})
					return err
				}))
				require.Equal(t, intents.StatusFailedTerminal, row.Status)
				require.NoError(t, intents.ValidateSubscriptionCollectionTerminal(row))
				refusal, found, err := intents.LoadRecurringDecline(row)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, code, refusal.ResponseCode)
				require.Contains(t, string(row.ResultEvidence), `"operator_resolution"`)
				if code == 410 {
					current := subscriptionState(t, a, sub.ID, "active")
					require.Nil(t, current.Dunning)
					require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
					require.False(t, factEmitted(t, a.alpha, "payment_method_failed", sub.CustomerID))
				} else {
					current := subscriptionState(t, a, sub.ID, "past_due")
					require.NotNil(t, current.Dunning.NextRetryAt)
				}
				p.money(t, 1, 1000)
			})
		}
	})

	t.Run("OR-J14-S13/stripe-engine-renewals-reject-operator-resolution", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		p.unavailableEvidence(true)
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		before := row.ResultEvidence
		rt := internalengine.Graph(a.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			for _, resolution := range []intents.Resolution{
				{ProviderReference: "pi_unknown", Actor: "operator", Reason: "Checked receipt"},
				{NotExecuted: true, Actor: "operator", Reason: "Checked order"},
			} {
				_, err := rt.IntentRunner().Resolve(ctx, row.ID, resolution)
				require.ErrorIs(t, err, intents.ErrResolutionRejected)
			}
			current, err := intents.NewStore(rt.DB).Get(ctx, row.ID)
			require.Equal(t, intents.StatusUnknownNeedsVerify, current.Status)
			require.JSONEq(t, string(before), string(current.ResultEvidence))
			return err
		}))
		require.Len(t, p.effects(t), 1)
	})
}

func TestSubmittedRenewalGrace(t *testing.T) {
	t.Run("OR-J04-S96/keep-policy-verification-does-not-lock-the-membership", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		p.core.LoseSales(1)
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		a.clock.Advance(intents.LostSubmissionSettle)
		lock, err := a.pool.Begin(t.Context())
		require.NoError(t, err)
		defer lock.Rollback(context.Background())
		_, err = lock.Exec(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" WHERE id=$1 FOR UPDATE", sub.CustomerID.UUID())
		require.NoError(t, err)
		_, err = lock.Exec(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE id=$1 FOR UPDATE", sub.ID.UUID())
		require.NoError(t, err)
		rt := internalengine.Graph(a.engine).Runtime
		done := make(chan error, 1)
		go func() {
			done <- rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
				var err error
				row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
				return err
			})
		}()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.NoError(t, lock.Rollback(t.Context()))
			require.NoError(t, <-done)
			t.Fatal("keep-policy verification waited for customer or subscription locks")
		}
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		require.Empty(t, intents.EvidenceString(row, "unresolved_renewal_grace_at"))
		p.money(t, 1, 1000)
	})
	t.Run("OR-J04-S94/an-unanswered-dunning-retry-keeps-access-suspended", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t, func(w *world) {
			suspendHeld(w)
			m := cfgMerchant(w.cfg, "alpha")
			m.MerchantSettings.DunningPolicy.AccessDuringDunning = billing.DunningAccessSuspend
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		p.core.SetDecline("4242", "202")
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusFailedTerminal, row.Status)
		current := subscriptionState(t, a, sub.ID, "past_due")
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
		p.core.SetDecline("4242", "")
		p.core.LoseSales(1)
		a.clock.advanceTo(*current.Dunning.NextRetryAt)
		rt := internalengine.Graph(a.engine).Runtime
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
			var err error
			row, err = rt.Collector.AdmitDueSubscriptionCollection(ctx, sub.ID.UUID(), a.clock.Now())
			if err != nil {
				return err
			}
			row, err = rt.IntentRunner().ExecuteNowByID(ctx, row.ID)
			return err
		}))
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		a.clock.Advance(intents.LostSubmissionSettle)
		lock, err := a.pool.Begin(t.Context())
		require.NoError(t, err)
		defer lock.Rollback(context.Background())
		_, err = lock.Exec(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" WHERE id=$1 FOR UPDATE", sub.CustomerID.UUID())
		require.NoError(t, err)
		_, err = lock.Exec(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE id=$1 FOR UPDATE", sub.ID.UUID())
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() {
			done <- rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
				var err error
				row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
				return err
			})
		}()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.NoError(t, lock.Rollback(t.Context()))
			require.NoError(t, <-done)
			t.Fatal("past-due verification waited for customer or subscription locks")
		}
		require.NoError(t, lock.Rollback(t.Context()))
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		subscriptionState(t, a, sub.ID, "past_due")
		require.False(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
		p.money(t, 1, 1000)
	})
	t.Run("OR-J04-S95/an-unresolved-renewal-incident-survives-a-grace-write-failure", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t, suspendHeld)
		p.core.LoseSales(1)
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		_, err := a.pool.Exec(t.Context(), "CREATE FUNCTION "+pgx.Identifier{a.schema, "refuse_grace"}.Sanitize()+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.result_evidence ? 'unresolved_renewal_grace_at' THEN RAISE EXCEPTION 'critical grace write fault'; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_grace BEFORE UPDATE ON "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" FOR EACH ROW EXECUTE FUNCTION "+pgx.Identifier{a.schema, "refuse_grace"}.Sanitize()+"()")
		require.NoError(t, err)
		a.clock.Advance(intents.LostSubmissionSettle)
		rt := internalengine.Graph(a.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			var err error
			row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
			return err
		}))
		require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
		require.Empty(t, intents.EvidenceString(row, "unresolved_renewal_grace_at"))
		require.NotNil(t, row.LastFailureReason)
		require.Contains(t, *row.LastFailureReason, "critical grace write fault")
		unsettled := incidentsOf(t, a.alpha, incidents.OperationUnsettled, incidents.OperationSubmission, "")
		require.Len(t, unsettled, 1)
		require.Equal(t, row.ID.String(), unsettled[0].ItemKey)
		p.money(t, 1, 1000)
	})
	t.Run("OR-J04-S93/a-successful-renewal-keeps-its-access-write-count", func(t *testing.T) {
		a, _, sub := nmiEngineMembership(t, suspendHeld)
		persistedRows := func() int {
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE customer_id=$1", sub.CustomerID.UUID()).Scan(&n))
			return n
		}
		listGrants := func() []billing.EntitlementGrant {
			page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{sub.CustomerID}})
			require.NoError(t, err)
			return page.Items
		}
		beforePersisted := persistedRows()
		beforeSubWindows := 0
		for _, g := range listGrants() {
			if g.SourceType == billing.EntitlementGrantSourceSubscription {
				beforeSubWindows++
			}
		}
		row := executeEngineRenewal(t, a, sub)
		require.Equal(t, intents.StatusSucceeded, row.Status)
		require.Equal(t, beforePersisted, persistedRows(), "subscription renewal writes no derived product_access rows")
		current := subscriptionState(t, a, sub.ID, "active")
		afterGrants := listGrants()
		afterSubWindows, graceCount := 0, 0
		var graceStart time.Time
		var graceEnd *time.Time
		for _, g := range afterGrants {
			switch g.SourceType {
			case billing.EntitlementGrantSourceSubscription:
				afterSubWindows++
			case billing.EntitlementGrantSourceGrace:
				if g.RevokedAt == nil {
					graceCount++
					graceStart = g.StartsAt
					graceEnd = g.EndsAt
				}
			}
		}
		require.Equal(t, 1, afterSubWindows-beforeSubWindows, "only its new paid period; renewal grace updates in place with no extra submitted-renewal window")
		require.Equal(t, 1, graceCount, "one bounded grace window updated in place")
		sameInstant(t, *current.CurrentPeriodEndsAt, graceStart)
		require.NotNil(t, graceEnd, "bounded suspend-when-held grace")
	})
	t.Run("OR-J04-S90/a-sent-renewal-keeps-access-until-its-answer", func(t *testing.T) {
		for _, late := range []bool{false, true} {
			for _, answer := range []string{"paid", "declined-keep", "declined-suspend"} {
				declined := answer != "paid"
				suspendDunning := answer == "declined-suspend"
				t.Run(fmt.Sprintf("late=%t/%s", late, answer), func(t *testing.T) {
					a, p, sub := nmiEngineMembership(t, func(w *world) {
						suspendHeld(w)
						if suspendDunning {
							m := cfgMerchant(w.cfg, "alpha")
							m.MerchantSettings.DunningPolicy.AccessDuringDunning = billing.DunningAccessSuspend
							setCfgMerchant(&w.cfg, "alpha", m)
						}
					})
					rt := internalengine.Graph(a.engine).Runtime
					ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
					var row gen.BillingAction
					if late {
						p.core.QueryUnavailable(true)
						row = executeEngineRenewal(t, a, sub)
						require.Empty(t, intents.EvidenceString(row, "submitted_at"))
						a.clock.Advance(17 * time.Hour)
						require.False(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
						p.core.QueryUnavailable(false)
						require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
							var err error
							row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
							return err
						}))
						require.Equal(t, intents.StatusFailedRetryable, row.Status)
					}
					if declined {
						p.core.SetDecline("4242", "202")
					}
					p.core.Intercept(nmiSaleRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
						response := serve()
						response.StatusCode = http.StatusBadGateway
						p.core.QueryUnavailable(true)
						return response, nil
					})
					if late {
						require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
							var err error
							row, err = rt.IntentRunner().ExecuteNowByID(ctx, row.ID)
							return err
						}))
					} else {
						row = executeEngineRenewal(t, a, sub)
					}
					require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
					require.NotEmpty(t, intents.EvidenceString(row, "submitted_at"))
					// The first verification past the settle delay keeps access open.
					a.clock.Advance(intents.LostSubmissionSettle)
					require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
						var err error
						row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
						return err
					}))
					require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
					require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"), "an unanswered sent charge restores access")
					a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(18 * time.Hour))
					require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"), "a sent charge outlasts the suspend allowance")
					counts := func() int {
						var n int
						require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+" WHERE customer_id=$1", sub.CustomerID.UUID()).Scan(&n))
						return n
					}
					windows := counts()
					for range 2 {
						require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
							var err error
							row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
							return err
						}))
						require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
					}
					require.Equal(t, windows, counts(), "verification adds no access windows")
					p.core.QueryUnavailable(false)
					require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
						var err error
						row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
						return err
					}))
					if declined {
						require.Equal(t, intents.StatusFailedTerminal, row.Status)
						subscriptionState(t, a, sub.ID, "past_due")
					} else {
						require.Equal(t, intents.StatusSucceeded, row.Status)
						current := subscriptionState(t, a, sub.ID, "active")
						sameInstant(t, *sub.CurrentPeriodEndsAt, *current.CurrentPeriodStartsAt)
					}
					require.Equal(t, !suspendDunning, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"), "the answer applies payment or dunning access rules")
				})
			}
		}
	})
	t.Run("OR-J04-S91/releasing-a-sent-renewal-restores-the-suspend-allowance", func(t *testing.T) {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprint(late), func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t, suspendHeld)
				p.core.LoseSales(1)
				row := executeEngineRenewal(t, a, sub)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				if late {
					a.clock.Advance(18 * time.Hour)
				} else {
					a.clock.Advance(6 * time.Minute)
				}
				rt := internalengine.Graph(a.engine).Runtime
				ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
				require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
					var err error
					row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
					return err
				}))
				require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
				setControl(t, a.world, "writes", "limited", a.alpha.MerchantID())
				require.NoError(t, rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
					var err error
					row, err = rt.IntentRunner().Resolve(ctx, row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Confirmed empty order"})
					return err
				}))
				require.Equal(t, intents.StatusFailedTerminal, row.Status)
				require.Equal(t, !late, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
				a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(19 * time.Hour))
				require.False(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
				subscriptionState(t, a, sub.ID, "active")
			})
		}
	})
	t.Run("OR-J04-S92/an-unsent-renewal-still-suspends-at-its-allowance", func(t *testing.T) {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprint(held), func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t, suspendHeld)
				if held {
					setControl(t, a.world, "writes", "limited", a.alpha.MerchantID())
					a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
				} else {
					p.core.QueryUnavailable(true)
					row := executeEngineRenewal(t, a, sub)
					require.Empty(t, intents.EvidenceString(row, "submitted_at"))
				}
				a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(16*time.Hour + 47*time.Minute))
				require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
				a.clock.Advance(2 * time.Minute)
				require.False(t, entitled(t, a.alpha, sub.CustomerID, "nmi:engine"))
				p.money(t, 1, 1000)
			})
		}
	})
}
