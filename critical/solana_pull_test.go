//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
	"github.com/open-rails/openrails/internal/solanafake"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// pullMargin is how long after its period end a Solana pull is due: the
// chain's clock may lag ours.
const pullMargin = time.Minute

// operationJobs are the provider operations' River wakes in states.
func operationJobs(t *testing.T, fleet *river.Client[pgx.Tx], states ...rivertype.JobState) []*rivertype.JobRow {
	t.Helper()
	params := river.NewJobListParams().Kinds("openrails.provider_operation")
	if len(states) > 0 {
		params = params.States(states...)
	}
	jobs, err := fleet.JobList(t.Context(), params)
	require.NoError(t, err)
	return jobs.Jobs
}

// settleOperations waits until no provider operation is being worked; on
// failure it shows what each operation's job was doing.
func settleOperations(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	if await(func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 20*time.Millisecond) {
		return
	}
	for _, job := range operationJobs(t, fleet) {
		t.Logf("provider operation job %d: %s, attempt %d, scheduled %s from now, %s", job.ID, job.State, job.Attempt, job.ScheduledAt.Sub(riverNow(fleet)).Round(time.Millisecond), job.EncodedArgs)
	}
	t.Fatal("provider operations still at work after 20s")
}

// runHeldWakes does at the worst moment what River's leader scheduler does on
// its own tick: it runs each wake River holds scheduled although due on its
// clock. Each run reads the clock and then waits at its first write until
// release, so a clock moved meanwhile is news to it. Only writes wait: the
// periodic jobs a clock move makes due read the table on the same workers.
func runHeldWakes(t *testing.T, w *world, fleet *river.Client[pgx.Tx]) (release func()) {
	t.Helper()
	var held []*rivertype.JobRow
	for _, job := range operationJobs(t, fleet, rivertype.JobStateScheduled) {
		if !job.ScheduledAt.After(riverNow(fleet)) {
			held = append(held, job)
		}
	}
	if len(held) == 0 {
		return func() {}
	}
	table := pgx.Identifier{w.schema, "actions"}.Sanitize()
	tx, err := w.pool.Begin(t.Context())
	require.NoError(t, err)
	release = func() { _ = tx.Rollback(context.Background()) }
	t.Cleanup(release)
	_, err = tx.Exec(t.Context(), "LOCK TABLE "+table+" IN SHARE MODE")
	require.NoError(t, err)
	for _, job := range held {
		_, err := fleet.JobRetry(t.Context(), job.ID)
		require.NoError(t, err)
	}
	// A wake's first write is PrepareDispatch's recovery of a lost lease.
	eventually(t, func() bool {
		var waiting int
		err := w.pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%' AND query LIKE '%executor lease expired; verify before retry%'", w.schema+".actions").Scan(&waiting)
		return err == nil && waiting >= len(held)
	}, 20*time.Second, 20*time.Millisecond, "each held wake runs and reaches its first write")
	return release
}

// toNextRead moves the clock to the verifier's next read of the one pull
// whose outcome is unknown. Reads back off by the operation's age, so a fixed
// step may fall short of one.
func (s *solanaWorld) toNextRead(t *testing.T) {
	t.Helper()
	rows, err := s.pool.Query(t.Context(), "SELECT next_attempt_at FROM "+pgx.Identifier{s.schema, "actions"}.Sanitize()+
		" WHERE intent_type = 'solana_pull' AND status = 'unknown_needs_verify'")
	require.NoError(t, err)
	due, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	require.NoError(t, err)
	require.Len(t, due, 1, "one pull's outcome is unknown")
	if due[0].After(s.clock.Now()) {
		s.clock.advanceTo(due[0])
	}
}

func TestSolanaPulls(t *testing.T) {
	t.Run("OR-J37-S60/a-due-pull-runs-as-the-operation-its-period-scheduled", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		fleet := startFleet(t, s.world)
		require.NotEmpty(t, operationJobs(t, fleet), "enrollment schedules the next period's pull with its own wake")
		settleOperations(t, fleet)
		sends := s.wire.sends()
		s.clock.advanceTo(due)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, sends, s.wire.sends(), "at the period end the chain's clock may not have reached it: the pull waits its margin")
		s.clock.Advance(pullMargin)
		landedAt := s.clock.Now()
		wakeOperations(t, fleet)
		s.renewed(t, sub, landedAt.Add(168*time.Hour))
		require.Equal(t, sends+1, s.wire.sends())
		settleOperations(t, fleet)
		require.NotEmpty(t, operationJobs(t, fleet, rivertype.JobStateScheduled), "the renewal schedules the next period's pull")
	})
	t.Run("OR-J37-S61/a-pull-the-chain-refuses-before-its-period-end-is-retried-not-taken-as-paid", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		// The chain's clock runs 90 seconds behind ours, past the margin.
		s.node.SetClock(func() time.Time { return s.clock.Now().Add(-90 * time.Second) })
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		s.clock.advanceTo(due.Add(pullMargin))
		sends := s.wire.sends()
		wakeOperations(t, fleet)
		eventually(t, func() bool { return s.wire.sends() > sends }, 20*time.Second, 20*time.Millisecond, "the pull is sent on time and the chain refuses it")
		settleOperations(t, fleet)
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "a pull refused before the chain's period end is no evidence the period was paid")
		unbooked, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), s.alpha, "ListIncidents", billing.IncidentListParams{Type: incidents.LedgerUnbooked})
		require.NoError(t, err)
		require.Empty(t, unbooked.Items)
		s.clock.Advance(2 * time.Minute)
		landedAt := s.clock.Now().Add(-90 * time.Second)
		wakeOperations(t, fleet)
		s.renewed(t, sub, landedAt.Add(168*time.Hour))
	})
	t.Run("OR-J37-S07/retried-pull-keeps-its-backoff-then-renews-once", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		// The node cannot hand out a blockhash: the pull fails before anything
		// is signed, a clean retryable failure.
		s.wire.refuse("getLatestBlockhash")
		sends := s.wire.sends()
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		s.clock.advanceTo(due.Add(pullMargin))
		wakeOperations(t, fleet)
		eventually(t, func() bool { return s.wire.count("getLatestBlockhash") > 0 }, 20*time.Second, 20*time.Millisecond, "the due pull must actually be attempted")
		settleOperations(t, fleet)
		attempted := s.wire.count("getLatestBlockhash")
		require.Equal(t, sends, s.wire.sends(), "nothing was signed or sent")
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, attempted, s.wire.count("getLatestBlockhash"), "another wake does not retry the pull ahead of its backoff")
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		sameInstant(t, due, *current.CurrentPeriodEndsAt)
		require.Equal(t, billing.SubscriptionActive, current.Status)

		s.wire.refuse("")
		s.clock.Advance(3 * time.Minute)
		wakeOperations(t, fleet)
		eventually(t, func() bool {
			current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodEndsAt.After(due)
		}, 20*time.Second, 20*time.Millisecond, "the retried pull renews the period")
		settleOperations(t, fleet)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 2, "the subscribe payment and exactly one renewal")
		require.Equal(t, sends+1, s.wire.sends())
		require.EqualValues(t, 20_000_000, s.node.Balance(s.treasury.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)))
	})
	t.Run("OR-J37-S62/a-dropped-pull-is-signed-again-only-once-it-provably-never-landed", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		// The leader drops the period's pull: the node acknowledges it and it
		// never lands.
		s.node.Drop(1)
		sends := s.wire.sends()
		s.clock.advanceTo(due.Add(pullMargin))
		wakeOperations(t, fleet)
		eventually(t, func() bool { return s.wire.sends() > sends }, 20*time.Second, 20*time.Millisecond, "the due pull is signed and sent")
		// The cluster moves past the last block height that could include it.
		s.node.AdvanceBlocks(200)
		settleOperations(t, fleet)
		require.Equal(t, sends+1, s.wire.sends(), "an unseen pull is not re-sent before its expiry is proven")
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "a dropped pull is no subscriber decline")
		sameInstant(t, due, *current.CurrentPeriodEndsAt)

		// The verifier proves it never landed: finalized past its last valid
		// height, unknown to a history search. That proof sends nothing.
		s.clock.Advance(2 * time.Minute)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, sends+1, s.wire.sends())

		// The next attempt signs the pull again; it lands once.
		s.clock.Advance(5 * time.Minute)
		landedAt := s.clock.Now()
		wakeOperations(t, fleet)
		s.renewed(t, sub, landedAt.Add(168*time.Hour))
		require.Equal(t, sends+2, s.wire.sends())
		settleOperations(t, fleet)
		s.clock.Advance(5 * time.Minute)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, sends+2, s.wire.sends(), "a pull that landed is never repeated")
		s.renewed(t, sub, landedAt.Add(168*time.Hour))
	})
	t.Run("OR-J37-S72/a-pull-confirmed-and-not-finalized-books-nothing-and-is-not-signed-again", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		s.node.WithholdFinality(1)
		sends := s.wire.sends()
		s.clock.advanceTo(due.Add(pullMargin))
		landedAt := s.clock.Now()
		wakeOperations(t, fleet)
		eventually(t, func() bool { return s.wire.sends() > sends }, 20*time.Second, 20*time.Millisecond, "the due pull is signed and sent")
		pull := s.wire.lastSignature()
		// The pull is confirmed: the run ends with its settlement pending.
		settleOperations(t, fleet)
		s.pending(t, fleet, sub, due, pull, sends+1)
		// The chain moves past its last valid height while it is still only
		// confirmed: a confirmed signature has landed.
		s.node.AdvanceBlocks(200)
		s.pending(t, fleet, sub, due, pull, sends+1)

		s.node.Finalize(pull)
		s.toNextRead(t)
		wakeOperations(t, fleet)
		s.renewed(t, sub, landedAt.Add(168*time.Hour))
		settleOperations(t, fleet)
		s.clock.Advance(time.Hour)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, sends+1, s.wire.sends(), "the finalized pull is booked once and never repeated")
		s.renewed(t, sub, landedAt.Add(168*time.Hour))
	})
	t.Run("OR-J37-S74/a-confirmed-pull-its-fork-drops-books-nothing-and-is-signed-again-only-after-its-blockhash-expires", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		s.node.WithholdFinality(1)
		sends := s.wire.sends()
		s.clock.advanceTo(due.Add(pullMargin))
		wakeOperations(t, fleet)
		eventually(t, func() bool { return s.wire.sends() > sends }, 20*time.Second, 20*time.Millisecond, "the due pull is signed and sent")
		pull := s.wire.lastSignature()
		settleOperations(t, fleet)
		s.pending(t, fleet, sub, due, pull, sends+1)

		// The fork that held it is dropped while its blockhash can still land.
		s.node.Abandon(pull)
		s.pending(t, fleet, sub, due, pull, sends+1)

		// Past its last valid height the chain proves it never landed: it is
		// signed again, once, and lands.
		s.node.AdvanceBlocks(200)
		s.toNextRead(t)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Equal(t, sends+1, s.wire.sends(), "the proof that it never landed sends nothing")
		s.clock.Advance(time.Hour)
		landedAt := s.clock.Now()
		wakeOperations(t, fleet)
		eventually(t, func() bool { return s.wire.sends() == sends+2 }, 20*time.Second, 20*time.Millisecond, "the proven-unlanded pull is signed again")
		eventually(t, func() bool {
			current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodEndsAt.After(due)
		}, 20*time.Second, 20*time.Millisecond, "the second pull renews the period")
		settleOperations(t, fleet)
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.False(t, current.CurrentPeriodEndsAt.Before(landedAt.Add(168*time.Hour)))
		require.Equal(t, sends+2, s.wire.sends())
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 2, "the subscribe payment and exactly one renewal")
		require.EqualValues(t, 20_000_000, s.node.Balance(s.treasury.PublicKey(), solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)))
	})
	t.Run("OR-J37-S87/an-unresolved-pull-is-read-again-on-the-ladder-from-its-send-not-its-creation", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		// Enrollment created the pull a period before it is due.
		s.node.WithholdFinality(1)
		sends := s.wire.sends()
		s.clock.advanceTo(due.Add(pullMargin))
		wakeOperations(t, fleet)
		eventually(t, func() bool { return s.wire.sends() > sends }, 20*time.Second, 20*time.Millisecond, "the due pull is signed and sent")
		pull := s.wire.lastSignature()
		settleOperations(t, fleet)
		// It stays confirmed, not finalized. Each read backs off by its age
		// from the send, minutes here; from its creation a period back, every
		// read after the first would wait the two-hour cap.
		for range 2 {
			reads := s.wire.readCount(pull)
			s.clock.Advance(10 * time.Minute)
			wakeOperations(t, fleet)
			eventually(t, func() bool { return s.wire.readCount(pull) > reads }, 20*time.Second, 20*time.Millisecond, "the verifier reads the pull again within ten minutes")
			settleOperations(t, fleet)
		}
		require.Equal(t, sends+1, s.wire.sends(), "an unresolved pull is never signed again")
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		sameInstant(t, due, *current.CurrentPeriodEndsAt, "a pull not finalized extends nothing")
	})
	t.Run("OR-J37-S90/a-refused-pull-final-only-after-its-send-is-dunned-from-its-receipt-not-signed-again", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		usdc := solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		// The wallet is empty when the pull is due, and the chain finalizes
		// its refusal only after the cranker's first read of it.
		s.node.Fund(s.payer.PublicKey(), usdc, 0)
		s.node.WithholdFinality(1)
		sends := s.wire.sends()
		s.clock.advanceTo(due.Add(pullMargin))
		wakeOperations(t, fleet)
		eventually(t, func() bool { return s.wire.sends() > sends }, 20*time.Second, 20*time.Millisecond, "the due pull is signed and sent")
		pull := s.wire.lastSignature()
		settleOperations(t, fleet)
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "a refusal not yet final is no decline")

		s.node.Finalize(pull)
		s.toNextRead(t)
		wakeOperations(t, fleet)
		dunned := subscriptionState(t, s.authorityWorld, sub.ID, "past_due")
		require.NotNil(t, dunned.Dunning)
		require.NotNil(t, dunned.Dunning.InvoiceID, "the case is on the renewal invoice")
		settleOperations(t, fleet)
		require.Equal(t, sends+1, s.wire.sends(), "the final refusal is the decline: nothing is signed again before the case's retry")
		c := mustInvoiceCase(t, s.world, dunned.Dunning.InvoiceID.UUID())
		require.Equal(t, 1, *c.declines)
		require.NotNil(t, c.next, "the case retries on its schedule")
	})
	t.Run("OR-J37-S09/low-cranker-gas-after-a-signed-pull-is-an-incident-until-funded", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		cranker := s.cranker.PublicKey().String()
		lowGas := func() []billing.Incident {
			var open []billing.Incident
			for _, f := range incidentsOf(t, s.alpha, incidents.SolanaCranker, incidents.CrankerLowGas, "") {
				if strings.HasSuffix(f.ItemKey, ":"+cranker) {
					open = append(open, f)
				}
			}
			return open
		}
		fleet := startFleet(t, s.world)
		renew := func() {
			t.Helper()
			settleOperations(t, fleet)
			current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			due := *current.CurrentPeriodEndsAt
			s.clock.advanceTo(due.Add(pullMargin))
			wakeOperations(t, fleet)
			eventually(t, func() bool {
				renewed, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && renewed.CurrentPeriodEndsAt.After(due)
			}, 20*time.Second, 20*time.Millisecond, "the scheduled pull signs and lands")
			settleOperations(t, fleet)
		}

		s.node.SetSOLBalance(s.cranker.PublicKey(), 1_000)
		renew()
		require.Len(t, lowGas(), 1, "a pull signed with a low cranker raises its incident")
		require.Equal(t, "high", lowGas()[0].Severity)

		s.node.SetSOLBalance(s.cranker.PublicKey(), 10_000_000_000)
		renew()
		require.Empty(t, lowGas(), "the next signed pull finds it funded and resolves it")
	})
	t.Run("OR-J37-S83/a-renewal-is-pulled-once-from-the-subscription-and-its-prices-plan", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		// The subscription is its chain record: its program account and wallet;
		// its plan, owner and treasury are its price's Solana plan.
		var pda, wallet, plan, owner, treasury string
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT s.rail_subscription_id, s.rail_state ->> 'subscriber_wallet', b.plan_pda, b.configuration ->> 'merchant_address', b.configuration ->> 'treasury' FROM "+
			pgx.Identifier{s.schema, "subscriptions"}.Sanitize()+" s JOIN "+pgx.Identifier{s.schema, "price_psp_bindings"}.Sanitize()+
			" b ON b.merchant_id = s.merchant_id AND b.price_id = s.price_id AND b.psp_id = s.psp_id WHERE s.id = $1", sub.ID.UUID()).Scan(&pda, &wallet, &plan, &owner, &treasury))
		require.Equal(t, s.payer.PublicKey().String(), wallet)
		require.Equal(t, s.cranker.PublicKey().String(), owner)
		require.Equal(t, s.treasury.PublicKey().String(), treasury)
		derived, _, err := subscriptions.DeriveSubscriptionPDA(solanago.MustPublicKeyFromBase58(plan), s.payer.PublicKey())
		require.NoError(t, err)
		require.Equal(t, derived.String(), pda)

		due := *sub.CurrentPeriodEndsAt
		s.clock.advanceTo(due.Add(pullMargin))
		sends := s.wire.sends()
		fleet := startFleet(t, s.world)
		// Two wakes of the period's pull run at once.
		for _, job := range operationJobs(t, fleet) {
			_, err := fleet.Insert(t.Context(), replayedOperation{Payload: job.EncodedArgs}, &river.InsertOpts{Queue: queueBilling})
			require.NoError(t, err)
		}
		wakeOperations(t, fleet)
		s.renewed(t, sub, due.Add(pullMargin).Add(168*time.Hour))
		settleOperations(t, fleet)
		require.Equal(t, sends+1, s.wire.sends(), "one pull for the period")
		operations := pgx.Identifier{s.schema, "actions"}.Sanitize()
		var frozenPlan, frozenOwner string
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT payload -> 'agreement' -> 'row' ->> 'plan_pda', payload -> 'agreement' -> 'row' ->> 'merchant_address' FROM "+operations+
			" WHERE intent_type = 'solana_pull' AND status = 'succeeded'").Scan(&frozenPlan, &frozenOwner))
		require.Equal(t, plan, frozenPlan, "the pull froze its price's plan")
		require.Equal(t, owner, frozenOwner)
		var next string
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT idempotency_key FROM "+operations+" WHERE intent_type = 'solana_pull' AND status = 'pending'").Scan(&next))
		require.Equal(t, fmt.Sprintf("solana_pull:%s:%d", sub.ID.UUID(), due.Add(pullMargin).Add(168*time.Hour).Unix()), next, "the next pull is the subscription's, due at its period end")
	})
	t.Run("OR-J37-S84/a-plan-whose-owner-no-listed-cranker-holds-waits-on-its-incident-unpulled", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		// The key that owns the plan is no listed cranker's: rotated away.
		rotated := solanago.NewWallet().PublicKey().String()
		tag, err := s.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{s.schema, "price_psp_bindings"}.Sanitize()+
			" SET configuration = jsonb_set(configuration, '{merchant_address}', to_jsonb($1::text)) WHERE rail = 'solana'", rotated)
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
		due := *sub.CurrentPeriodEndsAt
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		sends := s.wire.sends()
		s.clock.advanceTo(due.Add(pullMargin))
		wakeOperations(t, fleet)
		operations := pgx.Identifier{s.schema, "actions"}.Sanitize()
		eventually(t, func() bool {
			var blocked bool
			err := s.pool.QueryRow(t.Context(), "SELECT blocked_by IN (SELECT id FROM "+pgx.Identifier{s.schema, "incidents"}.Sanitize()+
				" WHERE type = 'hold.solana_plan_owner' AND subject = $1 AND state = 'open') FROM "+operations+" WHERE intent_type = 'solana_pull' AND status = 'pending'", rotated).Scan(&blocked)
			return err == nil && blocked
		}, 20*time.Second, 20*time.Millisecond, "the pull waits on the plan's owner")
		settleOperations(t, fleet)
		require.Equal(t, sends, s.wire.sends(), "nothing is signed for a plan no listed cranker owns")
		var severity string
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT severity FROM "+pgx.Identifier{s.schema, "incidents"}.Sanitize()+
			" WHERE type = 'hold.solana_plan_owner' AND subject = $1 AND state = 'open'", rotated).Scan(&severity))
		require.Equal(t, "high", severity)
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "a renewal no cranker can pull is no cancellation")
		sameInstant(t, due, *current.CurrentPeriodEndsAt)
		require.True(t, s.entitled(t, sub.CustomerID, "chain:paid"))
	})
	t.Run("OR-J37-S94/rotating-a-cranker-via-update-plan-lets-the-new-cranker-pull-and-refuses-the-retired-one", func(t *testing.T) {
		planOwner := solanago.NewWallet()
		s := newSolanaWorld(t, true, solanaFixtureOptions{planOwner: planOwner})
		cranker1 := s.cranker
		cranker2 := solanago.NewWallet()
		s.node.SetSOLBalance(cranker2.PublicKey(), 10_000_000_000)

		usdc := solanago.MustPublicKeyFromBase58(solanafake.DevnetUSDCMint)
		_, sub := s.subscribe(t)

		// Verify Plan PDA is owned by planOwner and whitelists cranker1 in Pullers[0].
		var planPDAStr, subPDAStr, storedOwner string
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT b.plan_pda, s.rail_subscription_id, b.configuration ->> 'merchant_address' FROM "+
			pgx.Identifier{s.schema, "subscriptions"}.Sanitize()+" s JOIN "+pgx.Identifier{s.schema, "price_psp_bindings"}.Sanitize()+
			" b ON b.merchant_id = s.merchant_id AND b.price_id = s.price_id AND b.psp_id = s.psp_id WHERE s.id = $1", sub.ID.UUID()).Scan(&planPDAStr, &subPDAStr, &storedOwner))
		require.Equal(t, planOwner.PublicKey().String(), storedOwner)
		planPDA := solanago.MustPublicKeyFromBase58(planPDAStr)
		subPDA := solanago.MustPublicKeyFromBase58(subPDAStr)
		rawPlan, ok := s.node.Account(planPDA)
		require.True(t, ok)
		onchainPlan, err := subscriptions.DecodePlanAccount(rawPlan)
		require.NoError(t, err)
		require.True(t, onchainPlan.Owner.Equals(planOwner.PublicKey()))
		require.Equal(t, [4]solanago.PublicKey{cranker1.PublicKey()}, onchainPlan.Pullers)

		rpcClient := solanaint.RPCClientFor(slog.Default(), solanaint.RPCClientConfig{Network: "devnet", PublicURL: s.node.URL(), ReadOnly: true})
		assertSignedBy := func(sigStr string, want, notWant solanago.PublicKey) {
			t.Helper()
			res, rerr := rpcClient.GetFinalizedTransaction(t.Context(), solanago.MustSignatureFromBase58(sigStr))
			require.NoError(t, rerr)
			require.NotNil(t, res)
			tx, terr := res.Transaction.GetTransaction()
			require.NoError(t, terr)
			require.True(t, tx.Message.IsSigner(want), "expected tx %s signed by %s", sigStr, want)
			require.False(t, tx.Message.IsSigner(notWant), "expected tx %s not signed by %s", sigStr, notWant)
		}

		// Renewal 1 is pulled by hot cranker1 (not Plan.Owner).
		fleet := startFleet(t, s.world)
		settleOperations(t, fleet)
		due1 := *sub.CurrentPeriodEndsAt
		s.clock.advanceTo(due1.Add(pullMargin))
		landed1 := s.clock.Now()
		wakeOperations(t, fleet)
		s.renewed(t, sub, landed1.Add(168*time.Hour))
		settleOperations(t, fleet)
		assertSignedBy(s.wire.lastSignature(), cranker1.PublicKey(), planOwner.PublicKey())
		require.EqualValues(t, 20_000_000, s.node.Balance(s.treasury.PublicKey(), usdc))

		// Rotate hot cranker from cranker1 to cranker2 and sync Pullers[4] via update_plan (signed by Plan.Owner).
		rt := internalengine.Graph(s.engine).Runtime
		rt.ReloadSolanaCrankers(billing.SolanaConfig{
			Owners:   []billing.SolanaCrankerConfig{{Mode: "local_keypair", PrivateKey: planOwner.PrivateKey.String()}},
			Crankers: []billing.SolanaCrankerConfig{{Mode: "local_keypair", PrivateKey: cranker2.PrivateKey.String()}},
		})
		synced, err := rt.SyncSolanaPlanPullers(t.Context(), s.alpha.MerchantID(), false)
		require.NoError(t, err)
		require.Len(t, synced, 1)
		require.True(t, synced[0].Changed)
		require.Equal(t, []string{cranker1.PublicKey().String()}, synced[0].Before)
		require.Equal(t, []string{cranker2.PublicKey().String()}, synced[0].After)
		require.NotEmpty(t, synced[0].Signature)
		assertSignedBy(synced[0].Signature, planOwner.PublicKey(), cranker2.PublicKey())

		rawPlan, ok = s.node.Account(planPDA)
		require.True(t, ok)
		rotatedPlan, err := subscriptions.DecodePlanAccount(rawPlan)
		require.NoError(t, err)
		require.Equal(t, [4]solanago.PublicKey{cranker2.PublicKey()}, rotatedPlan.Pullers)

		// Advance to renewal 2: retired cranker1 is refused on-chain (Unauthorized, Custom: 130).
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		due2 := *current.CurrentPeriodEndsAt
		s.clock.advanceTo(due2.Add(pullMargin))

		saPDA, _, err := subscriptions.DeriveSubscriptionAuthority(s.payer.PublicKey(), usdc)
		require.NoError(t, err)
		delegatorATA, _, err := subscriptions.DeriveATA(s.payer.PublicKey(), usdc, solanago.TokenProgramID)
		require.NoError(t, err)
		receiverATA, _, err := subscriptions.DeriveATA(s.treasury.PublicKey(), usdc, solanago.TokenProgramID)
		require.NoError(t, err)
		eventAuth, _, err := subscriptions.DeriveEventAuthority()
		require.NoError(t, err)
		retiredIx := subscriptions.BuildTransferSubscription(subscriptions.TransferSubscriptionParams{
			SubscriptionPDA:       subPDA,
			PlanPDA:               planPDA,
			SubscriptionAuthority: saPDA,
			DelegatorATA:          delegatorATA,
			ReceiverATA:           receiverATA,
			Caller:                cranker1.PublicKey(),
			Mint:                  usdc,
			TokenProgram:          solanago.TokenProgramID,
			EventAuthority:        eventAuth,
			Amount:                10_000_000,
			Delegator:             s.payer.PublicKey(),
		})
		retiredTx, err := solanago.NewTransaction([]solanago.Instruction{retiredIx}, solanago.Hash{1}, solanago.TransactionPayer(cranker1.PublicKey()))
		require.NoError(t, err)
		_, err = retiredTx.Sign(func(key solanago.PublicKey) *solanago.PrivateKey {
			if key.Equals(cranker1.PublicKey()) {
				return &cranker1.PrivateKey
			}
			return nil
		})
		require.NoError(t, err)
		retiredSig, err := s.node.Land(retiredTx, s.clock.Now())
		require.NoError(t, err)
		retiredRes, err := rpcClient.GetFinalizedTransaction(t.Context(), retiredSig)
		require.NoError(t, err)
		require.NotNil(t, retiredRes.Meta.Err, "retired cranker must be refused on-chain after update_plan")
		require.EqualValues(t, 20_000_000, s.node.Balance(s.treasury.PublicKey(), usdc), "retired cranker moves no funds")

		// Even with Plan.Owner removed from the worker (cold authority), new cranker2 pulls renewal 2 cleanly.
		rt.ReloadSolanaCrankers(billing.SolanaConfig{
			Crankers: []billing.SolanaCrankerConfig{{Mode: "local_keypair", PrivateKey: cranker2.PrivateKey.String()}},
		})
		landed2 := s.clock.Now()
		wantEnd2 := landed2.Add(168 * time.Hour)
		wakeOperations(t, fleet)
		eventually(t, func() bool {
			got, gerr := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return gerr == nil && got.CurrentPeriodEndsAt != nil && got.CurrentPeriodEndsAt.Equal(wantEnd2)
		}, 20*time.Second, 20*time.Millisecond, "the rotated cranker pulls renewal 2 and advances the period")
		settleOperations(t, fleet)
		assertSignedBy(s.wire.lastSignature(), cranker2.PublicKey(), planOwner.PublicKey())
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 3, "subscribe + renewal 1 (cranker1) + renewal 2 (cranker2)")
		require.EqualValues(t, 30_000_000, s.node.Balance(s.treasury.PublicKey(), usdc))
	})
}

// pending runs three verifier passes over a pull that is not finalized and
// proves each read the chain and changed nothing: no booking, no extension,
// no further send. Each pass starts at the pull's next read with River
// running, as its scheduler may, any wake it held although due, across the
// clock's move.
func (s *solanaWorld) pending(t *testing.T, fleet *river.Client[pgx.Tx], sub *billing.Subscription, due time.Time, pull string, sends int) {
	t.Helper()
	for range 3 {
		reads := s.wire.readCount(pull)
		s.toNextRead(t)
		release := runHeldWakes(t, s.world, fleet)
		s.clock.Advance(time.Hour)
		wakeOperations(t, fleet)
		release()
		eventually(t, func() bool { return s.wire.readCount(pull) > reads }, 20*time.Second, 20*time.Millisecond, "the verifier reads the pull again")
		settleOperations(t, fleet)
		require.Equal(t, sends, s.wire.sends(), "a pull not proven unlanded is never signed again")
		current, err := s.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status)
		sameInstant(t, due, *current.CurrentPeriodEndsAt, "a pull not finalized extends nothing")
		payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), s.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
		require.NoError(t, err)
		require.Len(t, payments.Items, 1, "a pull not finalized books nothing")
	}
}
