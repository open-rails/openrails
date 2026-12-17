//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// enableLifecycleMaintenance arms the world's merchants' destructive actions
// as deployment setup; lifecycle outcomes still run through the actual
// admission gate and registered workers.
func enableLifecycleMaintenance(t *testing.T, a *authorityWorld) {
	t.Helper()
	setControl(t, a.world, "destructive_armed", true, declaredMerchants(a.world)...)
}

func subscriptionState(t *testing.T, a *authorityWorld, id billing.SubscriptionID, status string) *billing.Subscription {
	t.Helper()
	var result *billing.Subscription
	eventually(t, func() bool {
		var err error
		result, err = a.alpha.Subscriptions().Get(t.Context(), id)
		return err == nil && string(result.Status) == status
	}, 20*time.Second, 20*time.Millisecond, "subscription must reach %s", status)
	return result
}

func scheduledRenewalRetry(t *testing.T, a *authorityWorld, id billing.SubscriptionID, attempts int) time.Time {
	t.Helper()
	var next time.Time
	eventually(t, func() bool {
		sub, err := a.alpha.Subscriptions().Get(t.Context(), id)
		if err != nil || sub.Dunning == nil || sub.Dunning.Attempts != attempts || sub.Dunning.NextRetryAt == nil {
			return false
		}
		next = *sub.Dunning.NextRetryAt
		return next.After(a.clock.Now())
	}, 20*time.Second, 20*time.Millisecond, "failure %d schedules the next renewal retry", attempts)
	return next
}

func subscriptionSubState(t *testing.T, a *authorityWorld, id billing.SubscriptionID, status, dunningState string) *billing.Subscription {
	t.Helper()
	var result *billing.Subscription
	eventually(t, func() bool {
		var err error
		result, err = a.alpha.Subscriptions().Get(t.Context(), id)
		return err == nil && string(result.Status) == status && result.DunningState != nil && string(*result.DunningState) == dunningState
	}, 20*time.Second, 20*time.Millisecond, "subscription must reach %s/%s", status, dunningState)
	return result
}

// subscriptionReadState returns a subscription's live provider verification
// posture from billing.subscriptions and billing.psp_reads:
//   - "unconfirmed": open 'unverified' read with last_read_at set and no error
//   - "unverified": open 'unverified' read awaiting a conclusive provider
//     answer, or a live non-engine subscription whose billing period has not
//     settled yet (including Phase-1 streaming rows awaiting Phase-2a history)
//   - "verified": settled with no open 'unverified' read
func subscriptionReadState(t *testing.T, w *world, id billing.SubscriptionID) string {
	t.Helper()
	var state string
	err := w.pool.QueryRow(t.Context(), `
		SELECT CASE
			WHEN pr.subscription_id IS NOT NULL AND pr.last_read_at IS NOT NULL AND pr.last_error IS NULL THEN 'unconfirmed'
			WHEN pr.subscription_id IS NOT NULL OR (s.collection_policy <> 'engine' AND s.status <> 'ended' AND s.current_period_ends_at IS NULL) THEN 'unverified'
			ELSE 'verified'
		END
		FROM `+pgx.Identifier{w.schema, "subscriptions"}.Sanitize()+` s
		LEFT JOIN `+pgx.Identifier{w.schema, "psp_reads"}.Sanitize()+` pr
		  ON pr.merchant_id = s.merchant_id AND pr.subscription_id = s.id AND 'unverified' = ANY(pr.reasons)
		WHERE s.id = $1`, id.UUID()).Scan(&state)
	require.NoError(t, err)
	return state
}

func subscriptionSyncState(t *testing.T, a *authorityWorld, id billing.SubscriptionID, state string) *billing.Subscription {
	t.Helper()
	var result *billing.Subscription
	eventually(t, func() bool {
		var err error
		result, err = a.alpha.Subscriptions().Get(t.Context(), id)
		return err == nil && subscriptionReadState(t, a.world, id) == state
	}, 20*time.Second, 20*time.Millisecond, "subscription must reach verification state %s", state)
	return result
}

// Payday slots use whole-minute jitter in the 07:00–10:00 local window.
// A fallback clamped to these scenarios' sub-minute wait floor is a different slot.
func isPaydayMorning(local time.Time) bool {
	if local.Hour() < 7 || local.Hour() >= 10 || !local.Equal(local.Truncate(time.Minute)) {
		return false
	}
	switch local.Weekday() {
	case time.Saturday, time.Sunday:
		return false
	case time.Friday:
		return true
	case time.Monday:
		for _, days := range []int{-1, -2} {
			switch local.AddDate(0, 0, days).Day() {
			case 1, 15, 25:
				return true
			}
		}
	}
	switch local.Day() {
	case 1, 15, 25:
		return true
	}
	return local.AddDate(0, 0, 1).Month() != local.Month()
}

func TestDunning(t *testing.T) {
	t.Run("OR-J16-S01/retryable-decline-recovers-on-bounded-weekly-schedule", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		declined := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, declined.Dunning)
		require.Equal(t, 1, declined.Dunning.Attempts)
		require.Equal(t, 2, *declined.Dunning.RetriesLeft)
		require.NotNil(t, declined.Dunning.NextRetryAt)
		nextRetry := *declined.Dunning.NextRetryAt
		require.False(t, nextRetry.Before(due.Add(24*time.Hour)), "retry must wait at least 24h")
		require.True(t, nextRetry.Before(due.Add(6*24*time.Hour)), "retry must fit inside the weekly window")
		require.GreaterOrEqual(t, nextRetry.UTC().Hour(), 7)
		require.Less(t, nextRetry.UTC().Hour(), 10)
		require.NotNil(t, declined.Dunning.RetryReason)
		require.NotNil(t, declined.Dunning.ScheduledWindow)
		if isPaydayMorning(nextRetry.UTC()) {
			require.Equal(t, billing.DunningRetryReasonPaydayWindow, *declined.Dunning.RetryReason)
			require.Contains(t, *declined.Dunning.ScheduledWindow, "(payday)")
		} else {
			require.Equal(t, billing.DunningRetryReasonBusinessHoursShift, *declined.Dunning.RetryReason)
			require.Contains(t, *declined.Dunning.ScheduledWindow, "(business_hours)")
		}
		require.NotNil(t, declined.Dunning.FinalRetryAt)
		require.Equal(t, billing.DeclineInsufficientFunds, *declined.Dunning.LastFailureReason)
		require.Len(t, p.effects(t), 1, "a declined renewal is not a debit")
		attempts, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		attemptCount := len(attempts.Items)
		a.clock.advanceTo(nextRetry.Add(-time.Microsecond))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		before, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, before.Items, attemptCount, "retry may not run before its accepted schedule")
		p.core.SetDecline("4242", "")
		a.clock.Advance(time.Microsecond)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewalSettled(t, a, p, sub, due)
		recovered, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, recovered.Dunning)
		cycles, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Equal(t, "declined", cycles.Items[0].FirstOutcome)
		require.Equal(t, "dunning_retry", cycles.Items[0].RecoveredBy)
	})
	t.Run("OR-J16-S02/withdrawn-mandate-stops-future-billing", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "stolen_card")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		ended := subscriptionState(t, a, sub.ID, "ended")
		require.False(t, ended.Resumable)
		require.NotNil(t, ended.CanceledAt)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:paid"])
		p.core.SetDecline("4242", "")
		a.clock.Advance(8 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Len(t, p.effects(t), 1, "a later healthy card cannot revive a canceled mandate")
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, ended.Status, current.Status)
	})
	t.Run("OR-J16-S03/awaiting-method-expires-at-declared-deadline", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "lost_card")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
		require.NotNil(t, waiting.Dunning)
		require.True(t, waiting.Dunning.WaitingForNewCard)
		require.Nil(t, waiting.Dunning.NextRetryAt)
		require.NotNil(t, waiting.Dunning.FinalRetryAt)
		deadline := *waiting.Dunning.FinalRetryAt
		sameInstant(t, due.Add(3*24*time.Hour), deadline, "weekly two-day retry window plus one-day allowance")
		a.clock.advanceTo(deadline.Add(-time.Microsecond))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
		a.clock.Advance(time.Microsecond)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		subscriptionState(t, a, sub.ID, "ended")
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:paid"])
		require.Len(t, p.effects(t), 1)
	})
	t.Run("OR-J16-S04/unknown-renewal-is-not-a-decline-or-replacement-obligation", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		defer gate.unblock()
		p.mu.Lock()
		p.responseGate = gate
		p.mu.Unlock()
		p.interruptPaymentResponses()
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool { return len(p.effects(t)) == 2 }, 15*time.Second, 20*time.Millisecond)
		// The adapter first checks authoritative history before submitting a
		// renewal. Cut evidence only AFTER acceptance, so the fixture actually
		// creates ambiguous money rather than refusing the original charge.
		p.unavailableEvidence(true)
		// The collection is unknown and its wake waits for the verification,
		// none at work: a worker that runs it next hands its successor over,
		// so no snooze need be seen.
		retained := func() {
			t.Helper()
			eventually(t, func() bool {
				var id uuid.UUID
				var status string
				err := a.pool.QueryRow(t.Context(), "SELECT id, status FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
					" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'subscription_collection' ORDER BY created_at DESC LIMIT 1",
					a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&id, &status)
				if err != nil || status != intents.StatusUnknownNeedsVerify {
					return false
				}
				waiting := false
				for _, job := range operationJobs(t, fleet) {
					var args struct {
						IntentID uuid.UUID `json:"intent_id"`
					}
					require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
					switch {
					case args.IntentID != id, job.State == rivertype.JobStateCompleted, job.State == rivertype.JobStateCancelled, job.State == rivertype.JobStateDiscarded:
					case jobWaits(fleet, job):
						waiting = true
					default:
						return false
					}
				}
				return waiting
			}, 15*time.Second, 20*time.Millisecond, "unknown collection was not durably retained for verification")
		}
		gate.unblock()
		retained()
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		sameInstant(t, *sub.CurrentPeriodEndsAt, *current.CurrentPeriodEndsAt)
		require.Nil(t, current.Dunning, "no authoritative decline exists")
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1, "accepted remote debit is not yet local payment proof")
		a.clock.Advance(24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		retained()
		require.Len(t, p.effects(t), 2, "uncertainty cannot authorize a second collection")
		p.restorePaymentResponses()
		p.unavailableEvidence(false)
		// A day unresolved puts the next verification at the 2h backoff cap.
		a.clock.Advance(2 * time.Hour)
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		for _, job := range jobs.Jobs {
			if job.State != rivertype.JobStateCompleted && job.State != rivertype.JobStateRunning {
				_, err = fleet.JobRetry(t.Context(), job.ID)
				require.NoError(t, err)
			}
		}
		renewalSettled(t, a, p, sub, due)
	})
	t.Run("OR-J16-S05/a-failing-due-pass-holds-back-no-other-merchants-renewal", func(t *testing.T) {
		a, provider, stuck := purchasedMembershipWith(t, 24, func(w *world) {
			beta := cfgMerchant(w.cfg, "beta")
			beta.PSPs = billing.PSPs{"stripe": billing.StripePSP{AccountID: "acct_e2e_beta", Environment: billing.EnvironmentTest, SecretKey: "sk_test_critical", WebhookSigningSecret: "whsec_critical_beta", PublishableKey: "pk_test_critical"}.PSPConfig()}
			setCfgMerchant(&w.cfg, "beta", beta)
		})
		a.clock.Advance(time.Hour)
		a.bindCustomers(t, "beta")
		member := buyMembership(t, a, a.beta, provider, 24)
		stuckDue, memberDue := *stuck.CurrentPeriodEndsAt, *member.CurrentPeriodEndsAt
		// Alpha's member can be neither renewed nor recorded as refused, so
		// every pass that reaches it fails.
		storageFault(t, a.world, a.schema, "actions", fmt.Sprintf("NEW.subscription_id = '%s'", stuck.ID.UUID()))
		storageFault(t, a.world, a.schema, "incident_items", fmt.Sprintf("NEW.key = '%s'", stuck.ID.UUID()))
		a.clock.advanceTo(stuckDue)
		// The fleet's own periodic schedule queues the billing pass on start;
		// the next hour's is its retry.
		fleet := hostFleet(t, a.world)
		finished, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
		defer unsubscribe()
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		global := func(job *rivertype.JobRow) bool {
			var args struct {
				MerchantID uuid.UUID `json:"merchant_id"`
			}
			return job.Kind == "openrails.billing_pass" && json.Unmarshal(job.EncodedArgs, &args) == nil && args.MerchantID == uuid.Nil
		}
		dueOf := func(merchant billing.MerchantID) func(*rivertype.JobRow) bool {
			return func(job *rivertype.JobRow) bool {
				var args struct {
					MerchantID uuid.UUID `json:"merchant_id"`
				}
				return job.Kind == "openrails.merchant_due" && json.Unmarshal(job.EncodedArgs, &args) == nil && args.MerchantID == merchant.UUID()
			}
		}
		// Events seen while awaiting another wait for their own await.
		var seen []*river.Event
		await := func(within time.Duration, what string, match func(*rivertype.JobRow) bool) *river.Event {
			for i, event := range seen {
				if match(event.Job) {
					seen = append(seen[:i], seen[i+1:]...)
					return event
				}
			}
			deadline := time.After(within)
			for {
				select {
				case event := <-finished:
					if event == nil {
						continue
					}
					if match(event.Job) {
						return event
					}
					seen = append(seen, event)
				case <-deadline:
					t.Fatal(what)
				}
			}
		}
		// A pass waiting to retry is one not finished that has failed before.
		retrying := func() (waiting []int64) {
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.billing_pass"))
			require.NoError(t, err)
			for _, job := range jobs.Jobs {
				if global(job) && job.FinalizedAt == nil && len(job.Errors) > 0 {
					waiting = append(waiting, job.ID)
				}
			}
			return waiting
		}
		// The pass queues each merchant's due work as its own job: alpha's
		// reports the member it could not finish, and holds back no other.
		first := await(30*time.Second, "no billing pass finished", global)
		require.Equal(t, river.EventKindJobCompleted, first.Kind, "the pass queues each merchant's due work")
		stuckRun := await(30*time.Second, "alpha's due run did not finish", dueOf(a.alpha.MerchantID()))
		require.Equal(t, river.EventKindJobFailed, stuckRun.Kind, "alpha's due run reports the member it could not finish")
		require.Empty(t, retrying())
		a.clock.advanceTo(memberDue)
		_, err := fleet.Insert(t.Context(), billingPass{}, nil)
		require.NoError(t, err)
		second := await(90*time.Second, "no billing pass finished", global)
		require.NotEqual(t, first.Job.ID, second.Job.ID, "the next hour's pass is queued, not absorbed")
		eventually(t, func() bool {
			current, err := a.beta.Subscriptions().Get(t.Context(), member.ID)
			return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(memberDue)
		}, 30*time.Second, 50*time.Millisecond, "the other merchant's member renews on its own due run")
		renewals, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.beta, "ListRenewals", billing.RenewalListParams{SubscriptionID: member.ID})
		require.NoError(t, err)
		require.Len(t, renewals.Items, 1)
		require.Equal(t, "collected", renewals.Items[0].Outcome)
		current, err := a.alpha.Subscriptions().Get(t.Context(), stuck.ID)
		require.NoError(t, err)
		sameInstant(t, stuckDue, *current.CurrentPeriodEndsAt, "the stuck member stays as it was")
		require.Empty(t, retrying())
	})
	t.Run("OR-J16-S30/a-seen-nmi-decline-opens-dunning-in-one-transaction", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		due := *sub.CurrentPeriodEndsAt
		sale := p.core.AddScheduleSale(*sub.RailSubscriptionID, due)
		p.core.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Declined = "202" })
		a.clock.advanceTo(due.Add(time.Hour))
		fleet := quietFleet(t, a.world)
		events, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
		defer unsubscribe()
		finished := func(id int64) river.EventKind {
			deadline := time.After(20 * time.Second)
			for {
				select {
				case event := <-events:
					if event != nil && event.Job.ID == id {
						return event.Kind
					}
				case <-deadline:
					t.Fatal("the subscription's convergence did not finish")
				}
			}
		}
		// The decline's notice is read; the dunning writer fails once it is.
		restore := storageFault(t, a.world, a.schema, "eventlog_events", "NEW.source = 'notification' AND NEW.event_type IN ('payment_method_failed', 'payment_method_update_required')")
		job, err := fleet.Insert(t.Context(), subscriptionConvergeJob{PSPID: uuid.UUID(sub.PSPID), MerchantID: a.alpha.MerchantID().UUID(), Rail: "nmi", SubscriptionReference: *sub.RailSubscriptionID}, &river.InsertOpts{Queue: queueBilling})
		require.NoError(t, err)
		require.Equal(t, river.EventKindJobFailed, finished(job.Job.ID))
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "a failed dunning write leaves the row as it was")
		restore()
		_, err = fleet.JobRetry(t.Context(), job.Job.ID)
		require.NoError(t, err)
		require.Equal(t, river.EventKindJobCompleted, finished(job.Job.ID))
		dunned := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, dunned.Dunning)
		require.NotNil(t, dunned.Dunning.NextRetryAt, "a dunned decline schedules its retry")
	})
	t.Run("OR-J16-S31/held-awaiting-method-expiry-is-taken-by-every-pass-and-a-day-held-is-overdue", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "lost_card")
		a.clock.advanceTo(due)
		fleet := quietFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		waiting := subscriptionSubState(t, a, sub.ID, "past_due", "awaiting_method")
		expires := *waiting.Dunning.FinalRetryAt
		// Local awaiting_method expiry applies immediately even while
		// destructive_armed=false, with zero ControlDisarmed incident and zero
		// external provider writes.
		a.clock.advanceTo(expires.Add(2 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		ended := subscriptionState(t, a, sub.ID, "ended")
		require.Equal(t, billing.EndReasonDunningExhausted, *ended.EndReason)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.HoldControls, incidents.ControlDisarmed, ""))
	})
	t.Run("OR-J16-S32/due-pass-queues-an-nmi-retry-without-waiting-on-the-gateway", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		due := *sub.CurrentPeriodEndsAt
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		a.clock.advanceTo(due.Add(25 * time.Hour))
		fleet := quietFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		// The verifier reads the overdue renewal NMI skipped and collects it.
		subscriptionState(t, a, sub.ID, "past_due")
		hold := p.core.Hold(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/transact.php") }, nmimock.HoldRequest)
		defer hold.Release()
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		select {
		case <-hold.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("the queued retry never charged")
		}
		hold.Release()
		nmiRenewalReadback(t, a, p, sub)
	})
	t.Run("OR-J16-S211/a-retry-whose-window-passes-while-it-is-prepared-is-not-charged", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		fleet := skippedNMIRenewal(t, a, p, sub)
		charges := len(p.charges())
		// The retry reads its schedule before it charges; hold that read.
		hold := p.core.Hold(scheduleRecordRead(sub), nmimock.HoldRequest)
		defer hold.Release()
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		select {
		case <-hold.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("the queued retry never read its schedule")
		}
		retry := recoveryRetry(t, a, sub.ID)
		require.Equal(t, intents.StatusInFlight, retry.Status, "the held read is the retry's own")
		require.NotNil(t, retry.ExpiresAt)
		// Its window, the case's, ends while the read is held.
		a.clock.advanceTo(retry.ExpiresAt.Add(time.Second))
		hold.Release()
		eventually(t, func() bool {
			status := retryStatus(a, retry.ID)
			return status != "" && status != intents.StatusInFlight
		}, 20*time.Second, 20*time.Millisecond, "the retry settles")
		retry = recoveryRetry(t, a, sub.ID)
		require.Equal(t, intents.StatusFailedTerminal, retry.Status, "the retry is not charged")
		var evidence map[string]any
		require.NoError(t, json.Unmarshal(retry.ResultEvidence, &evidence))
		require.Equal(t, true, evidence["not_executed"], "settled as not charged")
		require.NotContains(t, evidence, "submitted_at", "nothing was marked as sent")
		require.NotNil(t, retry.LastFailureReason)
		require.Contains(t, *retry.LastFailureReason, "relevance window passed")
		require.Len(t, p.charges(), charges, "the card is not charged after the window")
	})
	t.Run("OR-J16-S218/a-retry-charge-that-completes-after-nmi-renewed-past-its-period-is-kept-for-refund-review", func(t *testing.T) {
		lateRetryCharge(t, func(a *authorityWorld, p *nmiJournal, sub *billing.Subscription, terms subscriptions.ManualRebillPayload) {
			// NMI charges the skipped cycle, then its next one on its date.
			p.core.AddScheduleSale(*sub.RailSubscriptionID, a.clock.Now())
			a.clock.advanceTo(terms.Renewal.PeriodEnd.Add(time.Hour))
			require.Len(t, p.core.RunDue(), 1)
		}, func(t *testing.T, end, retried time.Time) {
			require.True(t, end.After(retried), "NMI's charges paid past the retried period: %s", end)
		})
	})
	t.Run("OR-J16-S219/a-retry-charge-that-completes-after-nmi-paid-its-period-is-kept-for-refund-review", func(t *testing.T) {
		lateRetryCharge(t, func(a *authorityWorld, p *nmiJournal, sub *billing.Subscription, _ subscriptions.ManualRebillPayload) {
			// NMI charges the skipped cycle itself.
			p.core.AddScheduleSale(*sub.RailSubscriptionID, a.clock.Now())
		}, func(t *testing.T, end, retried time.Time) {
			sameInstant(t, retried, end, "NMI's charge paid the retried period")
		})
	})
	t.Run("OR-J16-S214/a-held-retry-released-after-its-window-expires-and-its-case-ends", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		fleet := skippedNMIRenewal(t, a, p, sub)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
		// The retry's first run stalls on its schedule read, which then fails.
		var stalled atomic.Bool
		arrived, release := make(chan struct{}), make(chan struct{})
		p.core.Intercept(scheduleRecordRead(sub), func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			if !stalled.CompareAndSwap(false, true) {
				return serve(), nil
			}
			close(arrived)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: r}, nil
		})
		var unstall sync.Once
		defer unstall.Do(func() { close(release) })
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		select {
		case <-arrived:
		case <-time.After(20 * time.Second):
			t.Fatal("the queued retry never read its schedule")
		}
		retry := recoveryRetry(t, a, sub.ID)
		require.Equal(t, intents.StatusInFlight, retry.Status, "the stalled read is the retry's own")
		// Its executor is silent past its lease: the retry is read back, and
		// as nothing was submitted it may run again.
		lapseLease(t, a.world, retry.ID)
		retry, err := runner.Store.PrepareDispatch(ctx, retry.ID, a.clock.Now())
		require.NoError(t, err)
		require.Equal(t, intents.StatusUnknownNeedsVerify, retry.Status)
		retry, err = runner.VerifyByID(ctx, retry.ID)
		require.NoError(t, err)
		require.Equal(t, intents.StatusFailedRetryable, retry.Status, "an unsubmitted retry may run again")
		// The merchant lowers writes to limited. The stalled run's failed read lands
		// after its claim lapsed: it is kept beside the retry, not applied.
		setControl(t, a.world, "writes", "limited", a.alpha.MerchantID())
		unstall.Do(func() { close(release) })
		eventually(t, func() bool {
			row, err := runner.Store.Get(ctx, retry.ID)
			return err == nil && strings.Contains(string(row.ResultEvidence), "fenced_outcomes")
		}, 20*time.Second, 20*time.Millisecond, "the stalled run finishes")
		// Its next run meets the hold: it waits on it, tried once, unsent.
		a.clock.advanceTo(retry.NextAttemptAt)
		eventually(t, func() bool {
			driveOperations(t, fleet)
			row, err := runner.Store.Get(ctx, retry.ID)
			return err == nil && row.BlockedBy != nil
		}, 20*time.Second, 50*time.Millisecond, "limited writes block the retry")
		retry, err = runner.Store.Get(ctx, retry.ID)
		require.NoError(t, err)
		require.Equal(t, intents.StatusPending, retry.Status)
		limited := incidentByID(t, a.alpha, billing.IncidentID(*retry.BlockedBy))
		require.Equal(t, incidents.HoldControls, limited.Type)
		require.Equal(t, incidents.ControlLimited, limited.Subject)
		require.EqualValues(t, 1, retry.Attempts, "tried once before the hold")
		require.NotEmpty(t, fencedOutcomes(t, retry))
		require.True(t, retry.ExpiresAt.After(a.clock.Now()), "inside its window")
		// The merchant lifts the hold after the window ends: the retry
		// expires, never claimed again, and nothing reaches NMI.
		eventually(t, func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 50*time.Millisecond)
		mutations, charges := len(p.core.Calls()), len(p.charges())
		a.clock.advanceTo(retry.ExpiresAt.Add(time.Hour))
		setControl(t, a.world, "writes", "full", a.alpha.MerchantID())
		eventually(t, func() bool {
			driveOperations(t, fleet)
			return intents.OperationTerminal(retryStatus(a, retry.ID))
		}, 20*time.Second, 50*time.Millisecond, "the released retry ends")
		retry, err = runner.Store.Get(ctx, retry.ID)
		require.NoError(t, err)
		require.Equal(t, intents.StatusExpired, retry.Status, "past its window the retry is not claimed")
		require.EqualValues(t, 1, retry.Attempts, "nor tried again")
		require.Len(t, p.core.Calls(), mutations, "nothing is sent to NMI; its reads change nothing")
		// Its case ends: the due pass no longer waits on the retry, and
		// queues no other. NMI's next rebill is within 72 hours, so the
		// row remains past due with its keep grace.
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		passed := subscriptionState(t, a, sub.ID, "past_due")
		require.NotNil(t, passed.CurrentPeriodEndsAt)
		sameInstant(t, *sub.CurrentPeriodEndsAt, *passed.CurrentPeriodEndsAt)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"), "access is kept while NMI's next rebill is awaited")
		require.Len(t, p.charges(), charges, "the card is never charged after the window")
		var retries int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE subscription_id = $1 AND intent_type = 'manual_rebill'", sub.ID.UUID()).Scan(&retries))
		require.Equal(t, 1, retries)
	})
}

// lateRetryCharge holds sub's fenced recovery retry just before it charges,
// lets NMI charge (charge) and its reads book that, checks the period they
// left (moved), then lets the retry charge: its charge renews nothing and is
// kept for refund review.
func lateRetryCharge(t *testing.T, charge func(*authorityWorld, *nmiJournal, *billing.Subscription, subscriptions.ManualRebillPayload), moved func(t *testing.T, end, retried time.Time)) {
	t.Helper()
	a, p, sub := nmiMembership(t)
	fleet := skippedNMIRenewal(t, a, p, sub)
	arrived, release := make(chan struct{}), make(chan struct{})
	var hit, opened sync.Once
	defer opened.Do(func() { close(release) })
	remove := failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
		if site.Point == failpoint.BeforeProvider && site.Kind == "manual_rebill" && site.Subscription == sub.ID.UUID() {
			hit.Do(func() { close(arrived) })
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	defer remove()
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	select {
	case <-arrived:
	case <-time.After(20 * time.Second):
		t.Fatal("the retry never reached NMI")
	}
	retry := recoveryRetry(t, a, sub.ID)
	terms, err := subscriptions.DecodeManualRebillPayload(retry)
	require.NoError(t, err)
	charge(a, p, sub, terms)
	// A read renews one period.
	for range 2 {
		finished := finishJobs(t, fleet, func() []int64 {
			job, err := fleet.Insert(t.Context(), subscriptionConvergeJob{PSPID: uuid.UUID(sub.PSPID), MerchantID: a.alpha.MerchantID().UUID(), Rail: "nmi", SubscriptionReference: *sub.RailSubscriptionID}, &river.InsertOpts{Queue: queueBilling})
			require.NoError(t, err)
			return []int64{job.Job.ID}
		})
		require.Equal(t, river.EventKindJobCompleted, finished[0].Kind, "%+v", finished[0].Job.Errors)
	}
	read, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
	require.NoError(t, err)
	moved(t, *read.CurrentPeriodEndsAt, terms.Renewal.PeriodEnd)

	opened.Do(func() { close(release) })
	eventually(t, func() bool {
		status := retryStatus(a, retry.ID)
		return status != "" && status != intents.StatusInFlight
	}, 20*time.Second, 20*time.Millisecond, "the retry settles")
	settled := recoveryRetry(t, a, sub.ID)
	require.Equal(t, intents.StatusSucceeded, settled.Status, "%s", models.DerefStr(settled.LastFailureReason))
	var evidence map[string]any
	require.NoError(t, json.Unmarshal(recoveryRetry(t, a, sub.ID).ResultEvidence, &evidence))
	var review *string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT metadata->>'refund_review' FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 AND transaction_id = $3", a.alpha.MerchantID().UUID(), sub.ID.UUID(), evidence["transaction_id"]).Scan(&review))
	require.NotNil(t, review, "the late charge is kept for refund review")
	after, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
	require.NoError(t, err)
	sameInstant(t, *read.CurrentPeriodEndsAt, *after.CurrentPeriodEndsAt, "the late charge renews nothing")
}

// skippedNMIRenewal is sub's renewal NMI's schedule skipped, a day overdue:
// the fleet's first pass hands it to dunning, past_due, and its next queues
// the case's recovery retry.
func skippedNMIRenewal(t *testing.T, a *authorityWorld, p *nmiJournal, sub *billing.Subscription) *river.Client[pgx.Tx] {
	t.Helper()
	due := *sub.CurrentPeriodEndsAt
	p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
	a.clock.advanceTo(due.Add(25 * time.Hour))
	fleet := quietFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	subscriptionState(t, a, sub.ID, "past_due")
	return fleet
}

// scheduleRecordRead matches a read of sub's NMI schedule record, which a
// recovery retry makes before it charges.
func scheduleRecordRead(sub *billing.Subscription) func(*http.Request) bool {
	path := "/subscriptions/" + *sub.RailSubscriptionID
	return func(r *http.Request) bool { return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, path) }
}

// recoveryRetry is sub's one recovery retry, as stored.
func recoveryRetry(t *testing.T, a *authorityWorld, sub billing.SubscriptionID) gen.BillingAction {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
		" WHERE subscription_id = $1 AND intent_type = 'manual_rebill'", sub.UUID()).Scan(&id))
	row, err := intents.NewStore(internalengine.Graph(a.engine).Runtime.DB).Get(merchant.WithID(t.Context(), a.alpha.MerchantID()), id)
	require.NoError(t, err)
	return row
}

// retryStatus is operation id's stored status, "" when it cannot be read.
func retryStatus(a *authorityWorld, id uuid.UUID) string {
	var status string
	if err := a.pool.QueryRow(context.Background(), "SELECT status FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE id = $1", id).Scan(&status); err != nil {
		return ""
	}
	return status
}

// subscriptionConvergeJob is the convergence a subscription's provider
// notice queues.
type subscriptionConvergeJob struct {
	PSPID                 uuid.UUID `json:"psp_id"`
	MerchantID            uuid.UUID `json:"merchant_id"`
	Rail                  string    `json:"rail"`
	SubscriptionReference string    `json:"subscription_reference"`
}

func (subscriptionConvergeJob) Kind() string { return "openrails.subscription_converge" }
