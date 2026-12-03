//go:build integration

package critical_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// replicaFinding is the merchant's life.replica_set finding: its severity and
// whether it is open; "" when it has none.
func replicaFinding(t *testing.T, w *world, merchant billing.MerchantID) (severity string, open bool) {
	t.Helper()
	var resolved *time.Time
	err := w.pool.QueryRow(t.Context(), "SELECT severity, resolved_at FROM "+pgx.Identifier{w.schema, "operator_findings"}.Sanitize()+
		" WHERE merchant_id = $1 AND finding_type = 'life.replica_set' ORDER BY created_at DESC LIMIT 1", merchant.UUID()).Scan(&severity, &resolved)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false
	}
	require.NoError(t, err)
	return severity, resolved == nil
}

// checkReplicaSet runs the replica set's pass once, on whichever replica
// takes it.
func checkReplicaSet(t *testing.T, s *replicaSet) {
	t.Helper()
	job, err := s.replicas[0].river.Insert(t.Context(), registeredJob{KindName: "openrails.replica_set"}, &river.InsertOpts{Queue: queueBilling})
	require.NoError(t, err)
	require.Equal(t, rivertype.JobStateCompleted, s.awaitFinal(t, job.Job.ID).State)
}

// passOnEveryReplica queues the billing pass from every replica at once and
// waits for it and the work it queued: one pass, however many queue it.
func passOnEveryReplica(t *testing.T, s *replicaSet) {
	t.Helper()
	ids := make([]int64, len(s.replicas))
	errs := make([]error, len(s.replicas))
	s.atOnce(t, func(i int, r *replica) {
		res, err := r.river.Insert(context.Background(), billingPass{}, nil)
		if err == nil {
			ids[i] = res.Job.ID
		}
		errs[i] = err
	})
	require.NoError(t, errors.Join(errs...))
	for _, id := range ids {
		require.Equal(t, ids[0], id, "one pass, however many replicas queue it")
	}
	require.Equal(t, rivertype.JobStateCompleted, s.awaitFinal(t, ids[0]).State)
	s.settle(t, "openrails.merchant_due", "openrails.provider_operation")
}

// replicaProbe is the openrails_replicas probe of e.
func replicaProbe(t *testing.T, e *openrails.Engine) func(context.Context) error {
	t.Helper()
	for _, p := range e.Probes() {
		if p.Name == "openrails_replicas" {
			return p.Check
		}
	}
	t.Fatal("no openrails_replicas probe")
	return nil
}

// otherRedis is the critical Redis's next database: another Redis to the
// replicas, as a host pointed at its own would be.
func otherRedis(t *testing.T) redis.UniversalClient {
	t.Helper()
	options, err := redis.ParseURL(os.Getenv("OPENRAILS_CRITICAL_REDIS_URL"))
	require.NoError(t, err)
	options.DB = (options.DB + 1) % 16
	client := redis.NewClient(options)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Ping(t.Context()).Err())
	return client
}

func TestReplicaSet(t *testing.T) {
	t.Run("OR-J04-S102/replicas-share-one-queue-the-periodic-billing-pass-runs-once-and-host-jobs-stay-in-each-host", func(t *testing.T) {
		w := newWorld(t)
		set := newReplicaSet(t, w, 3, nil)
		set.start(t, false)
		const kind = "openrails.billing_pass"
		require.Eventually(t, func() bool {
			for _, job := range set.jobs(t, kind) {
				if job.State == rivertype.JobStateCompleted {
					return true
				}
			}
			return false
		}, time.Minute, 100*time.Millisecond, "the one leader queues the billing pass at once and a replica runs it")
		require.Never(t, func() bool { return len(set.jobs(t, kind)) > 1 }, 5*time.Second, 100*time.Millisecond, "no other replica queues one")
		var leaders int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema + "_river", "river_leader"}.Sanitize()).Scan(&leaders))
		require.Equal(t, 1, leaders, "one leader for every replica")

		// Each host's own jobs run in its own River; neither queue holds the
		// other's kinds.
		for _, r := range set.replicas {
			job, err := r.host.Insert(t.Context(), hostChore{}, &river.InsertOpts{Queue: "host"})
			require.NoError(t, err)
			select {
			case id := <-r.chores.ran:
				require.Equal(t, job.Job.ID, id)
			case <-time.After(30 * time.Second):
				t.Fatal("a host's own job did not run in its own River")
			}
			var foreign int
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{r.hostSchema, "river_job"}.Sanitize()+" WHERE kind LIKE 'openrails.%'").Scan(&foreign))
			require.Zero(t, foreign, "no OpenRails job in a host's River")
		}
		var hostJobs int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+" WHERE kind = 'critical.host_chore'").Scan(&hostJobs))
		require.Zero(t, hostJobs, "no host job in OpenRails' queue")

		var registered int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "replicas"}.Sanitize()).Scan(&registered))
		require.Equal(t, 3, registered, "every replica registers")
		for _, r := range set.replicas {
			require.NoError(t, replicaProbe(t, r.engine)(t.Context()), "the replicas agree")
		}
	})

	t.Run("OR-J04-S103/a-due-renewal-queued-by-every-replica-is-charged-once", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		set := newReplicaSet(t, a.world, 3, nil)
		set.start(t, true)
		advanceTo(a.world, nextHour(due))
		passOnEveryReplica(t, set)
		renewalSettled(t, a, p, sub, due)
	})

	t.Run("OR-J04-S104/a-provider-write-woken-on-every-replica-at-once-is-sent-once", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		bought := stripeWritesByKey(p.core)
		set := newReplicaSet(t, a.world, 3, nil)
		set.start(t, true)
		advanceTo(a.world, nextHour(due))
		passOnEveryReplica(t, set)
		operations := set.jobs(t, "openrails.provider_operation")
		require.NotEmpty(t, operations, "the renewal is a provider operation")
		// Every replica's workers are free and each is handed the operation
		// again, together.
		for _, op := range operations {
			errs := make([]error, len(set.replicas))
			set.atOnce(t, func(i int, r *replica) {
				_, errs[i] = r.river.Insert(context.Background(), replayedOperation{Payload: op.EncodedArgs}, &river.InsertOpts{Queue: queueBilling})
			})
			require.NoError(t, errors.Join(errs...))
		}
		set.settle(t, "openrails.provider_operation")
		renewalSettled(t, a, p, sub, due)
		for key, n := range stripeWritesByKey(p.core) {
			require.LessOrEqual(t, n-bought[key], 1, "Stripe write %s sent once", key)
		}
	})

	t.Run("OR-J04-S105/a-webhook-delivered-to-every-replica-is-applied-once", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		set := newReplicaSet(t, tw.world, 3, nil)
		set.mount(t, openrails.Routes{Auth: tw.auth.Authenticator()})
		set.start(t, true)
		set.atOnce(t, func(_ int, r *replica) {
			nmiNotice(t, r.url, "evt_every_replica", "recurring.subscription.add", map[string]any{"subscription_id": "sub_every_replica"})
		})
		set.settle(t, kindConverge, kindPlace)
		var ops, rows int
		require.NoError(t, tw.pool.QueryRow(t.Context(), "SELECT count(DISTINCT op), count(*) FROM "+pgx.Identifier{tw.schema, "webhook_events"}.Sanitize()+
			" WHERE event_id LIKE '%evt_every_replica%'").Scan(&ops, &rows))
		require.NotZero(t, rows, "the event was taken")
		require.Equal(t, ops, rows, "once per step, however many replicas it reached")
		require.Len(t, tw.orphans(t), 1, "applied once")
	})

	t.Run("OR-J04-S106/a-replica-declaring-a-merchant-differently-raises-the-finding-and-sends-no-provider-write", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		set := newReplicaSet(t, a.world, 2, func(_ int, cfg *openrails.Config, _ *openrails.Deps) {
			alpha := cfgMerchant(*cfg, "alpha")
			alpha.DisplayName = "Alpha, declared by another host"
			setCfgMerchant(cfg, "alpha", alpha)
		})
		set.start(t, true)
		posture := func(m billing.MerchantID) controls.Posture {
			return controls.View{DB: worldDB(t, a.world)}.Posture(t.Context(), m.UUID())
		}
		require.False(t, posture(a.alpha.MerchantID()).ReadOnly(), "a difference younger than a rolling deploy holds nothing")
		backdateReplicas(t, a.world, 10*time.Minute)
		p0 := posture(a.alpha.MerchantID())
		require.True(t, p0.ReadOnly())
		require.Contains(t, p0.Reason, "merchant configuration")
		require.False(t, posture(a.beta.MerchantID()).ReadOnly(), "a merchant both declare alike writes on")
		checkReplicaSet(t, set)
		severity, open := replicaFinding(t, a.world, a.alpha.MerchantID())
		require.True(t, open)
		require.Equal(t, "critical", severity)
		_, open = replicaFinding(t, a.world, a.beta.MerchantID())
		require.False(t, open)
		for _, r := range set.replicas {
			err := replicaProbe(t, r.engine)(t.Context())
			require.Error(t, err)
			require.Contains(t, err.Error(), "merchant configuration")
		}

		charged := len(p.effects(t))
		writes := len(p.core.Mutations(""))
		advanceTo(a.world, nextHour(due))
		passOnEveryReplica(t, set)
		require.Len(t, p.effects(t), charged, "no renewal is charged")
		require.Len(t, p.core.Mutations(""), writes, "and nothing is written to Stripe")

		// The other host stops: the replicas agree, the finding resolves and
		// the next pass collects the renewal once.
		require.NoError(t, set.replicas[1].engine.Close(t.Context()))
		checkReplicaSet(t, set)
		_, open = replicaFinding(t, a.world, a.alpha.MerchantID())
		require.False(t, open, "resolved once they agree")
		require.False(t, posture(a.alpha.MerchantID()).ReadOnly())
		advanceTo(a.world, nextHour(a.clock.Now()))
		set.replicas = set.replicas[:1]
		passOnEveryReplica(t, set)
		renewalSettled(t, a, p, sub, due)
	})

	t.Run("OR-J04-S107/a-replica-on-another-redis-raises-the-finding-and-sends-no-provider-write", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 24, func(w *world) { w.deps.Redis = criticalRedis(t) })
		due := *sub.CurrentPeriodEndsAt
		set := newReplicaSet(t, a.world, 2, func(_ int, _ *openrails.Config, deps *openrails.Deps) { deps.Redis = otherRedis(t) })
		set.start(t, true)
		backdateReplicas(t, a.world, 10*time.Minute)
		for _, m := range []billing.MerchantID{a.alpha.MerchantID(), a.beta.MerchantID()} {
			p := controls.View{DB: worldDB(t, a.world)}.Posture(t.Context(), m.UUID())
			require.True(t, p.ReadOnly(), "every merchant's writes depend on the one Redis")
			require.Contains(t, p.Reason, "Redis")
		}
		checkReplicaSet(t, set)
		for _, m := range []billing.MerchantID{a.alpha.MerchantID(), a.beta.MerchantID()} {
			severity, open := replicaFinding(t, a.world, m)
			require.True(t, open)
			require.Equal(t, "critical", severity)
		}
		charged := len(p.effects(t))
		advanceTo(a.world, nextHour(due))
		passOnEveryReplica(t, set)
		require.Len(t, p.effects(t), charged, "no renewal is charged")
	})

	t.Run("OR-J04-S109/replicas-whose-clocks-differ-by-five-minutes-never-take-each-others-live-claim", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		ahead := clockwork.NewFakeClockAt(a.clock.Now().Add(5 * time.Minute))
		set := newReplicaSet(t, a.world, 2, func(_ int, _ *openrails.Config, deps *openrails.Deps) { deps.Clock = ahead })
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		psps, err := a.alpha.ListPSPs(t.Context(), billing.PSPListParams{})
		require.NoError(t, err)
		var id uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+
			" (merchant_id, rail, intent_type, idempotency_key, status, next_attempt_at, origin, psp_id) VALUES ($1, 'stripe', 'critical_operation', $2, 'pending', $3, 'system', $4) RETURNING id",
			a.alpha.MerchantID().UUID(), "skewed-"+uuid.NewString(), a.clock.Now(), psps.Items[0].ID.UUID()).Scan(&id))
		behind := intents.NewStore(engine.Graph(set.replicas[0].engine).Runtime.DB)
		early := intents.NewStore(engine.Graph(set.replicas[1].engine).Runtime.DB)

		// The replica behind claims it: its lease holds two minutes on the
		// database's clock, whatever either replica's clock says.
		claimed, ok, err := behind.ClaimNowByID(ctx, id, a.clock.Now(), intents.DefaultLease)
		require.NoError(t, err)
		require.True(t, ok)
		got, err := early.PrepareDispatch(ctx, id, ahead.Now())
		require.NoError(t, err)
		require.Equal(t, intents.StatusInFlight, got.Status, "the replica five minutes ahead finds the claim live")
		for _, claim := range []func(context.Context, uuid.UUID, time.Time, time.Duration) (gen.BillingProviderIntent, bool, error){early.ClaimDueByID, early.ClaimNowByID} {
			_, ok, err := claim(ctx, id, ahead.Now(), intents.DefaultLease)
			require.NoError(t, err)
			require.False(t, ok, "and cannot take it")
		}
		renewed, err := behind.RenewClaim(ctx, id, claimed.Status, claimed.Attempts, intents.DefaultLease)
		require.NoError(t, err)
		require.True(t, renewed, "its holder still renews it")

		// Its holder stops renewing: once the lease lapses on the database's
		// clock, the replica ahead recovers it to verify, never to resend.
		_, err = a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+" SET lease_expires_at = now() - interval '1 second' WHERE id = $1", id)
		require.NoError(t, err)
		got, err = early.PrepareDispatch(ctx, id, ahead.Now())
		require.NoError(t, err)
		require.Equal(t, intents.StatusUnknownNeedsVerify, got.Status)
	})

	t.Run("OR-J04-S108/a-replica-running-openrails-alone-joins-the-set-and-agrees", func(t *testing.T) {
		w := newWorld(t)
		set := newReplicaSet(t, w, 2, nil)
		set.start(t, false)
		require.Eventually(t, func() bool { return len(set.jobs(t, "openrails.billing_pass")) == 1 }, time.Minute, 100*time.Millisecond)
		// A process running only OpenRails, no host jobs of its own, joins
		// the running set on the same database, Redis and configuration.
		alone, err := openrails.New(t.Context(), w.cfg, w.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, alone.Close(context.Background())) })
		engineRiver(t, alone)
		require.NoError(t, alone.Start(t.Context()))
		require.NoError(t, alone.Ready(t.Context()))
		backdateReplicas(t, w, 10*time.Minute)
		require.NoError(t, replicaProbe(t, alone)(t.Context()), "it agrees with the set")
		checkReplicaSet(t, set)
		for _, m := range declaredMerchants(w) {
			_, open := replicaFinding(t, w, m)
			require.False(t, open)
		}
		require.Never(t, func() bool { return len(set.jobs(t, "openrails.billing_pass")) > 1 }, 5*time.Second, 100*time.Millisecond,
			"joining queues no second pass")
		var leaders int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema + "_river", "river_leader"}.Sanitize()).Scan(&leaders))
		require.Equal(t, 1, leaders)
	})
}
