//go:build integration

package critical_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/dashboard"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

// Each refusal is stored with what caused it: the customer, the issuer's
// discretion, suspected fraud, the merchant or gateway, or processing.
func TestDeclineCauses(t *testing.T) {
	t.Run("OR-J45-S01/each-refusal-is-stored-with-its-outcome-cause-and-advice", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			refuse  func(*providerLedger)
			outcome billing.AttemptOutcome
			cause   billing.DeclineCause
			advice  stripemock.Advice
		}{
			{"insufficient-funds-is-the-customers", func(p *providerLedger) { p.core.SetDecline("4242", "insufficient_funds") }, billing.AttemptDeclined, billing.DeclineCauseCustomer,
				stripemock.Advice{Code: "try_again_later", NetworkAdviceCode: "02", NetworkDeclineCode: "51"}},
			{"do-not-honor-is-the-issuers-discretion", func(p *providerLedger) { p.core.SetDecline("4242", "do_not_honor") }, billing.AttemptDeclined, billing.DeclineCauseIssuer, stripemock.Advice{}},
			{"a-stolen-card-is-fraud", func(p *providerLedger) { p.core.SetDecline("4242", "stolen_card") }, billing.AttemptDeclined, billing.DeclineCauseFraud, stripemock.Advice{}},
			{"a-radar-block-is-refused-by-the-merchant", func(p *providerLedger) { p.core.SetRadarBlock("4242", "rule") }, billing.AttemptRefused, billing.DeclineCauseMerchant, stripemock.Advice{}},
			{"a-processing-error-is-an-error", func(p *providerLedger) { p.core.SetDecline("4242", "processing_error") }, billing.AttemptError, billing.DeclineCauseProcessing, stripemock.Advice{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := purchasedMembership(t, 7*24)
				tc.refuse(p)
				p.core.SetAdvice("4242", tc.advice)
				a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				rebill := awaitAttempt(t, a, sub.ID, "rebill")
				require.Equal(t, tc.outcome, rebill.Outcome)
				require.Equal(t, tc.cause, rebill.DeclineCause)
				require.Equal(t, tc.advice.Code, rebill.AdviceCode)
				require.Equal(t, tc.advice.NetworkAdviceCode, rebill.NetworkAdviceCode)
				initial := awaitAttempt(t, a, sub.ID, "initial")
				require.Equal(t, billing.AttemptApproved, initial.Outcome)
				require.Empty(t, initial.DeclineCause, "an approval has no cause")
				// The list filters by outcome and cause.
				for _, filter := range []billing.PaymentAttemptListParams{
					{SubscriptionID: sub.ID, Outcome: []billing.AttemptOutcome{tc.outcome}},
					{SubscriptionID: sub.ID, DeclineCause: []billing.DeclineCause{tc.cause}},
				} {
					found, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", filter)
					require.NoError(t, err)
					require.Len(t, found.Items, 1)
					require.Equal(t, rebill.ID, found.Items[0].ID)
				}
			})
		}
	})
	t.Run("OR-J45-S10/the-system-errors-incident-counts-the-rails-own-errors-not-the-issuers", func(t *testing.T) {
		for _, tc := range []struct {
			name, code, issuer, owner string
			cycle, raised             bool
		}{
			// NMI's 200 behind which the issuer's own system failed (96).
			{"an-issuers-malfunction-is-not-ours", "200", "96", "none", false, false},
			{"a-processor-error-is", "400", "", "none", false, true},
			{"a-provider-owned-renewal-refusal-is-not-an-engine-error", "440", "", "provider", true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, _ := newNMIWorld(t)
				psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
				require.NoError(t, err)
				require.NotEmpty(t, psps.Items)
				merchant, customer := a.alpha.MerchantID().UUID(), uuid.New()
				_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" (id, merchant_id) VALUES ($1, $2)", customer, merchant)
				require.NoError(t, err)
				kind, entry := "initial", "new"
				var subscription *uuid.UUID
				var due *time.Time
				if tc.cycle {
					kind, entry = "dunning_retry", "saved"
					product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership"})
					require.NoError(t, err)
					subscription = ptr(uuid.New())
					_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+
						` (id, merchant_id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription, status, started_at)
						VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6)`,
						subscription, merchant, customer, product.ID.UUID(), psps.Items[0].ID.UUID(), a.clock.Now().Add(-24*time.Hour))
					require.NoError(t, err)
					due = ptr(a.clock.Now().Add(-10 * time.Minute))
				}
				attempt := func(outcome, cause, reason, action, code, issuer string) {
					t.Helper()
					_, err := a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "payment_attempts"}.Sanitize()+
						` (merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, outcome, decline_cause, reason, action, response_code, issuer_code, amount, currency, attempted_at, step, renewal_due_at, subscription_id)
						VALUES ($1, $2, $3, 'nmi', $11, $12, $13, 'openrails', 'response', $4, NULLIF($5, ''), NULLIF($6, ''), NULLIF($7, ''), NULLIF($8, ''), NULLIF($9, ''), 1000000, 'USD', $10, '', $14, $15)`,
						merchant, customer, psps.Items[0].ID.UUID(), outcome, cause, reason, action, code, issuer, a.clock.Now().Add(-10*time.Minute), kind, tc.owner, entry, due, subscription)
					require.NoError(t, err)
				}
				if tc.cycle {
					attempt("refused", "merchant", "invalid_request", "retry", tc.code, tc.issuer)
				} else {
					for range 19 {
						attempt("approved", "", "", "", "100", "00")
					}
					attempt("error", "processing", "processing_error", "retry", tc.code, tc.issuer)
				}
				fleet := quietFleet(t, a.world)
				runRegistered(t, fleet, "openrails.signal_rules", 1)
				found := incidentsOf(t, a.alpha, incidents.PaymentsFailing, "", "")
				if tc.raised {
					require.Len(t, found, 1, "one error in twenty attempts is past 2%")
					require.True(t, strings.HasPrefix(found[0].Subject, "system_errors:"), found[0].Subject)
					return
				}
				require.Empty(t, found, "this attempt must not raise a payments incident")
			})
		}
	})
	t.Run("OR-J45-S03/a-stripe-renewal-radar-blocked-is-the-merchants-refusal-not-the-issuers-fraud", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			block  func(*providerLedger)
			code   string
			reason billing.DeclineReason
			action string
		}{
			// Radar stops the charge before the network; its error still reads
			// as a fraudulent decline.
			{"radar-block-waits-for-a-new-card", func(p *providerLedger) { p.core.SetRadarBlock("4242", "highest_risk_level") }, "highest_risk_level", billing.DeclineBlockedByPSP, "fix_payment_method"},
			// A block reason no table knows is a block all the same.
			{"any-other-block-is-the-merchants", func(p *providerLedger) { p.core.SetRadarBlock("4242", "a_new_radar_reason") }, "blocked", billing.DeclineBlockedByPSP, "fix_payment_method"},
			{"issuer-fraud-is-the-issuers", func(p *providerLedger) { p.core.SetDecline("4242", "fraudulent") }, "fraudulent", billing.DeclineFraudulent, "non_recoverable"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := purchasedMembership(t, 7*24)
				tc.block(p)
				a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				rebill := awaitAttempt(t, a, sub.ID, "rebill")
				require.Equal(t, tc.reason, rebill.Reason)
				require.Equal(t, tc.action, rebill.Action)
				require.Equal(t, tc.code, rebill.ResponseCode)
				if tc.reason == billing.DeclineBlockedByPSP {
					waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
					require.NotNil(t, waiting.Dunning)
					require.True(t, waiting.Dunning.WaitingForNewCard, "a block never cancels the subscription")
				}
			})
		}
	})
	t.Run("OR-J45-S04/newly-mapped-codes-decline-with-their-cause", func(t *testing.T) {
		for _, tc := range []struct {
			code   string
			reason billing.DeclineReason
			action string
		}{
			{"do_not_try_again", billing.DeclineGeneric, "fix_payment_method"},
			{"new_account_information_available", billing.DeclineUpdateCardholderData, "fix_payment_method"},
			{"service_not_allowed", billing.DeclineTransactionNotAllowed, "fix_payment_method"},
			{"mobile_device_authentication_required", billing.DeclineAuthenticationRequired, "fix_payment_method"},
			{"invalid_amount", billing.DeclineInvalidRequest, "retry"},
			{"testmode_decline", billing.DeclineInvalidRequest, "retry"},
		} {
			t.Run("stripe-"+tc.code, func(t *testing.T) {
				a, p, sub := purchasedMembership(t, 7*24)
				p.core.SetDecline("4242", tc.code)
				a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				rebill := awaitAttempt(t, a, sub.ID, "rebill")
				require.Equal(t, tc.reason, rebill.Reason)
				require.Equal(t, tc.action, rebill.Action)
				if tc.action == "fix_payment_method" {
					subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
				} else {
					subscriptionState(t, a, sub.ID, "past_due")
				}
			})
		}
		t.Run("nmi-461-the-merchants-account-takes-no-such-brand", func(t *testing.T) {
			a, p, sub := nmiMembership(t)
			due := *sub.CurrentPeriodEndsAt
			sale := p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
			p.core.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Declined = "461" })
			a.clock.advanceTo(due.Add(time.Hour))
			fleet := quietFleet(t, a.world)
			convergeNMISubscription(t, a, fleet, sub)
			rebill := awaitAttempt(t, a, sub.ID, "rebill")
			require.Equal(t, billing.DeclineBrandNotAccepted, rebill.Reason)
			require.Equal(t, "fix_payment_method", rebill.Action)
			subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
		})
	})
	t.Run("OR-J45-S05/mastercard-retry-after-advice-delays-dunning-even-past-the-window", func(t *testing.T) {
		t.Run("mac-26-retries-two-days-after-the-decline", func(t *testing.T) {
			a, p, sub := purchasedMembership(t, 7*24)
			p.core.SetDecline("4242", "insufficient_funds")
			p.core.SetAdvice("4242", stripemock.Advice{NetworkAdviceCode: "26", NetworkDeclineCode: "51"})
			a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			rebill := awaitAttempt(t, a, sub.ID, "rebill")
			require.Equal(t, billing.DeclineInsufficientFunds, rebill.Reason)
			dunned := subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, dunned.Dunning)
			require.NotNil(t, dunned.Dunning.NextRetryAt)
			// The weekly schedule's first retry is a day out; the advice says
			// two. Smart timing may pick a later morning, never an earlier one.
			require.False(t, dunned.Dunning.NextRetryAt.Before(rebill.AttemptedAt.Add(48*time.Hour-time.Minute)), "the retry waits out the advised two days")
		})
		t.Run("mac-27-past-the-window-keeps-the-retry-and-recovers", func(t *testing.T) {
			a, p, sub := purchasedMembership(t, 7*24)
			p.core.SetDecline("4242", "insufficient_funds")
			p.core.SetAdvice("4242", stripemock.Advice{NetworkAdviceCode: "27", NetworkDeclineCode: "51"})
			a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
			fleet := startFleet(t, a.world)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			rebill := awaitAttempt(t, a, sub.ID, "rebill")
			require.Equal(t, "retry", rebill.Action)
			// Four days is past the weekly case's window (two days and a day's
			// slack): the retry runs at the advised time all the same.
			dunned := subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, dunned.Dunning)
			require.NotNil(t, dunned.Dunning.NextRetryAt)
			require.False(t, dunned.Dunning.NextRetryAt.Before(rebill.AttemptedAt.Add(96*time.Hour-time.Minute)), "the retry waits out the advised four days")
			require.False(t, dunned.Dunning.WaitingForNewCard, "the card is fine: nobody is asked for another")
			a.clock.advanceTo(rebill.AttemptedAt.Add(84 * time.Hour))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			subscriptionState(t, a, sub.ID, "past_due")
			require.Zero(t, noticeCount(t, a, "payment_method_update_required"))
			// The advised retry is paid.
			p.core.SetDecline("4242", "")
			a.clock.advanceTo(dunned.Dunning.NextRetryAt.Add(time.Minute))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			eventually(t, func() bool {
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && current.Status == billing.SubscriptionActive && current.CurrentPeriodEndsAt.After(*sub.CurrentPeriodEndsAt)
			}, 20*time.Second, 20*time.Millisecond, "the advised retry collects the renewal")
		})
	})
	t.Run("OR-J45-S12/an-issuer-that-keeps-deferring-ends-the-case-at-the-next-renewal", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 30*24)
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		renewal := due.Add(30 * 24 * time.Hour)
		p.core.SetDecline("4242", "insufficient_funds")
		p.core.SetAdvice("4242", stripemock.Advice{NetworkAdviceCode: "30", NetworkDeclineCode: "51"})
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		awaitAttempt(t, a, sub.ID, "rebill")
		// Each decline says retry in ten days: days 10 and 20 run, and the
		// retry day 30 would need is the next renewal's.
		for retries := 1; retries <= 2; retries++ {
			dunned := subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, dunned.Dunning)
			require.NotNil(t, dunned.Dunning.NextRetryAt)
			require.True(t, dunned.Dunning.NextRetryAt.Before(renewal))
			a.clock.advanceTo(dunned.Dunning.NextRetryAt.Add(time.Minute))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			eventually(t, func() bool {
				page, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID, Kind: []string{"dunning_retry"}})
				require.NoError(t, err)
				return len(page.Items) == retries
			}, 20*time.Second, 20*time.Millisecond)
		}
		awaitDeferredToRenewal(t, a, fleet, sub.ID, renewal, 2)
	})
	t.Run("OR-J45-S13/a-late-retry-without-advice-keeps-dunning", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 30*24)
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		renewal := due.Add(30 * 24 * time.Hour)
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		awaitAttempt(t, a, sub.ID, "rebill")
		dunned := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, dunned.Dunning)
		require.NotNil(t, dunned.Dunning.NextRetryAt)
		// Nothing ran for four weeks: the retry runs the day before the next
		// renewal and declines with no advice, so the policy's next retry
		// falls after the renewal. The case goes on with the attempts left.
		a.clock.advanceTo(renewal.Add(-24 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		retry := awaitAttempt(t, a, sub.ID, "dunning_retry")
		require.True(t, retry.AttemptedAt.Before(renewal))
		late := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, late.Dunning)
		require.NotNil(t, late.Dunning.NextRetryAt, "the policy's next retry stands")
		require.True(t, late.Dunning.NextRetryAt.After(renewal))
		require.NotNil(t, late.Dunning.RetriesLeft)
		require.Positive(t, *late.Dunning.RetriesLeft)
	})
	t.Run("OR-J45-S14/advice-past-a-weekly-renewal-keeps-the-case-past-due-until-then", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		renewal := due.Add(7 * 24 * time.Hour)
		p.core.SetDecline("4242", "insufficient_funds")
		// Ten days, past the weekly renewal: no retry may run before it.
		p.core.SetAdvice("4242", stripemock.Advice{NetworkAdviceCode: "30", NetworkDeclineCode: "51"})
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		awaitAttempt(t, a, sub.ID, "rebill")
		awaitDeferredToRenewal(t, a, fleet, sub.ID, renewal, 0)
	})
	t.Run("OR-J45-S15/a-new-card-is-not-held-to-the-old-cards-advice", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		renewal := due.Add(7 * 24 * time.Hour)
		p.core.SetDecline("4242", "insufficient_funds")
		p.core.SetAdvice("4242", stripemock.Advice{NetworkAdviceCode: "30", NetworkDeclineCode: "51"})
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		awaitAttempt(t, a, sub.ID, "rebill")
		deferred := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, deferred.Dunning)
		require.Nil(t, deferred.Dunning.NextRetryAt, "the old card's advice defers the case to the renewal")
		// A new card, declined plainly: the case goes on under its policy.
		method := saveMethod(t, a, p, a.aliceToken, "5556")
		status, raw := a.request(t, http.MethodPut, "/v1/me/subscriptions/"+sub.ID.String()+"/payment-method", a.aliceToken, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &method.ID})
		require.Equal(t, http.StatusOK, status, string(raw))
		p.core.SetDecline("5556", "insufficient_funds")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		retry := awaitAttempt(t, a, sub.ID, "dunning_retry")
		require.NotNil(t, retry.Card)
		require.Equal(t, "5556", *retry.Card.Last4)
		dunned := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, dunned.Dunning)
		require.NotNil(t, dunned.Dunning.NextRetryAt, "the new card's decline keeps dunning")
		require.True(t, dunned.Dunning.NextRetryAt.Before(renewal))
		// Its last retry declines too: the case ends as the card failed, not
		// as the issuer deferred.
		a.clock.advanceTo(dunned.Dunning.NextRetryAt.Add(time.Minute))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, a, sub.ID, "ended")
		reason := cancelReason(t, a.world, a.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.NotEmpty(t, reason, "the system's reason is on the cancel decision")
		require.NotEqual(t, "issuer_deferred", reason)
		require.True(t, a.clock.Now().Before(renewal))
	})
	t.Run("OR-J45-S06/new-card-data-and-cards-that-wont-recur-wait-for-a-new-card", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			advice stripemock.Advice
			reason billing.DeclineReason
		}{
			{"mastercard-01-new-account-information", stripemock.Advice{NetworkAdviceCode: "01"}, billing.DeclineUpdateCardholderData},
			{"stripe-confirm-card-data", stripemock.Advice{Code: "confirm_card_data"}, billing.DeclineUpdateCardholderData},
			{"mastercard-40-non-reloadable-prepaid", stripemock.Advice{NetworkAdviceCode: "40"}, billing.DeclineGeneric},
			{"mastercard-41-single-use-virtual-card", stripemock.Advice{NetworkAdviceCode: "41"}, billing.DeclineGeneric},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := purchasedMembership(t, 7*24)
				p.core.SetDecline("4242", "generic_decline")
				p.core.SetAdvice("4242", tc.advice)
				a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				rebill := awaitAttempt(t, a, sub.ID, "rebill")
				require.Equal(t, tc.reason, rebill.Reason)
				require.Equal(t, "fix_payment_method", rebill.Action)
				waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
				require.NotNil(t, waiting.Dunning)
				require.True(t, waiting.Dunning.WaitingForNewCard)
			})
		}
	})
	t.Run("OR-J45-S07/authorization-rates-the-decline-mix-and-their-cuts-read-the-stored-answers", func(t *testing.T) {
		ctx := t.Context()
		a, _, sub := nmiMembership(t)
		table := func(name string) string { return pgx.Identifier{a.schema, name}.Sanitize() }
		listed, err := invoke[*billing.ListPage[billing.PSP]](ctx, a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, listed.Items, 1)
		merchant, customer, psp := a.alpha.MerchantID().UUID(), sub.CustomerID.UUID(), listed.Items[0].ID.UUID()
		// The stored credential the rebills cite.
		mandate := uuid.New()
		_, err = a.pool.Exec(ctx, `INSERT INTO `+table("mandates")+` (id, merchant_id, customer_id, psp_id, rail, kind, status, end_reason, ended_at, accepted_at)
			VALUES ($1, $2, $3, $4, 'nmi', 'card_on_file', 'ended', 'replaced', now(), now())`, mandate, merchant, customer, psp)
		require.NoError(t, err)
		// Two days before the membership began, where nothing else happened.
		from := a.clock.Now().Add(-72 * time.Hour)
		window := &billing.MetricsRange{From: from.Format(time.RFC3339), To: from.Add(48 * time.Hour).Format(time.RFC3339)}
		at := from
		type answer struct{ outcome, cause, reason, brand, bin, token, issuer, cited string }
		var (
			visa       = answer{brand: "visa", bin: "411111", token: "psp_token"}
			mastercard = answer{brand: "mastercard", bin: "555555", token: "network_token"}
		)
		with := func(card answer, outcome, cause, reason, issuer, cited string) answer {
			card.outcome, card.cause, card.reason, card.issuer, card.cited = outcome, cause, reason, issuer, cited
			return card
		}
		record := func(kind string, due *time.Time, r answer) {
			t.Helper()
			at = at.Add(time.Minute)
			entry, action := "new", ""
			if due != nil {
				entry = "saved"
			}
			if r.outcome != "approved" {
				action = "retry"
			}
			var cites *uuid.UUID
			if r.cited != "" {
				cites = &mandate
			}
			sent := ""
			if r.cited == "sent" {
				sent = "storing-" + uuid.NewString()
			}
			_, err := a.pool.Exec(ctx, `INSERT INTO `+table("payment_attempts")+` (merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
				outcome, decline_cause, reason, action, card_brand, card_bin, token_type, issuer_code, renewal_due_at, subscription_id, mandate_id, sent_initial_transaction_id,
				amount, currency, attempted_at, step)
				VALUES ($1, $2, $3, 'nmi', $4, 'nmi_schedule', $5, 'openrails', 'response', $6, NULLIF($7, ''), NULLIF($8, ''), NULLIF($9, ''), $10, $11, $12, NULLIF($13, ''),
				$14, $15, $16, NULLIF($17, ''), 10000000, 'USD', $18, '')`,
				merchant, customer, psp, kind, entry, r.outcome, r.cause, r.reason, action, r.brand, r.bin, r.token, r.issuer, due, sub.ID.UUID(), cites, sent, at)
			require.NoError(t, err)
		}
		// A renewal is its attempts for one due; a missed one, its recorded
		// miss.
		cycle := func(missed bool) *time.Time {
			t.Helper()
			at = at.Add(time.Minute)
			due := at
			if missed {
				_, err := a.pool.Exec(ctx, `INSERT INTO `+table("subscription_changes")+` (merchant_id, subscription_id, kind, occurred_at, decision, from_current_period_ends_at)
					VALUES ($1, $2, 'renewal_missed', $3, 'provider_stalled', $3)`, merchant, sub.ID.UUID(), due)
				require.NoError(t, err)
			}
			return &due
		}
		// New-card sales: six approved, four declined by the customer, the
		// issuer or fraud, one refused by the gateway, one that errored.
		for range 4 {
			record("initial", nil, with(visa, "approved", "", "", "", ""))
		}
		for range 2 {
			record("initial", nil, with(mastercard, "approved", "", "", "", ""))
		}
		for range 2 {
			record("initial", nil, with(visa, "declined", "customer", "insufficient_funds", "51", ""))
		}
		record("initial", nil, with(visa, "declined", "issuer", "do_not_honor", "05", ""))
		record("initial", nil, with(visa, "declined", "fraud", "stolen_card", "43", ""))
		record("initial", nil, with(visa, "refused", "merchant", "blocked_by_psp", "", ""))
		record("initial", nil, with(visa, "error", "processing", "processing_error", "", ""))
		// Renewals: three approved at the first try, one declined then
		// recovered, one refused, one missed. Those that sent the storing
		// transaction's id cite it; the others cite the credential without it.
		record("rebill", cycle(false), with(visa, "approved", "", "", "", "sent"))
		record("rebill", cycle(false), with(visa, "approved", "", "", "", "sent"))
		record("rebill", cycle(false), with(mastercard, "approved", "", "", "", "missing"))
		recovered := cycle(false)
		record("rebill", recovered, with(visa, "declined", "issuer", "do_not_honor", "05", "sent"))
		record("dunning_retry", recovered, with(visa, "approved", "", "", "", "sent"))
		record("rebill", cycle(false), with(visa, "refused", "merchant", "blocked_by_psp", "", "missing"))
		cycle(true)

		query := func(measures []string, filters map[string][]string, by ...string) []map[string]any {
			t.Helper()
			return metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: measures, By: by, Filters: filters, Range: window})
		}
		rates := func(rows []map[string]any, dim, measure string) map[string]float64 {
			t.Helper()
			out := map[string]float64{}
			for _, row := range rows {
				if row[measure] != nil {
					out[fmt.Sprint(row[dim])] = fraction(t, row[measure])
				}
			}
			return out
		}
		near := func(want, got map[string]float64) {
			t.Helper()
			require.Len(t, got, len(want), "%v", got)
			for k, v := range want {
				require.InDelta(t, v, got[k], 1e-12, k)
			}
		}
		// Of the fifteen authorizations the issuer answered (refusals and
		// errors are not its answers), ten approved and three were declined
		// at its discretion: do not honor twice and a stolen card.
		require.Equal(t, map[string]int64{"approved": 10, "declined": 5, "refused": 2, "error": 1},
			split(t, query([]string{"attempts"}, nil, "outcome"), "outcome", "attempts"))
		all := only(t, query([]string{"authorization_rate", "issuer_discretion_decline_rate"}, nil))
		require.InDelta(t, 10.0/15, fraction(t, all["authorization_rate"]), 1e-12)
		require.InDelta(t, 3.0/15, fraction(t, all["issuer_discretion_decline_rate"]), 1e-12)
		byKind := query([]string{"authorization_rate", "issuer_discretion_decline_rate"}, nil, "kind")
		near(map[string]float64{"initial": 0.6, "rebill": 0.75, "dunning_retry": 1}, rates(byKind, "kind", "authorization_rate"))
		near(map[string]float64{"initial": 0.2, "rebill": 0.25, "dunning_retry": 0}, rates(byKind, "kind", "issuer_discretion_decline_rate"))
		// The decline mix, and Visa's category of each declined Visa card.
		declined := map[string][]string{"outcome": {"declined"}}
		require.Equal(t, map[string]int64{"customer": 2, "issuer": 2, "fraud": 1},
			split(t, query([]string{"attempts"}, declined, "decline_cause"), "decline_cause", "attempts"))
		require.Equal(t, map[string]int64{"1": 1, "2": 2, "4": 2},
			split(t, query([]string{"attempts"}, declined, "visa_category"), "visa_category", "attempts"))
		// The cuts: by card, BIN, token type and whether the stored
		// credential's transaction id was sent.
		byBrand := query([]string{"authorization_rate", "issuer_discretion_decline_rate"}, nil, "card_brand")
		near(map[string]float64{"visa": 7.0 / 12, "mastercard": 1}, rates(byBrand, "card_brand", "authorization_rate"))
		near(map[string]float64{"visa": 0.25, "mastercard": 0}, rates(byBrand, "card_brand", "issuer_discretion_decline_rate"))
		near(map[string]float64{"411111": 7.0 / 12, "555555": 1}, rates(query([]string{"authorization_rate"}, nil, "card_bin"), "card_bin", "authorization_rate"))
		near(map[string]float64{"psp_token": 7.0 / 12, "network_token": 1}, rates(query([]string{"authorization_rate"}, nil, "token_type"), "token_type", "authorization_rate"))
		require.Equal(t, map[string]int64{"none": 12, "sent": 4, "missing": 2},
			split(t, query([]string{"attempts"}, nil, "network_transaction_id"), "network_transaction_id", "attempts"))

		// First-try rebill approval: three of the five renewals attempted; the
		// missed one had no first attempt.
		require.Equal(t, map[string]int64{"approved": 3, "declined": 1, "refused": 1, "missed": 1},
			split(t, query([]string{"rebills"}, nil, "first_outcome"), "first_outcome", "rebills"))
		require.InDelta(t, 0.6, fraction(t, only(t, query([]string{"first_try_rebill_approval_rate"}, nil))["first_try_rebill_approval_rate"]), 1e-12)
		near(map[string]float64{"visa": 0.5, "mastercard": 1},
			rates(query([]string{"first_try_rebill_approval_rate"}, nil, "card_brand"), "card_brand", "first_try_rebill_approval_rate"))
		near(map[string]float64{"sent": 2.0 / 3, "missing": 0.5},
			rates(query([]string{"first_try_rebill_approval_rate"}, nil, "network_transaction_id"), "network_transaction_id", "first_try_rebill_approval_rate"))

		// The overview keeps only the headline payment health tiles; the
		// forensic cuts and monthly renewal series live on /payments/health and
		// remain queryable directly.
		widgets := dashboard.DefaultWidgets(ops.DashboardProfile{Subscriptions: true, CardPayments: true}, billing.AccountingAccrual)
		shown := map[string]ops.DashboardWidget{}
		for _, w := range widgets {
			shown[w.ID] = w
		}
		for id, measure := range map[string]string{"kpi-authorization-rate": "authorization_rate", "kpi-chargeback-ratio": "vamp_ratio"} {
			require.Equal(t, "kpi", shown[id].Viz, id)
			require.Equal(t, []string{measure}, shown[id].Query.Measures, id)
		}
		for _, moved := range []string{"kpi-first-try-rebill", "kpi-refund-rate", "rebills-by-outcome", "dunning-recovery", "failed-first-payments", "authorization-by-psp", "dispute-programs"} {
			require.NotContains(t, shown, moved, "moved off default overview to /payments/health")
		}
		// Non-card subscription merchants keep the charted first-try rebill tile.
		subOnly := map[string]ops.DashboardWidget{}
		for _, w := range dashboard.DefaultWidgets(ops.DashboardProfile{Subscriptions: true}, billing.AccountingAccrual) {
			subOnly[w.ID] = w
		}
		require.Equal(t, "kpi", subOnly["kpi-first-try-rebill"].Viz)
		require.Equal(t, []string{"first_try_rebill_approval_rate"}, subOnly["kpi-first-try-rebill"].Query.Measures)
		require.NotNil(t, subOnly["kpi-first-try-rebill"].Chart)
		require.Equal(t, []string{"first_try_rebill_approval_rate", "rebill_rate"}, subOnly["kpi-first-try-rebill"].Chart.Measures)
		require.NotContains(t, shown, "rebill-rate")
		require.NotContains(t, shown, "first-try-rebill")
		overviewAnswers(t, a.alpha, widgets, "")
		paid := false
		for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{
			Measures: []string{"first_try_rebill_approval_rate", "rebill_rate"}, By: []string{"time"}, Grain: "month", Range: &billing.MetricsRange{Last: "12m"},
		}) {
			paid = paid || row["first_try_rebill_approval_rate"] != nil && row["rebill_rate"] != nil
		}
		require.True(t, paid, "both rates answer by month")
		require.NotContains(t, shown, "declines-by-cause", "the decline mix is Payments > Health's alone")
		for _, dim := range []string{"psp", "card_brand", "card_bin", "token_type"} {
			rows := metricTable(t, a.alpha, billing.QueryMetricsParams{
				Measures: []string{"attempts", "authorization_rate", "issuer_discretion_decline_rate"},
				By:       []string{dim}, Range: &billing.MetricsRange{Last: "30d"},
				Order: []billing.MetricsOrder{{Measure: "attempts", Dir: "desc"}}, Limit: ptr(10),
			})
			require.NotEmpty(t, rows, dim)
		}
	})
}

// An NMI refusal's cause, from the issuer's code or the response text.
func TestNMIDeclineCauses(t *testing.T) {
	t.Run("OR-J45-S11/an-engine-nmi-renewal-reads-the-issuers-code", func(t *testing.T) {
		renew := func(t *testing.T, issuer string, fault func(*nmiJournal)) (*authorityWorld, *billing.Subscription, billing.PaymentAttempt) {
			t.Helper()
			return declinedNMIEngineRenewal(t, func(p *nmiJournal) {
				p.core.SetDecline("4242", "200")
				p.core.SetIssuerCode("4242", issuer)
				fault(p)
			})
		}
		t.Run("a-never-retry-code-behind-200-waits-for-a-new-card", func(t *testing.T) {
			a, sub, rebill := renew(t, "04", func(*nmiJournal) {})
			require.Equal(t, billing.DeclinePickupCard, rebill.Reason)
			require.Equal(t, "fix_payment_method", rebill.Action)
			require.Equal(t, "04", rebill.IssuerCode)
			waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
			require.NotNil(t, waiting.Dunning)
			require.True(t, waiting.Dunning.WaitingForNewCard)
		})
		t.Run("a-lost-answer-takes-the-issuers-code-from-the-invoice-read", func(t *testing.T) {
			_, _, rebill := renew(t, "51", func(p *nmiJournal) { p.core.DropSaleResponses(1) })
			require.Equal(t, billing.DeclineInsufficientFunds, rebill.Reason, "the invoice read carries the issuer's code")
			require.Equal(t, "51", rebill.IssuerCode)
			require.Equal(t, "retry", rebill.Action)
		})
		t.Run("a-failed-issuer-read-keeps-nmis-own-code", func(t *testing.T) {
			_, _, rebill := renew(t, "04", func(p *nmiJournal) { p.core.FailRequests(transactionLookup, http.StatusServiceUnavailable, 1_000_000) })
			require.Equal(t, billing.DeclineGeneric, rebill.Reason)
			require.Equal(t, "retry", rebill.Action)
			require.Empty(t, rebill.IssuerCode)
		})
	})
	t.Run("OR-J45-S02/an-nmi-catch-all-decline-is-classified-by-the-issuers-code", func(t *testing.T) {
		for _, tc := range []struct {
			name, issuer string
			reason       billing.DeclineReason
			action       string
			waits        bool
		}{
			// Visa category 1: the card is never charged again.
			{"pick-up-card-waits-for-a-new-card", "04", billing.DeclinePickupCard, "fix_payment_method", true},
			// A stop order behind NMI's catch-all waits; it never cancels.
			{"stop-invoice-waits-and-never-cancels", "R1", billing.DeclineStopRecurring, "fix_payment_method", true},
			{"insufficient-funds-is-retried", "51", billing.DeclineInsufficientFunds, "retry", false},
			{"suspected-fraud-is-retried", "59", billing.DeclineSuspectedFraud, "retry", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := nmiMembership(t)
				due := *sub.CurrentPeriodEndsAt
				sale := p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
				p.core.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Declined = "202" })
				// NMI's schedule moves to its next date whatever its charge's answer.
				p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
				a.clock.advanceTo(due.Add(time.Hour))
				fleet := quietFleet(t, a.world)
				convergeNMISubscription(t, a, fleet, sub)
				dunned := subscriptionState(t, a, sub.ID, "past_due")
				require.NotNil(t, dunned.Dunning)
				require.NotNil(t, dunned.Dunning.NextRetryAt)

				// OpenRails' retry: Direct Post answers NMI's catch-all 200, and
				// only the Query API names the issuer's code.
				p.core.SetDecline("4242", "200")
				p.core.SetIssuerCode("4242", tc.issuer)
				a.clock.advanceTo(dunned.Dunning.NextRetryAt.Add(time.Minute))
				runRegistered(t, fleet, "openrails.billing_pass", 1)
				retry := awaitAttempt(t, a, sub.ID, "dunning_retry")
				require.Equal(t, tc.reason, retry.Reason)
				require.Equal(t, tc.action, retry.Action)
				require.Equal(t, tc.issuer, retry.IssuerCode)
				require.Equal(t, "200", retry.ResponseCode, "NMI's own code is kept")
				if !tc.waits {
					retried := subscriptionState(t, a, sub.ID, "past_due")
					require.NotNil(t, retried.Dunning)
					require.NotNil(t, retried.Dunning.NextRetryAt, "the schedule goes on")
					return
				}
				waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
				require.NotNil(t, waiting.Dunning)
				require.True(t, waiting.Dunning.WaitingForNewCard)
				require.Nil(t, waiting.Dunning.NextRetryAt, "no retry is scheduled on the card")
			})
		}
	})
	t.Run("OR-J45-S16/an-nmi-renewal-declined-200-issuer-declined-mcc-is-not-retried-on-the-card", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		due := *sub.CurrentPeriodEndsAt
		sale := p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
		// NMI's catch-all; only the text says the issuer blocks this merchant's
		// category, and the Query API's issuer code is a plain do-not-honor.
		p.core.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Declined, s.DeclineText = "200", "Issuer Declined MCC" })
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		a.clock.advanceTo(due.Add(time.Hour))
		fleet := quietFleet(t, a.world)
		convergeNMISubscription(t, a, fleet, sub)
		rebill := awaitAttempt(t, a, sub.ID, "rebill")
		require.Equal(t, billing.DeclineTransactionNotAllowed, rebill.Reason)
		require.Equal(t, "fix_payment_method", rebill.Action)
		require.Equal(t, "200", rebill.ResponseCode, "NMI's own code is kept")
		require.Equal(t, "05", rebill.IssuerCode)
		waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
		require.NotNil(t, waiting.Dunning)
		require.True(t, waiting.Dunning.WaitingForNewCard)
		require.Nil(t, waiting.Dunning.NextRetryAt, "no retry is scheduled on the card")
		sales := len(p.charges())
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/retry-now", a.aliceToken, map[string]any{}, map[string]string{"Idempotency-Key": "same-card"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"payment_not_retryable"`)
		a.clock.Advance(2 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
		require.Len(t, p.charges(), sales, "neither dunning nor the customer charges the card")
	})
	t.Run("OR-J45-S17/an-nmi-catch-all-decline-is-classified-by-its-response-text", func(t *testing.T) {
		scheduleDecline := func(t *testing.T, text string) (*authorityWorld, *nmiJournal, *billing.Subscription, *river.Client[pgx.Tx], billing.PaymentAttempt) {
			t.Helper()
			a, p, sub := nmiMembership(t)
			due := *sub.CurrentPeriodEndsAt
			sale := p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
			p.core.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Declined, s.DeclineText = "200", text })
			p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
			a.clock.advanceTo(due.Add(time.Hour))
			fleet := quietFleet(t, a.world)
			convergeNMISubscription(t, a, fleet, sub)
			return a, p, sub, fleet, awaitAttempt(t, a, sub.ID, "rebill")
		}
		t.Run("a-lost-card-waits-for-its-reissue", func(t *testing.T) {
			a, _, sub, _, rebill := scheduleDecline(t, "Pick up card - L")
			require.Equal(t, billing.DeclineLostCard, rebill.Reason)
			require.Equal(t, "fix_payment_method", rebill.Action)
			waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
			require.NotNil(t, waiting.Dunning)
			require.Nil(t, waiting.Dunning.NextRetryAt)
		})
		t.Run("a-stolen-card-is-never-charged-again", func(t *testing.T) {
			a, p, sub, fleet, rebill := scheduleDecline(t, "Pick up card - S")
			require.Equal(t, billing.DeclineStolenCard, rebill.Reason)
			require.Equal(t, "non_recoverable", rebill.Action)
			require.Equal(t, billing.DeclineCauseFraud, rebill.DeclineCause)
			eventually(t, func() bool {
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && (current.Status == billing.SubscriptionEnded || subscriptionReadState(t, a.world, sub.ID) != "verified")
			}, 20*time.Second, 20*time.Millisecond, "a stolen card ends dunning, or holds it for the merchant's arming")
			sales := len(p.core.CallsTo(http.MethodPost, "transact.php", nil))
			a.clock.Advance(2 * 24 * time.Hour)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			require.Len(t, p.core.CallsTo(http.MethodPost, "transact.php", nil), sales, "the card is never charged again")
		})
		t.Run("a-bracketed-code-in-the-text-is-the-code", func(t *testing.T) {
			a, p, sub, fleet, rebill := scheduleDecline(t, "[253] Pick up card - SF")
			require.Equal(t, billing.DeclineFraudulent, rebill.Reason)
			require.Equal(t, "non_recoverable", rebill.Action)
			require.Equal(t, "200", rebill.ResponseCode, "NMI's own code is kept")
			eventually(t, func() bool {
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && (current.Status == billing.SubscriptionEnded || subscriptionReadState(t, a.world, sub.ID) != "verified")
			}, 20*time.Second, 20*time.Millisecond)
			sales := len(p.core.CallsTo(http.MethodPost, "transact.php", nil))
			a.clock.Advance(2 * 24 * time.Hour)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			require.Len(t, p.core.CallsTo(http.MethodPost, "transact.php", nil), sales, "the card is never charged again")
		})
		t.Run("a-daily-limit-is-retried", func(t *testing.T) {
			a, _, sub, _, rebill := scheduleDecline(t, "Daily threshold exceeded")
			require.Equal(t, billing.DeclineOverLimit, rebill.Reason)
			require.Equal(t, "retry", rebill.Action)
			dunned := subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, dunned.Dunning)
			require.NotNil(t, dunned.Dunning.NextRetryAt, "the schedule goes on")
		})
		t.Run("openrails-retry-reads-its-own-decline-text", func(t *testing.T) {
			a, p, sub, fleet, rebill := scheduleDecline(t, "Insufficient funds")
			require.Equal(t, billing.DeclineInsufficientFunds, rebill.Reason)
			dunned := subscriptionState(t, a, sub.ID, "past_due")
			require.NotNil(t, dunned.Dunning)
			require.NotNil(t, dunned.Dunning.NextRetryAt)
			// OpenRails' retry: Direct Post answers the catch-all and the text.
			p.core.SetDecline("4242", "200")
			p.core.SetDeclineText("4242", "Transaction not permitted by issuer")
			a.clock.advanceTo(dunned.Dunning.NextRetryAt.Add(time.Minute))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			retry := awaitAttempt(t, a, sub.ID, "dunning_retry")
			require.Equal(t, billing.DeclineTransactionNotAllowed, retry.Reason)
			require.Equal(t, "fix_payment_method", retry.Action)
			require.Equal(t, "200", retry.ResponseCode)
			waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
			require.NotNil(t, waiting.Dunning)
			require.Nil(t, waiting.Dunning.NextRetryAt, "no retry is scheduled on the card")
		})
		t.Run("an-engine-renewal-reads-the-direct-post-text", func(t *testing.T) {
			a, sub, rebill := declinedNMIEngineRenewal(t, func(p *nmiJournal) {
				p.core.SetDecline("4242", "200")
				p.core.SetDeclineText("4242", "Issuer Declined MCC")
			})
			require.Equal(t, billing.DeclineTransactionNotAllowed, rebill.Reason)
			require.Equal(t, "fix_payment_method", rebill.Action)
			require.Equal(t, "200", rebill.ResponseCode)
			waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
			require.NotNil(t, waiting.Dunning)
			require.True(t, waiting.Dunning.WaitingForNewCard)
		})
	})
}

// awaitDeferredToRenewal checks a case the issuer's advice deferred past the
// next renewal: past due with no retry until renewal, no attempt in between,
// then ended there as issuer_deferred.
func awaitDeferredToRenewal(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx], id billing.SubscriptionID, renewal time.Time, retries int) {
	t.Helper()
	deferred := subscriptionState(t, a, id, "past_due")
	require.NotNil(t, deferred.Dunning)
	require.Nil(t, deferred.Dunning.NextRetryAt, "the advice allows no retry before the renewal")
	require.NotNil(t, deferred.Dunning.RetriesLeft)
	require.Zero(t, *deferred.Dunning.RetriesLeft)
	require.NotNil(t, deferred.Dunning.FinalRetryAt)
	require.True(t, deferred.Dunning.FinalRetryAt.Equal(renewal), "the case ends at the renewal")
	a.clock.advanceTo(renewal.Add(-time.Hour))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	subscriptionState(t, a, id, "past_due")
	page, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: id, Kind: []string{"dunning_retry"}})
	require.NoError(t, err)
	require.Len(t, page.Items, retries, "nothing is charged while the issuer defers")
	a.clock.advanceTo(renewal.Add(time.Minute))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	subscriptionState(t, a, id, "ended")
	require.Equal(t, "issuer_deferred", cancelReason(t, a.world, a.alpha.MerchantID().UUID(), id.UUID()), "the issuer deferred: not a card that failed")
}

// nmiEngineMembership buys a weekly OpenRails membership on NMI with a new
// card the gateway vaults: OpenRails collects its renewals.
func nmiEngineMembership(t *testing.T, configure ...func(*world)) (*authorityWorld, *nmiJournal, *billing.Subscription) {
	t.Helper()
	return nmiEngineMembershipFor(t, 7*24, configure...)
}

// nmiEngineMembershipFor is nmiEngineMembership with its paid access lasting
// accessHours of each weekly period.
func nmiEngineMembershipFor(t *testing.T, accessHours int, configure ...func(*world)) (*authorityWorld, *nmiJournal, *billing.Subscription) {
	t.Helper()
	a, p := newNMIWorld(t, configure...)
	return a, p, nmiEngineMembershipOn(t, a, p, accessHours)
}

// nmiEngineMembershipOn buys alice the weekly OpenRails membership on NMI in
// a world, its access lasting accessHours of each period.
func nmiEngineMembershipOn(t *testing.T, a *authorityWorld, p *nmiJournal, accessHours int) *billing.Subscription {
	t.Helper()
	return nmiEngineMembershipAtPrice(t, a, p, accessHours, 10_000_000)
}

func nmiEngineMembershipAtPrice(t *testing.T, a *authorityWorld, p *nmiJournal, accessHours int, amount int64) *billing.Subscription {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-engine-membership", DisplayName: "NMI engine membership", Entitlements: []string{"nmi:engine"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "nmi-engine-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(accessHours)}})
	require.NoError(t, err)
	token := p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"})
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(amount)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token, BillingDetails: billedTo("US", "10001")}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "nmi-engine-membership"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, "engine", string(sub.CollectionPolicy))
	return sub
}

// transactionLookup matches the Query API's read of one transaction by id.
func transactionLookup(r *http.Request) bool {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	form, _ := url.ParseQuery(string(body))
	query := strings.HasSuffix(r.URL.Path, "/query.php") || form.Has("report_type")
	return query && (form.Get("transaction_id") != "" || r.URL.Query().Get("transaction_id") != "")
}

// convergeNMISubscription runs the convergence a provider notice queues for
// an NMI subscription and waits for it to complete.
func convergeNMISubscription(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx], sub *billing.Subscription) {
	t.Helper()
	events, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer unsubscribe()
	job, err := fleet.Insert(t.Context(), subscriptionConvergeJob{PSPID: uuid.UUID(sub.PSPID), MerchantID: a.alpha.MerchantID().UUID(), Rail: "nmi", SubscriptionReference: *sub.RailSubscriptionID}, &river.InsertOpts{Queue: queueBilling})
	require.NoError(t, err)
	deadline := time.After(20 * time.Second)
	for {
		select {
		case event := <-events:
			if event != nil && event.Job.ID == job.Job.ID {
				require.Equal(t, river.EventKindJobCompleted, event.Kind, "%+v", event.Job.Errors)
				return
			}
		case <-deadline:
			t.Fatal("the subscription's convergence did not finish")
		}
	}
}

// awaitAttempt waits for the subscription's one attempt of kind.
func awaitAttempt(t *testing.T, a *authorityWorld, id billing.SubscriptionID, kind string) billing.PaymentAttempt {
	t.Helper()
	var found []billing.PaymentAttempt
	eventually(t, func() bool {
		page, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: id, Kind: []string{kind}})
		require.NoError(t, err)
		found = page.Items
		return len(found) > 0
	}, 20*time.Second, 20*time.Millisecond)
	require.Len(t, found, 1)
	return found[0]
}

// declinedNMIEngineRenewal declines an engine NMI renewal as refuse sets the
// gateway and returns its rebill attempt.
func declinedNMIEngineRenewal(t *testing.T, refuse func(*nmiJournal)) (*authorityWorld, *billing.Subscription, billing.PaymentAttempt) {
	t.Helper()
	a, p, sub := nmiEngineMembership(t)
	refuse(p)
	a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
	fleet := quietFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	var rebill []billing.PaymentAttempt
	recorded := func() bool {
		page, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID, Kind: []string{"rebill"}})
		require.NoError(t, err)
		rebill = page.Items
		return len(rebill) > 0
	}
	// The charge runs under its claim: the clock moves only once it has
	// answered or left its outcome for the verifier, whose first look
	// waits a few minutes.
	var status string
	eventually(t, func() bool {
		if recorded() {
			return true
		}
		err := a.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE subscription_id = $1 AND intent_type = 'subscription_collection'", sub.ID.UUID()).Scan(&status)
		return err == nil && status != "pending" && status != "in_flight"
	}, 30*time.Second, 50*time.Millisecond)
	if len(rebill) == 0 {
		a.clock.Advance(6 * time.Minute)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return recorded()
		}, 30*time.Second, 50*time.Millisecond, "the verifier settles the charge (%s)", status)
	}
	require.Len(t, rebill, 1)
	return a, sub, rebill[0]
}
