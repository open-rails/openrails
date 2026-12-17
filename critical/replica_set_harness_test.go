//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	riverhelpers "github.com/open-rails/helpers/river"
	openrailshttp "github.com/open-rails/openrails/adapters/http"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// queueBilling is OpenRails' billing queue.
const queueBilling = "billing"

// engineRiver binds e's own River client, unstarted, with adjust applied to
// its config first: the client every replica on the database works the one
// queue with. Start starts it; cleanup stops it within 10 seconds.
func engineRiver(t *testing.T, e *embedded.Engine, adjust ...func(*river.Config)) *river.Client[pgx.Tx] {
	t.Helper()
	rt := engine.Graph(e).Runtime
	var clock rivertype.TimeGenerator
	require.NoError(t, rt.InitRiverWith(t.Context(), func(c *river.Config) {
		for _, a := range adjust {
			a(c)
		}
		clock = c.Test.Time
	}))
	client := rt.Fleet()
	require.NotNil(t, client)
	if _, loaded := engineFleets.LoadOrStore(client, fleetState{riverClock: clock, businessClock: rt.Clock, database: rt.DB.DataPool()}); !loaded {
		t.Cleanup(func() { engineFleets.Delete(client) })
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, client.StopAndCancel(ctx))
	})
	return client
}

// billingWorkers sets the billing queue's workers.
func billingWorkers(n int) func(*river.Config) {
	return func(c *river.Config) {
		if c.Queues == nil {
			c.Queues = map[string]river.QueueConfig{}
		}
		c.Queues[queueBilling] = river.QueueConfig{MaxWorkers: n}
	}
}

// replicaSet is N engines on one billing database, as N host apps run them:
// each keeps its own jobs in its own host River schema, and all work
// OpenRails' one queue, the world's schema plus _river. Replica 0 is the
// world's engine.
type replicaSet struct {
	w        *world
	replicas []*replica
}

// replica is one host app's engine, its OpenRails River client and its own
// host River.
type replica struct {
	engine     *embedded.Engine
	river      *river.Client[pgx.Tx]
	host       *river.Client[pgx.Tx]
	hostSchema string
	chores     *hostChoreWorker
	url        string
}

// newReplicaSet builds n replicas on w's database. configure adjusts each
// further replica's Config and Deps (i from 1); nil runs them as the world's.
func newReplicaSet(t *testing.T, w *world, n int, configure func(i int, cfg *embedded.Config, deps *embedded.Deps)) *replicaSet {
	t.Helper()
	s := &replicaSet{w: w}
	for i := range n {
		e := w.engine
		if i > 0 {
			cfg, deps := w.cfg, w.deps
			cfg.Merchants = append(cfg.Merchants[:0:0], w.cfg.Merchants...)
			if configure != nil {
				configure(i, &cfg, &deps)
			}
			var err error
			e, err = embedded.New(t.Context(), cfg, deps)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, e.Close(context.Background())) })
		}
		r := &replica{engine: e, hostSchema: w.schema + "_host" + string(rune('a'+i))}
		r.host, r.chores = hostRiver(t, w, r.hostSchema)
		s.replicas = append(s.replicas, r)
	}
	return s
}

// start binds and starts every replica's OpenRails River and host River;
// quiet clears OpenRails' periodic passes, so each pass is the scenario's.
func (s *replicaSet) start(t *testing.T, quiet bool, adjust ...func(*river.Config)) {
	t.Helper()
	for _, r := range s.replicas {
		require.NoError(t, r.host.Start(t.Context()))
		if fleet := engine.Graph(r.engine).Runtime.Fleet(); fleet != nil {
			// The world started its engine already.
			r.river = fleet
			continue
		}
		r.river = engineRiver(t, r.engine, adjust...)
		if quiet {
			r.river.PeriodicJobs().Clear()
		}
		require.NoError(t, r.engine.Start(t.Context()))
	}
}

// mount serves each replica's routes on its own server.
func (s *replicaSet) mount(t *testing.T, routes embedded.Routes) {
	t.Helper()
	for _, r := range s.replicas {
		mux := http.NewServeMux()
		require.NoError(t, openrailshttp.Mount(mux, r.engine, routes))
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		r.url = server.URL
	}
}

// atOnce runs fire on every replica together: each waits at one gate, which
// opens once all are ready.
func (s *replicaSet) atOnce(t *testing.T, fire func(i int, r *replica)) {
	t.Helper()
	var ready, done sync.WaitGroup
	gate := make(chan struct{})
	for i, r := range s.replicas {
		ready.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			ready.Done()
			<-gate
			fire(i, r)
		}()
	}
	ready.Wait()
	close(gate)
	done.Wait()
}

// jobs are the shared queue's jobs of kind.
func (s *replicaSet) jobs(t *testing.T, kind string) []*rivertype.JobRow {
	t.Helper()
	list, err := s.replicas[0].river.JobList(t.Context(), river.NewJobListParams().Kinds(kind).First(1000))
	require.NoError(t, err)
	return list.Jobs
}

// settle waits until no job of kinds in the shared queue is queued, running
// or snoozed on whichever replica works it, releasing provider operations
// River holds for business time. It fails after a minute.
func (s *replicaSet) settle(t *testing.T, kinds ...string) {
	t.Helper()
	client := s.replicas[0].river
	eventually(t, func() bool {
		list, err := client.JobList(t.Context(), river.NewJobListParams().Kinds(kinds...).
			States(rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateScheduled).First(1000))
		require.NoError(t, err)
		for _, job := range list.Jobs {
			if job.Kind == "openrails.provider_operation" && jobWaits(client, job) {
				_, err := client.JobRetry(t.Context(), job.ID)
				require.NoError(t, err)
			}
		}
		return len(list.Jobs) == 0
	}, time.Minute, 50*time.Millisecond, "%v settle on the shared queue", kinds)
}

// awaitFinal waits until River finalizes job id on whichever replica works
// it, and returns its row.
func (s *replicaSet) awaitFinal(t *testing.T, id int64) *rivertype.JobRow {
	t.Helper()
	var row *rivertype.JobRow
	eventually(t, func() bool {
		job, err := s.replicas[0].river.JobGet(t.Context(), id)
		require.NoError(t, err)
		row = job
		return job.FinalizedAt != nil
	}, time.Minute, 50*time.Millisecond, "job %d finishes", id)
	return row
}

// lapseClaims lets the claims of a process that died lapse, as two minutes
// of the database's clock would: a provider operation's lease runs on it, so
// advancing a scenario's business clock does not.
func lapseClaims(t *testing.T, w *world) {
	t.Helper()
	_, err := w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "actions"}.Sanitize()+
		" SET lease_expires_at = now() - interval '1 second' WHERE status = 'in_flight' AND lease_expires_at > now()")
	require.NoError(t, err)
}

// hostRiver is a host's own River in its own schema beside the world's, with
// a chore worker: the host's jobs, apart from OpenRails' queue.
func hostRiver(t *testing.T, w *world, schema string) (*river.Client[pgx.Tx], *hostChoreWorker) {
	t.Helper()
	t.Cleanup(func() {
		_, err := w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		require.NoError(t, err)
	})
	require.NoError(t, riverhelpers.ApplyMigrations(t.Context(), w.pool, riverhelpers.MigrationOptions{Schema: schema}))
	chores := &hostChoreWorker{ran: make(chan int64, 16)}
	workers := river.NewWorkers()
	river.AddWorker(workers, chores)
	host, err := river.NewClient(riverpgxv5.New(w.pool), &river.Config{Schema: schema, Workers: workers, Queues: map[string]river.QueueConfig{"host": {MaxWorkers: 1}}})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, host.StopAndCancel(ctx))
	})
	return host, chores
}

// backdateReplicas makes every live replica's report as old as by: what it
// reports counts as settled.
func backdateReplicas(t *testing.T, w *world, by time.Duration) {
	t.Helper()
	_, err := w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "replicas"}.Sanitize()+
		" SET started_at = started_at - make_interval(secs => $1), redis_since = redis_since - make_interval(secs => $1)", by.Seconds())
	require.NoError(t, err)
}

// stripeWritesByKey counts the Stripe mock's writes by idempotency key.
func stripeWritesByKey(m *stripemock.Mock) map[string]int {
	out := map[string]int{}
	for _, call := range m.Mutations("") {
		out[call.IdempotencyKey]++
	}
	return out
}
