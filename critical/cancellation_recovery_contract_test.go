//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func TestCancellationRecoveryContracts(t *testing.T) {
	t.Run("OR-J17-S03/account-removal-retains-held-provider-delete-across-process-death", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		queue := hostFleet(t, a.world)
		first := startWorkerProcess(t, a.world, nil)
		canceled, err := a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "Deleted account must never resume billing", AccountDeletion: true})
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, canceled.Status)
		require.True(t, canceled.CancelAtPeriodEnd)
		require.False(t, canceled.Resumable)
		// A merchant's terminal cancel is due immediately; the queue keeps the
		// provider-delete obligation while destructive actions are disarmed.
		var canceledDeleteAt *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT deletion_scheduled_at FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), sub.ID.UUID(),
		).Scan(&canceledDeleteAt))
		require.NotNil(t, canceledDeleteAt)
		sameInstant(t, a.clock.Now().Truncate(time.Microsecond), *canceledDeleteAt)
		require.True(t, p.core.ScheduleLive(*sub.RailSubscriptionID))
		_, err = invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", sub.ID)
		require.Error(t, err, "account deletion cannot resume during its previously paid period")
		jobs, err := queue.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		require.NotEmpty(t, jobs.Jobs)
		eventually(t, func() bool {
			return !heldOn(t, a.world, "provider_cancel", 1).IsZero()
		}, 15*time.Second, 20*time.Millisecond, "the worker parks the delete on the disarmed control before it dies")
		first.kill(t)
		second := startWorkerProcess(t, a.world, nil)
		for _, old := range jobs.Jobs {
			job, err := queue.Insert(t.Context(), replayedOperation{Payload: old.EncodedArgs}, &river.InsertOpts{Queue: queueBilling})
			require.NoError(t, err)
			eventually(t, func() bool {
				row, err := queue.JobGet(t.Context(), job.Job.ID)
				return err == nil && (jobWaits(queue, row) || row.State == rivertype.JobStateCompleted)
			}, 15*time.Second, 20*time.Millisecond)
		}
		second.kill(t)
		retained, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, retained.Status)
		require.True(t, retained.CancelAtPeriodEnd)
		var retainedDeleteAt *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT deletion_scheduled_at FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), sub.ID.UUID(),
		).Scan(&retainedDeleteAt))
		same(t, canceledDeleteAt, retainedDeleteAt)
		for _, original := range jobs.Jobs {
			row, err := queue.JobGet(t.Context(), original.ID)
			require.NoError(t, err)
			require.JSONEq(t, string(original.EncodedArgs), string(row.EncodedArgs), "restart must retain the original remote obligation")
		}
		require.True(t, p.core.ScheduleLive(*sub.RailSubscriptionID), "the public account-deletion contract keeps its remote obligation held until the operator arms destructive actions")
		require.Zero(t, p.core.ScheduleDeletes(*sub.RailSubscriptionID))
		_, err = invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", sub.ID)
		require.Error(t, err)
		p.money(t, 1, 1000)
		// The delete waits on the merchant's destructive arming, under its
		// one incident.
		held := incidentsOf(t, a.alpha, incidents.HoldControls, "", "")
		require.Len(t, held, 1)
		require.Equal(t, incidents.ControlDisarmed, held[0].Subject)
		require.Equal(t, map[string]any{"provider_cancel": float64(1)}, held[0].Evidence["by_type"])
		// This documented operator SQL changes only the owned fixture's
		// deployment switch, and releases what waited on it. The retained
		// financial operation is never edited; the actual registered workers
		// must finish its original provider delete.
		enableLifecycleMaintenance(t, a)
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(20 * time.Minute))
		third := startWorkerProcess(t, a.world, nil)
		_, err = queue.Insert(t.Context(), registeredJob{KindName: "openrails.billing_pass"}, &river.InsertOpts{Queue: queueBilling})
		require.NoError(t, err)
		for _, original := range jobs.Jobs {
			for range 2 {
				_, err := queue.Insert(t.Context(), replayedOperation{Payload: original.EncodedArgs}, &river.InsertOpts{Queue: queueBilling})
				require.NoError(t, err)
			}
		}
		eventually(t, func() bool { return !p.core.ScheduleLive(*sub.RailSubscriptionID) }, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, 1, p.core.ScheduleDeletes(*sub.RailSubscriptionID), "replayed retained cancellation must delete the provider schedule once")
		eventually(t, func() bool {
			cur, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && cur.Status == billing.SubscriptionEnded && !cur.CancelAtPeriodEnd
		}, 20*time.Second, 20*time.Millisecond, "billing pass finalizes the period-end cancel after the paid period")
		third.kill(t)
		retained, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, retained.Status)
		require.False(t, retained.CancelAtPeriodEnd)
		require.False(t, retained.Resumable)
		p.money(t, 1, 1000)
	})
	t.Run("OR-J17-S04/revoked-agreement-and-late-callback-cannot-restart-renewal", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		status, raw := a.request(t, http.MethodGet, "/v1/me/mandates", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var mandates billing.ListPage[billing.Mandate]
		require.NoError(t, json.Unmarshal(raw, &mandates))
		var recurring *billing.Mandate
		for i := range mandates.Items {
			if mandates.Items[i].Subscription != nil && mandates.Items[i].Subscription.ID == sub.ID {
				recurring = &mandates.Items[i]
			}
		}
		require.NotNil(t, recurring)
		status, raw = a.request(t, http.MethodPost, "/v1/me/mandates/"+recurring.ID.String()+"/revoke", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var revoked billing.MandateRevocation
		require.NoError(t, json.Unmarshal(raw, &revoked))
		require.Equal(t, "revoked", string(revoked.Mandate.Status))
		requireTypedHostFacts(t, eventLog(t, a.alpha))
		require.NotNil(t, revoked.Subscription)
		require.Equal(t, billing.SubscriptionActive, revoked.Subscription.Status)
		require.True(t, revoked.Subscription.CancelAtPeriodEnd)
		require.Equal(t, "payment agreement revoked", cancelReason(t, a.world, a.alpha.MerchantID().UUID(), sub.ID.UUID()), "the revoke's cancel says why on its decision")
		object := p.core.PaymentIntent(p.effects(t)[0].Operation)
		body := stripeNotice(t, "evt_late_after_revoke", "payment_intent.succeeded", object)
		for range 2 {
			status, raw := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
			require.Equal(t, http.StatusOK, status, raw)
		}
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(time.Hour))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		var current *billing.Subscription
		eventually(t, func() bool {
			var err error
			current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.Status == billing.SubscriptionEnded && !current.CancelAtPeriodEnd
		}, 20*time.Second, 20*time.Millisecond, "period-end sweeper finalizes subscription")
		require.Equal(t, billing.SubscriptionEnded, current.Status)
		require.False(t, current.CancelAtPeriodEnd)
		same(t, sub.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:paid"])
		require.Len(t, p.effects(t), 1)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1)
	})
	t.Run("OR-J17-S05/cancel-after-paid-boundary-has-no-resume-or-new-charge", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(time.Hour))
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var canceled billing.Subscription
		require.NoError(t, json.Unmarshal(raw, &canceled))
		require.False(t, canceled.Resumable)
		require.Equal(t, billing.SubscriptionEnded, canceled.Status)
		status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/resume", a.aliceToken, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, current.Status)
		same(t, sub.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:paid"])
		require.Len(t, p.effects(t), 1)
	})
	t.Run("OR-J17-S06/resume-inside-the-paid-period-never-extends-access-past-it", func(t *testing.T) {
		a, p, sub := nmiMembershipWithAccess(t, catalog.Value(168))
		enableLifecycleMaintenance(t, a)
		due := *sub.CurrentPeriodEndsAt
		path := "/v1/me/subscriptions/" + sub.ID.String()
		cancel := func() {
			t.Helper()
			status, raw := a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, map[string]any{})
			require.Equal(t, http.StatusOK, status, string(raw))
			var canceled billing.Subscription
			require.NoError(t, json.Unmarshal(raw, &canceled))
			require.Equal(t, billing.SubscriptionActive, canceled.Status)
			require.True(t, canceled.CancelAtPeriodEnd)
			require.True(t, canceled.Resumable, "the NMI delete is deferred inside the paid period")
			sameInstant(t, due, *canceled.CurrentPeriodEndsAt)
		}
		a.clock.Advance(4 * 24 * time.Hour)
		cancel()
		a.clock.Advance(time.Hour)
		status, raw := a.request(t, http.MethodPost, path+"/resume", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		resumed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, resumed.Status)
		sameInstant(t, due, *resumed.CurrentPeriodEndsAt)
		sameInstant(t, *sub.CurrentPeriodStartsAt, *resumed.CurrentPeriodStartsAt, "a resume buys no period")
		held, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:member"}, At: due})
		require.NoError(t, err)
		require.True(t, held.Entitlements["nmi:member"], "renewal grace returns at the paid boundary")
		resumedAt := a.clock.Now()
		a.clock.Advance(time.Hour)
		cancel()
		for _, sample := range []struct {
			at      time.Time
			allowed bool
		}{{a.clock.Now(), true}, {due.Add(-time.Microsecond), true}, {due, false}, {resumedAt.Add(167 * time.Hour), false}} {
			access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:member"}, At: sample.at})
			require.NoError(t, err)
			require.Equal(t, sample.allowed, access.Entitlements["nmi:member"], sample.at.String())
		}
		p.money(t, 1, 1000)
	})
	t.Run("OR-J17-S07/a-stripe-resume-is-a-provider-operation", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t)
		stripe := accounts.accounts["sk_test_old"].core
		remote := *sub.RailSubscriptionID
		armDestructive(t, a, true)
		fleet := startFleet(t, a.world)
		path := "/v1/me/subscriptions/" + sub.ID.String()
		status, raw := a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		eventually(t, func() bool { return stripe.Subscription(remote)["cancel_at_period_end"] == true }, 20*time.Second, 20*time.Millisecond,
			"the cancel reaches Stripe")
		status, raw = a.request(t, http.MethodPost, path+"/resume", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, false, stripe.Subscription(remote)["cancel_at_period_end"], "the resume reaches Stripe with the request")
		subscriptionState(t, a, sub.ID, "active")
		// Each write is its intent's record: what was sent, who asked and when
		// Stripe took it.
		rows, err := a.pool.Query(t.Context(), "SELECT intent_type, status, origin, actor, executed_at FROM "+
			pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type IN ('provider_cancel', 'stripe_resume_subscription')",
			a.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.NoError(t, err)
		written := map[string]bool{}
		for rows.Next() {
			var kind, state, origin string
			var actor *string
			var executed *time.Time
			require.NoError(t, rows.Scan(&kind, &state, &origin, &actor, &executed))
			require.Equal(t, "succeeded", state, kind)
			require.Equal(t, "user", origin, "%s: the member asked", kind)
			require.NotNil(t, actor, kind)
			require.NotEmpty(t, *actor, kind)
			require.NotNil(t, executed, "%s: when Stripe took it", kind)
			written[kind] = true
		}
		require.NoError(t, rows.Err())
		require.Equal(t, map[string]bool{"provider_cancel": true, "stripe_resume_subscription": true}, written)
		// Finished, the resume was only an instruction to Stripe, as a cancel
		// is: retention deletes it once it is older than its period.
		intents := pgx.Identifier{a.schema, "actions"}.Sanitize()
		_, err = a.pool.Exec(t.Context(), "UPDATE "+intents+" SET updated_at = $3 WHERE merchant_id = $1 AND subscription_id = $2", a.alpha.MerchantID().UUID(), sub.ID.UUID(), a.clock.Now().Add(-800*24*time.Hour))
		require.NoError(t, err)
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		rows, err = a.pool.Query(t.Context(), "SELECT intent_type FROM "+intents+" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'stripe_resume_subscription'", a.alpha.MerchantID().UUID(), sub.ID.UUID())
		require.NoError(t, err)
		kept, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		require.Empty(t, kept, "a finished resume is retained as a cancel is")
	})
	t.Run("OR-J17-S08/a-stripe-resume-is-refused-while-provider-writes-are-off", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t, func(w *world) { w.posture = "readonly" })
		stripe := accounts.accounts["sk_test_old"].core
		path := "/v1/me/subscriptions/" + sub.ID.String()
		status, raw := a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		status, raw = a.request(t, http.MethodPost, path+"/resume", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeProviderWritesDisabled))
		require.Contains(t, string(raw), "the merchant is not taking payments right now", "the customer reads the customer-safe refusal")
		require.NotContains(t, string(raw), "provider writes are off")
		require.NotContains(t, string(raw), "openrails merchant writes", "staff's reason and fix are not the customer's")
		kept := subscriptionState(t, a, sub.ID, "active")
		require.True(t, kept.CancelAtPeriodEnd)
		var resumes int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND intent_type = 'stripe_resume_subscription'", a.alpha.MerchantID().UUID()).Scan(&resumes))
		require.Zero(t, resumes, "a resume Stripe cannot hear commits nothing")
		require.Empty(t, stripe.Mutations(""))
	})
	t.Run("OR-J17-S09/a-stripe-resume-waits-for-the-cancel-in-flight-before-it", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t)
		stripe := accounts.accounts["sk_test_old"].core
		remote := *sub.RailSubscriptionID
		armDestructive(t, a, true)
		held := stripe.Hold(func(r *http.Request) bool {
			return r.Method == http.MethodPost && r.URL.Path == "/v1/subscriptions/"+remote
		}, stripemock.HoldCommit)
		t.Cleanup(held.Release)
		fleet := quietFleet(t, a.world)
		path := "/v1/me/subscriptions/" + sub.ID.String()
		status, raw := a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		select {
		case <-held.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("the cancel never reached Stripe")
		}
		// The member resumes while the cancel is in flight.
		status, raw = a.request(t, http.MethodPost, path+"/resume", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		subscriptionState(t, a, sub.ID, "active")
		// Waiting is no attempt: the resume is pending and unattempted.
		actions := booksTable(a.world, "actions")
		mid, id := a.alpha.MerchantID().UUID(), sub.ID.UUID()
		var state string
		var attempts int
		var resumeAt time.Time
		eventually(t, func() bool {
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status, attempts, next_attempt_at FROM "+actions+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'stripe_resume_subscription'", mid, id).Scan(&state, &attempts, &resumeAt))
			return resumeAt.After(a.clock.Now())
		}, 20*time.Second, 20*time.Millisecond, "the resume is deferred while Stripe holds the cancel")
		require.Equal(t, "pending", state)
		require.Zero(t, attempts)
		held.Release()
		eventually(t, func() bool {
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+actions+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel'", mid, id).Scan(&state))
			return state == "succeeded"
		}, 20*time.Second, 20*time.Millisecond, "the cancel settles before the resume becomes due")
		require.Equal(t, true, stripe.Subscription(remote)["cancel_at_period_end"], "the cancel lands")
		a.clock.advanceTo(resumeAt)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return stripe.Subscription(remote)["cancel_at_period_end"] == false
		}, 20*time.Second, 100*time.Millisecond, "the resume follows it, as the two were committed")
		subscriptionState(t, a, sub.ID, "active")
	})
	t.Run("OR-J17-S10/a-cancel-after-a-waiting-resume-supersedes-it", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t)
		stripe := accounts.accounts["sk_test_old"].core
		remote := *sub.RailSubscriptionID
		armDestructive(t, a, true)
		held := stripe.Hold(func(r *http.Request) bool {
			return r.Method == http.MethodPost && r.URL.Path == "/v1/subscriptions/"+remote
		}, stripemock.HoldCommit)
		t.Cleanup(held.Release)
		fleet := startFleet(t, a.world)
		path := "/v1/me/subscriptions/" + sub.ID.String()
		cancel := func() {
			t.Helper()
			status, raw := a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, map[string]any{})
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		cancel()
		select {
		case <-held.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("the cancel never reached Stripe")
		}
		// The member resumes while the cancel is in flight, then cancels again.
		status, raw := a.request(t, http.MethodPost, path+"/resume", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		a.clock.Advance(time.Second)
		cancel()
		intents := pgx.Identifier{a.schema, "actions"}.Sanitize()
		var resume string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+intents+" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'stripe_resume_subscription'",
			a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&resume))
		require.Equal(t, "superseded", resume, "the resume never reached Stripe, and the later cancel undoes it")
		held.Release()
		a.clock.Advance(2 * time.Minute)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			var open int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+intents+" WHERE merchant_id = $1 AND subscription_id = $2"+
				" AND intent_type IN ('provider_cancel', 'stripe_resume_subscription') AND status NOT IN ('succeeded', 'superseded')",
				a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&open))
			return open == 0
		}, 20*time.Second, 100*time.Millisecond, "every Stripe cancel and resume of the subscription settles")
		require.Equal(t, true, stripe.Subscription(remote)["cancel_at_period_end"], "Stripe ends set to cancel, as the member last asked")
		kept := subscriptionState(t, a, sub.ID, "active")
		require.True(t, kept.CancelAtPeriodEnd)
	})
	t.Run("OR-J17-S11/a-members-cancel-survives-a-converge-before-stripe-hears-it", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t, func(w *world) { w.posture = "readonly" })
		stripe := accounts.accounts["sk_test_old"].core
		remote := *sub.RailSubscriptionID
		fleet := startFleet(t, a.world)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		scheduled := subscriptionState(t, a, sub.ID, "active")
		require.True(t, scheduled.CancelAtPeriodEnd)
		// A Stripe notice converges the subscription while its cancel waits for
		// provider writes: Stripe still renews it, which is not a resume.
		events, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
		defer unsubscribe()
		job, err := fleet.Insert(t.Context(), subscriptionConvergeJob{PSPID: uuid.UUID(sub.PSPID), MerchantID: a.alpha.MerchantID().UUID(), Rail: "stripe", SubscriptionReference: remote},
			&river.InsertOpts{Queue: queueBilling})
		require.NoError(t, err)
		deadline := time.After(20 * time.Second)
	converged:
		for {
			select {
			case event := <-events:
				if event != nil && event.Job.ID == job.Job.ID {
					require.Equal(t, river.EventKindJobCompleted, event.Kind, "%+v", event.Job.Errors)
					break converged
				}
			case <-deadline:
				t.Fatal("the subscription's convergence did not finish")
			}
		}
		require.Equal(t, false, stripe.Subscription(remote)["cancel_at_period_end"], "Stripe has not heard of the cancel")
		kept := subscriptionState(t, a, sub.ID, "active")
		require.True(t, kept.CancelAtPeriodEnd)
		require.Equal(t, billing.EndReasonUser, *kept.EndReason, "the member's cancel stands")
	})
	t.Run("OR-J17-S12/a-resume-whose-transaction-began-first-still-follows-the-cancel-it-resumes", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t)
		stripe := accounts.accounts["sk_test_old"].core
		remote := *sub.RailSubscriptionID
		armDestructive(t, a, true)
		fleet := startFleet(t, a.world)
		path := "/v1/me/subscriptions/" + sub.ID.String()
		request := func(action string, body map[string]any) {
			t.Helper()
			status, raw := a.request(t, http.MethodPost, path+"/"+action, a.aliceToken, body)
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		cancel := func() { request("cancel", map[string]any{}) }
		atStripe := func(want bool, why string) {
			t.Helper()
			eventually(t, func() bool { return stripe.Subscription(remote)["cancel_at_period_end"] == want }, 20*time.Second, 20*time.Millisecond, why)
		}
		cancel()
		atStripe(true, "the first cancel reaches Stripe")
		// A resume begins its transaction and stops before it locks the row.
		stopped, release := make(chan struct{}), make(chan struct{})
		var stop, open sync.Once
		t.Cleanup(failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
			if site.Point != failpoint.BeforeLock || site.Kind != subscriptions.ResumeFailpointKind || site.Subscription != sub.ID.UUID() {
				return nil
			}
			first := false
			stop.Do(func() { first = true; close(stopped) })
			if first {
				<-release
			}
			return nil
		}))
		t.Cleanup(func() { open.Do(func() { close(release) }) })
		// The resume stays open until a worker sends the second cancel to
		// Stripe: past the shared client's 5 s, which would time that worker.
		patient := *a.server.Client()
		patient.Timeout = time.Minute
		type answer struct {
			status int
			raw    []byte
			err    error
		}
		late := make(chan answer, 1)
		go func() {
			status, raw, err := a.doWith(t.Context(), &patient, http.MethodPost, path+"/resume", a.aliceToken, map[string]any{})
			late <- answer{status, raw, err}
		}()
		select {
		case <-stopped:
		case <-time.After(20 * time.Second):
			t.Fatal("the resume never began")
		}
		// Meanwhile the member resumes and cancels again; that cancel is in
		// flight at Stripe.
		a.clock.Advance(time.Second)
		request("resume", map[string]any{})
		atStripe(false, "the second resume reaches Stripe")
		held := stripe.Hold(func(r *http.Request) bool {
			return r.Method == http.MethodPost && r.URL.Path == "/v1/subscriptions/"+remote
		}, stripemock.HoldCommit)
		t.Cleanup(held.Release)
		a.clock.Advance(time.Second)
		cancel()
		select {
		case <-held.Arrived():
		case <-time.After(20 * time.Second):
			t.Fatal("the second cancel never reached Stripe")
		}
		// The stopped resume now takes the row and resumes that cancel: it was
		// committed last, so it reaches Stripe last.
		open.Do(func() { close(release) })
		select {
		case got := <-late:
			require.NoError(t, got.err)
			require.Equal(t, http.StatusOK, got.status, string(got.raw))
		case <-time.After(20 * time.Second):
			t.Fatal("the stopped resume never finished")
		}
		subscriptionState(t, a, sub.ID, "active")
		held.Release()
		atStripe(true, "the cancel in flight lands")
		a.clock.Advance(2 * time.Minute)
		operations := pgx.Identifier{a.schema, "actions"}.Sanitize()
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			var unsettled int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+operations+" WHERE merchant_id = $1 AND subscription_id = $2"+
				" AND intent_type IN ('provider_cancel', 'stripe_resume_subscription') AND status NOT IN ('succeeded', 'superseded')",
				a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&unsettled))
			return unsettled == 0
		}, 20*time.Second, 100*time.Millisecond, "every Stripe cancel and resume of the subscription settles")
		require.Equal(t, false, stripe.Subscription(remote)["cancel_at_period_end"], "Stripe ends resumed, as the member last asked")
		subscriptionState(t, a, sub.ID, "active")
	})
	t.Run("OR-J17-S25/a-staff-cancel-runs-on-the-lifecycle-it-was-decided-on", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		path := "/v1/me/subscriptions/" + sub.ID.String()
		paused, resume := make(chan struct{}), make(chan struct{})
		var pause sync.Once
		t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.BeforeLock && site.Kind == "cancel_subscription" && site.Subscription == sub.ID.UUID() {
				pause.Do(func() {
					close(paused)
					<-resume
				})
			}
			return nil
		}))
		var once sync.Once
		release := func() { once.Do(func() { close(resume) }) }
		t.Cleanup(release)
		staff := make(chan error, 1)
		go func() {
			_, err := a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "support request"})
			staff <- err
		}()
		select {
		case <-paused:
		case <-time.After(30 * time.Second):
			t.Fatal("the staff cancel never reached its run")
		}
		// Between the staff member's read and the cancel's run, the customer
		// cancels and resumes: two decisions, and the lifecycle staff saw.
		status, raw := a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		status, raw = a.request(t, http.MethodPost, path+"/resume", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		resumed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, resumed.Status)
		sameInstant(t, *sub.CurrentPeriodEndsAt, *resumed.CurrentPeriodEndsAt)
		require.Nil(t, resumed.CanceledAt)
		release()
		require.NoError(t, <-staff, "the cancel acts on the lifecycle staff saw, not on a count of decisions")
		canceled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, canceled.Status)
		require.True(t, canceled.CancelAtPeriodEnd)
		require.NotNil(t, canceled.EndReason)
		require.EqualValues(t, "merchant", *canceled.EndReason)
	})
	t.Run("OR-J17-S22/a-customers-cancel-of-a-past-due-stripe-subscription-ends-it-at-stripe-and-is-not-resumable", func(t *testing.T) {
		tw, sub, remote, end, _ := pastDueStripeMember(t)
		path := "/v1/me/subscriptions/" + sub.String()
		status, raw := tw.request(t, http.MethodPost, path+"/cancel", tw.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var canceled billing.Subscription
		require.NoError(t, json.Unmarshal(raw, &canceled))
		require.Equal(t, billing.SubscriptionEnded, canceled.Status)
		require.False(t, canceled.Resumable, "Stripe ends a subscription that is not paid up: nothing is left to resume")
		require.Equal(t, billing.CancelModeDestructive, canceled.CancelMode)
		require.NotNil(t, canceled.EndedAt)
		require.True(t, canceled.EndedAt.Equal(end), "access runs to the period end: %s", canceled.EndedAt)
		refused := func(why string) {
			t.Helper()
			status, raw := tw.request(t, http.MethodPost, path+"/resume", tw.aliceToken, map[string]any{})
			require.Equal(t, http.StatusBadRequest, status, "%s: %s", why, raw)
			require.Contains(t, string(raw), string(billing.CodeInvalidParam), why)
			require.Contains(t, string(raw), "subscription can no longer be resumed", why)
			_, err := invoke[*billing.Subscription](t.Context(), tw.alpha, "ResumeSubscription", sub)
			requireCode(t, err, billing.CodeInvalidParam)
			current, err := tw.alpha.Subscriptions().Get(t.Context(), sub)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionEnded, current.Status, why)
			require.False(t, current.Resumable, why)
			require.Equal(t, billing.CancelModeDestructive, current.CancelMode, why)
		}
		// Refused before Stripe hears of the cancel and after Stripe ended it.
		refused("before the end reaches Stripe")
		endedAtStripe(t, tw, remote)
		refused("once Stripe ended it")
		var resumes int
		require.NoError(t, tw.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{tw.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'stripe_resume_subscription'", tw.alpha.MerchantID().UUID(), sub.UUID()).Scan(&resumes))
		require.Zero(t, resumes, "a refused resume commits nothing")
		for _, sample := range []struct {
			at      time.Time
			allowed bool
		}{{tw.clock.Now(), true}, {end.Add(-time.Minute), true}, {end.Add(time.Minute), false}} {
			access, err := tw.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customerOf(tw.alice), Entitlements: []string{"member:basic"}, At: sample.at})
			require.NoError(t, err)
			require.Equal(t, sample.allowed, access.Entitlements["member:basic"], "access runs to the period end, at %s", sample.at)
		}
	})
	t.Run("OR-J17-S23/a-stripe-cancel-that-finds-the-subscription-delinquent-makes-it-final-before-ending-it", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t)
		stripe := accounts.accounts["sk_test_old"].core
		remote := *sub.RailSubscriptionID
		armDestructive(t, a, true)
		fleet := startFleet(t, a.world)
		// Stripe failed a payment OpenRails has not heard of: the row is active.
		stripe.SetSubscriptionStatus(remote, "past_due", true)
		path := "/v1/me/subscriptions/" + sub.ID.String()
		status, raw := a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var canceled billing.Subscription
		require.NoError(t, json.Unmarshal(raw, &canceled))
		require.True(t, canceled.Resumable, "decided on what OpenRails knew: paid up")
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return stripe.Subscription(remote)["status"] == "canceled"
		}, 20*time.Second, 100*time.Millisecond, "the cancel finds it delinquent at Stripe and ends it")
		writes := stripe.Mutations("")
		require.Len(t, writes, 1, "%+v", writes)
		require.Equal(t, http.MethodDelete, writes[0].Method)
		require.Equal(t, "/v1/subscriptions/"+remote, writes[0].Path)
		// The cancel was made final before Stripe ended it.
		current := subscriptionState(t, a, sub.ID, "ended")
		require.False(t, current.Resumable)
		require.Equal(t, billing.CancelModeDestructive, current.CancelMode)
		status, raw = a.request(t, http.MethodPost, path+"/resume", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), "subscription can no longer be resumed")
		subscriptionState(t, a, sub.ID, "ended")
		var resumes int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'stripe_resume_subscription'", a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&resumes))
		require.Zero(t, resumes, "a refused resume commits nothing")
		require.Len(t, stripe.Mutations(""), 1)
	})
}
