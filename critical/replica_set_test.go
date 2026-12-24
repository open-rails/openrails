//go:build integration

package critical_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// replicaIncident is the merchant's replicas.disagree incident, or with a
// zero merchant the deployment's: its severity and whether it is open; ""
// when it has none.
func replicaIncident(t *testing.T, w *world, merchant billing.MerchantID) (severity string, open bool) {
	t.Helper()
	var scope *uuid.UUID
	if !merchant.IsZero() {
		id := merchant.UUID()
		scope = &id
	}
	var state string
	err := w.pool.QueryRow(t.Context(), "SELECT severity, state FROM "+pgx.Identifier{w.schema, "incidents"}.Sanitize()+
		" WHERE merchant_id IS NOT DISTINCT FROM $1 AND type = $2", scope, incidents.ReplicasDisagree).Scan(&severity, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false
	}
	require.NoError(t, err)
	return severity, state == incidents.StateOpen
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
func replicaProbe(t *testing.T, e *embedded.Engine) func(context.Context) error {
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
	t.Run("OR-J04-S129/replicas-share-abuse-state-after-a-claim-whose-slot-is-already-due", func(t *testing.T) {
		rdb := criticalRedis(t)
		one, two := abusestate.New(slog.New(slog.DiscardHandler), rdb), abusestate.New(slog.New(slog.DiscardHandler), rdb)
		key := "critical:" + uuid.NewString()
		now := time.Now().UTC()
		// A pacer claims a slot whose next instant has already come.
		_, ok := one.Claim(t.Context(), key+":due", now, now.Add(-time.Second))
		require.True(t, ok)
		require.Zero(t, one.Fallbacks(), "a slot already due is kept in Redis, never taken for Redis failing")
		// Both replicas still decide on the one shared state.
		// A slot keeps whole milliseconds, never opening before next.
		next := now.Add(time.Minute)
		opens, ok := one.Claim(t.Context(), key+":slot", now, next)
		require.True(t, ok)
		require.False(t, opens.Before(next))
		require.Less(t, opens.Sub(next), time.Millisecond)
		held, ok := two.Claim(t.Context(), key+":slot", now, next)
		require.False(t, ok, "the other replica sees the slot taken")
		sameInstant(t, opens, held, "the other replica sees when it opens")
		require.Equal(t, "first", string(one.Keep(t.Context(), key+":kept", []byte("first"), time.Minute)))
		require.Equal(t, "first", string(two.Keep(t.Context(), key+":kept", []byte("second"), time.Minute)), "every replica reads the first value kept")
		require.Zero(t, one.Fallbacks()+two.Fallbacks())
	})
	t.Run("OR-J04-S103/replicas-share-one-queue-the-periodic-billing-pass-runs-once-and-host-jobs-stay-in-each-host", func(t *testing.T) {
		w := newWorld(t)
		set := newReplicaSet(t, w, 3, nil)
		set.start(t, false)
		const kind = "openrails.billing_pass"
		eventually(t, func() bool {
			for _, job := range set.jobs(t, kind) {
				if job.State == rivertype.JobStateCompleted {
					return true
				}
			}
			return false
		}, time.Minute, 100*time.Millisecond, "the one leader queues the billing pass at once and a replica runs it")
		holds(t, func() bool { return len(set.jobs(t, kind)) <= 1 }, 5*time.Second, 100*time.Millisecond, "no other replica queues one")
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

	t.Run("OR-J04-S104/a-due-renewal-queued-by-every-replica-is-charged-once", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		set := newReplicaSet(t, a.world, 3, nil)
		set.start(t, true)
		a.clock.advanceTo(nextHour(due))
		passOnEveryReplica(t, set)
		renewalSettled(t, a, p, sub, due)
	})

	t.Run("OR-J04-S105/a-provider-write-woken-on-every-replica-at-once-is-sent-once", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		bought := stripeWritesByKey(p.core)
		set := newReplicaSet(t, a.world, 3, nil)
		set.start(t, true)
		a.clock.advanceTo(nextHour(due))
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

	t.Run("OR-J04-S106/a-webhook-delivered-to-every-replica-is-applied-once", func(t *testing.T) {
		tw := newTrailWorld(t, "nmi")
		tw.nmi.AddPlan(nmimock.Plan{ID: "gold", Name: "Gold", Amount: "20.00", Days: 30})
		set := newReplicaSet(t, tw.world, 3, nil)
		set.mount(t, embedded.Routes{Auth: tw.auth.Authenticator()})
		set.start(t, true)
		// A schedule NMI holds on a price no product maps: it lands as one
		// orphan, however many replicas the notice reaches.
		vault := tw.nmi.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		tw.ownVault(t, customerOf(tw.alice), vault)
		sub := tw.nmiSchedule(t, vault, "gold", "20.00")
		set.atOnce(t, func(_ int, r *replica) {
			nmiNotice(t, r.url, "evt_every_replica", "recurring.subscription.add", map[string]any{"subscription_id": sub})
		})
		set.settle(t, kindConverge, kindPlace)
		var ops, rows int
		require.NoError(t, tw.pool.QueryRow(t.Context(), "SELECT count(DISTINCT op), count(*) FROM "+pgx.Identifier{tw.schema, "webhook_events"}.Sanitize()+
			" WHERE event_id LIKE '%evt_every_replica%'").Scan(&ops, &rows))
		require.NotZero(t, rows, "the event was taken")
		require.Equal(t, ops, rows, "once per step, however many replicas it reached")
		require.Len(t, tw.orphans(t), 1, "applied once")
	})

	t.Run("OR-J04-S107/a-replica-declaring-a-merchant-differently-raises-the-incident-and-sends-no-provider-write", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		set := newReplicaSet(t, a.world, 2, func(_ int, cfg *embedded.Config, _ *embedded.Deps) {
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
		severity, open := replicaIncident(t, a.world, a.alpha.MerchantID())
		require.True(t, open)
		require.Equal(t, "critical", severity)
		_, open = replicaIncident(t, a.world, a.beta.MerchantID())
		require.False(t, open)
		for _, r := range set.replicas {
			err := replicaProbe(t, r.engine)(t.Context())
			require.Error(t, err)
			require.Contains(t, err.Error(), "merchant configuration")
		}

		charged := len(p.effects(t))
		writes := len(p.core.Mutations(""))
		a.clock.advanceTo(nextHour(due))
		passOnEveryReplica(t, set)
		require.Len(t, p.effects(t), charged, "no renewal is charged")
		require.Len(t, p.core.Mutations(""), writes, "and nothing is written to Stripe")

		// The other host stops: the replicas agree, the incident resolves and
		// the next pass collects the renewal once.
		require.NoError(t, set.replicas[1].engine.Close(t.Context()))
		checkReplicaSet(t, set)
		_, open = replicaIncident(t, a.world, a.alpha.MerchantID())
		require.False(t, open, "resolved once they agree")
		require.False(t, posture(a.alpha.MerchantID()).ReadOnly())
		a.clock.advanceTo(nextHour(a.clock.Now()))
		set.replicas = set.replicas[:1]
		passOnEveryReplica(t, set)
		renewalSettled(t, a, p, sub, due)
	})

	t.Run("OR-J04-S108/a-replica-on-another-redis-raises-the-incident-and-sends-no-provider-write", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 24, func(w *world) { w.deps.Redis = criticalRedis(t) })
		due := *sub.CurrentPeriodEndsAt
		set := newReplicaSet(t, a.world, 2, func(_ int, _ *embedded.Config, deps *embedded.Deps) { deps.Redis = otherRedis(t) })
		set.start(t, true)
		backdateReplicas(t, a.world, 10*time.Minute)
		for _, m := range []billing.MerchantID{a.alpha.MerchantID(), a.beta.MerchantID()} {
			p := controls.View{DB: worldDB(t, a.world)}.Posture(t.Context(), m.UUID())
			require.True(t, p.ReadOnly(), "every merchant's writes depend on the one Redis")
			require.Contains(t, p.Reason, "Redis")
		}
		checkReplicaSet(t, set)
		for _, m := range []billing.MerchantID{a.alpha.MerchantID(), a.beta.MerchantID()} {
			severity, open := replicaIncident(t, a.world, m)
			require.True(t, open)
			require.Equal(t, "critical", severity)
		}
		severity, open := replicaIncident(t, a.world, billing.MerchantID{})
		require.True(t, open, "the deployment's incident names the Redis too")
		require.Equal(t, "high", severity)
		charged := len(p.effects(t))
		a.clock.advanceTo(nextHour(due))
		passOnEveryReplica(t, set)
		require.Len(t, p.effects(t), charged, "no renewal is charged")
	})

	t.Run("OR-J04-S110/replicas-whose-clocks-differ-by-five-minutes-never-take-each-others-live-claim", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		ahead := newBusinessClock(t, a.clock.Now().Add(5*time.Minute))
		set := newReplicaSet(t, a.world, 2, func(_ int, _ *embedded.Config, deps *embedded.Deps) { deps.Clock = ahead })
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		var id uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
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
		for _, claim := range []func(context.Context, uuid.UUID, time.Time, time.Duration) (gen.BillingAction, bool, error){early.ClaimDueByID, early.ClaimNowByID} {
			_, ok, err := claim(ctx, id, ahead.Now(), intents.DefaultLease)
			require.NoError(t, err)
			require.False(t, ok, "and cannot take it")
		}
		renewed, err := behind.RenewClaim(ctx, id, claimed.Status, claimed.Attempts, intents.DefaultLease)
		require.NoError(t, err)
		require.True(t, renewed, "its holder still renews it")

		// Its holder stops renewing: once the lease lapses on the database's
		// clock, the replica ahead recovers it to verify, never to resend.
		_, err = a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" SET lease_expires_at = now() - interval '1 second' WHERE id = $1", id)
		require.NoError(t, err)
		got, err = early.PrepareDispatch(ctx, id, ahead.Now())
		require.NoError(t, err)
		require.Equal(t, intents.StatusUnknownNeedsVerify, got.Status)
	})

	t.Run("OR-J04-S111/the-pass-and-a-merchants-due-run-on-every-replica-ask-nmi-once-and-retry-once", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		due := *sub.CurrentPeriodEndsAt
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		set := newReplicaSet(t, a.world, 2, nil)
		set.start(t, true)
		// Every replica queues the pass and the merchant's due run at once:
		// the pass's overdue renewals and the due run proceed side by side.
		fire := func() {
			errs := make([]error, len(set.replicas))
			set.atOnce(t, func(i int, r *replica) {
				if _, errs[i] = r.river.Insert(context.Background(), billingPass{}, nil); errs[i] == nil {
					_, errs[i] = r.river.Insert(context.Background(), controls.DueArgs{MerchantID: a.alpha.MerchantID().UUID()}, nil)
				}
			})
			require.NoError(t, errors.Join(errs...))
			set.settle(t, "openrails.billing_pass", "openrails.merchant_due", "openrails.provider_operation")
		}
		missed := due.Add(24*time.Hour + 20*time.Minute)
		a.clock.advanceTo(missed)
		a.clock.advanceTo(nextHour(missed))
		fire()
		eventually(t, func() bool { return renewalMiss(t, a, sub.ID) == "provider_skipped" }, 20*time.Second, 20*time.Millisecond,
			"NMI is asked about the overdue renewal once and its skip handed to collection")
		a.clock.advanceTo(nextHour(a.clock.Now()))
		fire()
		nmiRenewalReadback(t, a, p, sub)
	})

	t.Run("OR-J04-S112/replicas-of-different-versions-raise-the-deployments-incident-hold-nothing-and-leave-a-newer-kind-to-the-newer-build", func(t *testing.T) {
		w := newWorld(t, fullWrites)
		set := newReplicaSet(t, w, 2, nil)
		set.start(t, true)
		// The second replica reports another build, as a host deployed ahead
		// of the other does.
		_, err := w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "replicas"}.Sanitize()+" SET version = 'v9.9.9-newer' WHERE id = (SELECT id FROM "+
			pgx.Identifier{w.schema, "replicas"}.Sanitize()+" ORDER BY started_at DESC, id DESC LIMIT 1)")
		require.NoError(t, err)
		backdateReplicas(t, w, 10*time.Minute)
		checkReplicaSet(t, set)
		for _, m := range declaredMerchants(w) {
			require.False(t, controls.View{DB: worldDB(t, w)}.Posture(t.Context(), m.UUID()).ReadOnly(), "differing versions hold no write")
			_, open := replicaIncident(t, w, m)
			require.False(t, open, "no merchant's writes wait on a version")
		}
		severity, open := replicaIncident(t, w, billing.MerchantID{})
		require.True(t, open, "the deployment's incident names the versions")
		require.Equal(t, "high", severity)
		err = replicaProbe(t, set.replicas[0].engine)(t.Context())
		require.Error(t, err)
		require.Contains(t, err.Error(), "OpenRails version")

		// A kind only the newer build knows is never taken by this one: it
		// waits, its attempts untouched.
		producer, err := river.NewClient(riverpgxv5.New(w.pool), &river.Config{Schema: w.schema + "_river", SkipUnknownJobCheck: true})
		require.NoError(t, err)
		job, err := producer.Insert(t.Context(), registeredJob{KindName: "openrails.from_a_newer_build"}, &river.InsertOpts{Queue: queueBilling})
		require.NoError(t, err)
		holds(t, func() bool {
			row, err := set.replicas[0].river.JobGet(t.Context(), job.Job.ID)
			require.NoError(t, err)
			return row.State == rivertype.JobStateAvailable && row.Attempt == 0
		}, 5*time.Second, 100*time.Millisecond)
	})

	t.Run("OR-J04-S113/replicas-with-different-public-urls-keep-one-stripe-endpoint", func(t *testing.T) {
		a, p := newPSPWorld(t, func(w *world) { w.cfg.PublicURL = stripeWebhookBase })
		const otherBase = "https://billing-other-host.example.test"
		set := newReplicaSet(t, a.world, 2, func(_ int, cfg *embedded.Config, _ *embedded.Deps) { cfg.PublicURL = otherBase })
		first, other := set.replicas[0], set.replicas[1]
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		// The host at the other URL works the queue first and registers the
		// endpoint at its own callback. Binding the endpoint to the PSP waits
		// on a lock the scenario holds, so the first host reads the PSP after
		// the endpoint's signing secret is published and before it is bound.
		hold, err := pgx.ConnectConfig(t.Context(), a.pool.Config().ConnConfig.Copy())
		require.NoError(t, err)
		defer hold.Close(context.Background())
		_, err = hold.Exec(t.Context(), "SELECT pg_advisory_lock(hashtext($1))", a.schema)
		require.NoError(t, err)
		fn := pgx.Identifier{a.schema, "critical_hold_webhook_binding"}.Sanitize()
		_, err = a.pool.Exec(t.Context(), fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN PERFORM pg_advisory_xact_lock(hashtext(TG_TABLE_SCHEMA)); RETURN NULL; END $$;
CREATE TRIGGER critical_hold_webhook_binding BEFORE UPDATE OF webhook_endpoint_id ON %s FOR EACH STATEMENT EXECUTE FUNCTION %s()`,
			fn, pgx.Identifier{a.schema, "psps"}.Sanitize(), fn))
		require.NoError(t, err)
		other.river = engineRiver(t, other.engine)
		other.river.PeriodicJobs().Clear()
		require.NoError(t, other.engine.Start(t.Context()))
		firstMerchants := engine.Graph(first.engine).Runtime.Merchants
		eventually(t, func() bool {
			scope, ok, err := firstMerchants.PSPScopeByID(t.Context(), a.alpha.MerchantID(), psp.ID.UUID())
			require.NoError(t, err)
			require.True(t, ok)
			require.Empty(t, scope.WebhookEndpointID)
			return scope.Secret("webhook_signing_secret") != pspInput().Credentials["webhook_signing_secret"]
		}, 20*time.Second, 20*time.Millisecond, "the first host reads the published secret before the endpoint is bound")
		_, err = hold.Exec(t.Context(), "SELECT pg_advisory_unlock(hashtext($1))", a.schema)
		require.NoError(t, err)
		otherURL := otherBase + "/v1/webhooks/stripe/acct_e2e"
		eventually(t, func() bool {
			endpoints := p.provider.core.WebhookEndpoints("acct_e2e")
			return len(endpoints) == 1 && endpoints[0]["url"] == otherURL &&
				len(stripeWebhookPasses(t, other.river, rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled)) == 0
		}, 20*time.Second, 20*time.Millisecond, "one endpoint, at the callback of the replica that registered it")
		writes := len(p.provider.core.Mutations(""))
		// It stops working jobs but still serves, so its URL is a live
		// replica's; the host at the world's URL runs the registration again.
		require.NoError(t, other.river.Stop(t.Context()))
		first.river = engineRiver(t, first.engine)
		first.river.PeriodicJobs().Clear()
		require.NoError(t, first.engine.Start(t.Context()))
		job, err := first.river.Insert(t.Context(), riverjobs.StripeWebhookReconcileArgs{MerchantID: a.alpha.MerchantID().UUID(), PSPID: psp.ID.UUID()}, nil)
		require.NoError(t, err)
		require.Equal(t, rivertype.JobStateCompleted, set.awaitFinal(t, job.Job.ID).State)
		endpoints := p.provider.core.WebhookEndpoints("acct_e2e")
		require.Len(t, endpoints, 1)
		require.Equal(t, otherURL, endpoints[0]["url"], "the other replica's endpoint is kept")
		require.Len(t, p.provider.core.Mutations(""), writes, "nothing is written to Stripe")
	})

	t.Run("OR-J04-S114/replicas-of-different-builds-reading-one-declaration-agree-and-a-changed-value-holds", func(t *testing.T) {
		declared := func(raw string) billing.MerchantDeclaration {
			doc, _, err := embedded.ParseMerchantDocument([]byte(raw))
			require.NoError(t, err)
			return billing.MerchantDeclaration{MerchantDocument: doc}
		}
		const shared = "slug: alpha\ndisplay_name: Alpha\n"
		w := newWorld(t, fullWrites, func(w *world) { setCfgMerchant(&w.cfg, "alpha", declared(shared)) })
		set := newReplicaSet(t, w, 2, func(_ int, cfg *embedded.Config, _ *embedded.Deps) {
			// Another build reads the same document into what it knows: here
			// a setting its decoding fills.
			alpha, days := declared(shared), 30
			alpha.RepriceNoticeWindowDays = &days
			setCfgMerchant(cfg, "alpha", alpha)
		})
		set.start(t, true)
		replicas := pgx.Identifier{w.schema, "replicas"}.Sanitize()
		_, err := w.pool.Exec(t.Context(), "UPDATE "+replicas+" SET version = 'v9.9.9-newer' WHERE id = (SELECT id FROM "+replicas+" ORDER BY started_at DESC, id DESC LIMIT 1)")
		require.NoError(t, err)
		backdateReplicas(t, w, 10*time.Minute)
		var fingerprints int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(DISTINCT merchant_configs->>'alpha') FROM "+replicas).Scan(&fingerprints))
		require.Equal(t, 1, fingerprints, "one document, one fingerprint, whichever build read it")
		posture := func(m billing.MerchantID) controls.Posture {
			return controls.View{DB: worldDB(t, w)}.Posture(t.Context(), m.UUID())
		}
		require.False(t, posture(w.alpha.MerchantID()).ReadOnly(), "no hold")

		// A host whose declaration says something else holds the merchant.
		cfg := w.cfg
		cfg.Merchants = append(cfg.Merchants[:0:0], w.cfg.Merchants...)
		setCfgMerchant(&cfg, "alpha", declared("slug: alpha\ndisplay_name: Alpha, renamed\n"))
		changed, err := embedded.New(t.Context(), cfg, w.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, changed.Close(context.Background())) })
		backdateReplicas(t, w, 10*time.Minute)
		held := posture(w.alpha.MerchantID())
		require.True(t, held.ReadOnly())
		require.Contains(t, held.Reason, "merchant configuration")
		require.False(t, posture(w.beta.MerchantID()).ReadOnly(), "a merchant every host declares alike writes on")
	})

	t.Run("OR-J04-S109/a-replica-running-openrails-alone-joins-the-set-and-agrees", func(t *testing.T) {
		w := newWorld(t, func(w *world) { w.deps.Redis = criticalRedis(t) })
		set := newReplicaSet(t, w, 2, nil)
		set.start(t, false)
		eventually(t, func() bool { return len(set.jobs(t, "openrails.billing_pass")) == 1 }, time.Minute, 100*time.Millisecond)
		// A process running only OpenRails, no host jobs of its own, joins
		// the running set on the same database, Redis and configuration.
		alone, err := embedded.New(t.Context(), w.cfg, w.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, alone.Close(context.Background())) })
		engineRiver(t, alone)
		require.NoError(t, alone.Start(t.Context()))
		require.NoError(t, alone.Ready(t.Context()))
		backdateReplicas(t, w, 10*time.Minute)
		require.NoError(t, replicaProbe(t, alone)(t.Context()), "it agrees with the set")
		checkReplicaSet(t, set)
		for _, m := range append(declaredMerchants(w), billing.MerchantID{}) {
			_, open := replicaIncident(t, w, m)
			require.False(t, open)
		}
		holds(t, func() bool { return len(set.jobs(t, "openrails.billing_pass")) <= 1 }, 5*time.Second, 100*time.Millisecond,
			"joining queues no second pass")
		var leaders int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema + "_river", "river_leader"}.Sanitize()).Scan(&leaders))
		require.Equal(t, 1, leaders)
	})

	t.Run("OR-J04-S137/replicas-with-no-redis-raise-the-deployments-incident-and-hold-no-write-until-one-runs-or-all-share-redis", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		set := newReplicaSet(t, a.world, 2, nil)
		set.start(t, true)
		checkReplicaSet(t, set)
		_, open := replicaIncident(t, a.world, billing.MerchantID{})
		require.False(t, open, "replicas younger than a rolling deploy raise nothing")

		// Each keeps its own abuse state, a worker's request pacing too.
		backdateReplicas(t, a.world, 10*time.Minute)
		checkReplicaSet(t, set)
		severity, open := replicaIncident(t, a.world, billing.MerchantID{})
		require.True(t, open, "each replica keeps its own abuse state")
		require.Equal(t, "high", severity)
		var action string
		var waits bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT action, (evidence->>'writes_wait')::boolean FROM "+pgx.Identifier{a.schema, "incidents"}.Sanitize()+
			" WHERE merchant_id IS NULL AND type = $1", incidents.ReplicasDisagree).Scan(&action, &waits))
		require.Contains(t, action, "2 replicas run OpenRails on this billing database with no Redis")
		require.Contains(t, action, "redis.url")
		require.NotContains(t, action, "different builds")
		require.False(t, waits)
		for _, m := range []billing.MerchantID{a.alpha.MerchantID(), a.beta.MerchantID()} {
			require.False(t, controls.View{DB: worldDB(t, a.world)}.Posture(t.Context(), m.UUID()).ReadOnly(), "no Redis holds no write")
			_, open := replicaIncident(t, a.world, m)
			require.False(t, open)
		}
		require.NoError(t, replicaProbe(t, set.replicas[0].engine)(t.Context()))
		a.clock.advanceTo(nextHour(due))
		passOnEveryReplica(t, set)
		renewalSettled(t, a, p, sub, due)

		// One replica left: its own memory is the only one.
		require.NoError(t, set.replicas[1].engine.Close(t.Context()))
		set.replicas = set.replicas[:1]
		checkReplicaSet(t, set)
		_, open = replicaIncident(t, a.world, billing.MerchantID{})
		require.False(t, open, "one replica with no Redis raises nothing")

		// Every replica on the same Redis shares it.
		w := newWorld(t, func(w *world) { w.deps.Redis = criticalRedis(t) })
		shared := newReplicaSet(t, w, 2, nil)
		shared.start(t, true)
		backdateReplicas(t, w, 10*time.Minute)
		checkReplicaSet(t, shared)
		_, open = replicaIncident(t, w, billing.MerchantID{})
		require.False(t, open, "replicas sharing a Redis raise nothing")
	})
}

// duringRead lands a local change while a prune's provider read runs, as a
// pull or webhook landing a row then would.
type duringRead struct {
	reconcile.RailFetcher
	land func()
}

func (d duringRead) Fetch(ctx context.Context, params reconcile.FetchParams) (*reconcile.RemoteSnapshot, error) {
	snap, err := d.RailFetcher.Fetch(ctx, params)
	d.land()
	return snap, err
}

// TestWithoutLeases covers what run_leases guarded that River's uniqueness
// cannot: the operator's prune beside pulls and webhooks, and a paced
// refresh beside the merchant's.
func TestWithoutLeases(t *testing.T) {
	t.Run("OR-J15-S137/prune-never-removes-a-row-that-landed-while-it-read-the-provider", func(t *testing.T) {
		a, p, _ := nmiMembership(t)
		sales := p.core.Sales()
		require.Len(t, sales, 1)
		sale := sales[0]
		receipts, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Len(t, receipts.Items, 1)
		receipt := receipts.Items[0]
		since, until := sale.At.Add(-time.Hour), sale.At.Add(time.Hour)
		a.clock.Advance(time.Second)
		query := billing.QueryMetricsParams{Measures: []string{"cash", "payments"}, Filters: map[string][]string{"currency": {"USD"}},
			Range: &billing.MetricsRange{From: sale.At.Add(-time.Minute).Format(time.RFC3339), To: sale.At.Add(time.Minute).Format(time.RFC3339)}}
		before := only(t, metricTable(t, a.alpha, query))
		require.EqualValues(t, 10_000_000, whole(t, before["cash"]))
		require.EqualValues(t, 1, whole(t, before["payments"]))
		// NMI no longer lists the sale, but lists another in the window, and
		// the sale's receipt lands while the prune reads NMI.
		p.core.AddSale(nmimock.Sale{Vault: sale.Vault, Amount: "5.00", At: sale.At.Add(-30 * time.Minute)})
		p.core.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Hidden = true })
		landed := func(f reconcile.RailFetcher) reconcile.RailFetcher {
			return duringRead{RailFetcher: f, land: func() {
				_, err := a.pool.Exec(context.Background(), "UPDATE "+pgx.Identifier{a.schema, "payments"}.Sanitize()+" SET created_at = $2 WHERE id = $1", receipt.ID.UUID(), a.clock.Now())
				require.NoError(t, err)
			}}
		}
		plan := nmiPrune(t, a, since, until, nil, landed)
		require.Empty(t, plan.PaymentIDs, "a row younger than the read is not one NMI dropped")
		// The next prune reads after it landed: unlisted, it is excess.
		require.Equal(t, []uuid.UUID{receipt.ID.UUID()}, nmiPrune(t, a, since, until, ptr(1)).PaymentIDs)
		receipts, err = invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Empty(t, receipts.Items)
		after := only(t, metricTable(t, a.alpha, query))
		assert.Zero(t, whole(t, after["cash"]), "pruned cash")
		assert.Zero(t, whole(t, after["payments"]), "pruned payment count")
	})

	t.Run("OR-J38-S135/a-paced-refresh-of-a-psp-no-longer-paced-reads-nothing-and-the-merchants-refresh-reads-it", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		account := fmt.Sprintf("%06d", 100000+rand.IntN(900000))
		w := newWorld(t, func(w *world) { declareCCBillAccount(w, account, dataLink.URL()); dataLink.SetClock(w.clock.Now) })
		ccbillRebills(t, w, dataLink, []time.Time{w.clock.Now().Truncate(time.Second).Add(-3 * time.Hour)})
		// A sandbox account's DataLink is not paced: a paced refresh queued
		// while it was is left with nothing to read.
		rt := engine.Graph(w.engine).Runtime
		refresh := &riverjobs.ProviderRefreshWorker{Rails: rt.Rails, DB: rt.DB, Config: rt.Config, Clock: w.clock, Merchants: rt.Merchants, Contacts: rt.Contacts,
			Verifier: worldVerifier(w), Log: slog.Default()}
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), w.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		mid, psp := w.alpha.MerchantID().UUID(), psps.Items[0].ID.UUID()
		before := len(dataLink.Requests())
		paced := &riverjobs.PacedProviderRefreshWorker{Refresh: refresh}
		require.NoError(t, paced.Work(t.Context(), &river.Job[riverjobs.PacedProviderRefreshArgs]{JobRow: &rivertype.JobRow{}, Args: riverjobs.PacedProviderRefreshArgs{MerchantID: mid, PSPID: psp}}))
		require.Len(t, dataLink.Requests(), before, "it reads nothing")
		err = refresh.Work(t.Context(), &river.Job[riverjobs.ProviderRefreshRequestArgs]{JobRow: &rivertype.JobRow{}, Args: riverjobs.ProviderRefreshRequestArgs{MerchantID: mid}})
		if err != nil {
			var snooze *rivertype.JobSnoozeError
			require.ErrorAs(t, err, &snooze)
		}
		require.Greater(t, len(dataLink.Requests()), before, "the merchant's refresh reads the account")
	})
}
