//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/notify/webhook"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/eventnotice"
	"github.com/open-rails/openrails/internal/hostevents"
)

// noticeEndpoint is a host's event notice route: it verifies each delivery
// as a host would (openrails.VerifyEventNotice) and keeps what it was told.
// It answers 503 to the next failures deliveries, and holds one while held
// is set until release.
type noticeEndpoint struct {
	secret   string
	mu       sync.Mutex
	got      []toldNotice
	refused  []string
	failures int
	held     chan struct{}
	waiting  chan struct{}
}

// toldNotice is one delivery: its Standard Webhooks id, decoded body and raw
// body, and whether it was answered 2xx.
type toldNotice struct {
	id       string
	notice   billing.EventNotice
	raw      map[string]any
	accepted bool
}

func eventNoticesTo(t *testing.T, ep **noticeEndpoint) func(*world) {
	t.Helper()
	return func(w *world) {
		e, destination := newNoticeEndpoint(t)
		m := cfgMerchant(w.cfg, "alpha")
		m.EventNotices = &destination
		setCfgMerchant(&w.cfg, "alpha", m)
		*ep = e
	}
}

func newNoticeEndpoint(t *testing.T) (*noticeEndpoint, billing.EventNoticesConfig) {
	t.Helper()
	ep := &noticeEndpoint{secret: webhook.NewSecret()}
	server := httptest.NewServer(http.HandlerFunc(ep.serve))
	t.Cleanup(server.Close)
	return ep, billing.EventNoticesConfig{URL: server.URL + "/openrails/events", Secrets: billing.NotificationsSecrets{SigningSecret: ep.secret}}
}

func (e *noticeEndpoint) serve(rw http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	notice, err := openrails.VerifyEventNotice(r.Header, body, e.secret)
	if err != nil || r.Method != http.MethodPost || r.URL.Path != "/openrails/events" {
		e.mu.Lock()
		e.refused = append(e.refused, r.Method+" "+r.URL.Path+": "+errString(err))
		e.mu.Unlock()
		http.Error(rw, "refused", http.StatusBadRequest)
		return
	}
	var raw map[string]any
	_ = json.Unmarshal(body, &raw)
	told := toldNotice{id: r.Header.Get(webhook.HeaderID), notice: notice, raw: raw}
	e.mu.Lock()
	held, waiting := e.held, e.waiting
	e.held = nil
	fail := e.failures > 0
	if fail {
		e.failures--
	}
	told.accepted = !fail
	e.got = append(e.got, told)
	e.mu.Unlock()
	if held != nil {
		close(waiting)
		<-held
	}
	if fail {
		http.Error(rw, "unavailable", http.StatusServiceUnavailable)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// fail answers the next n deliveries 503.
func (e *noticeEndpoint) fail(n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failures = n
}

// holdNext holds the next delivery until release is called; waiting closes
// once it arrived.
func (e *noticeEndpoint) holdNext() (waiting <-chan struct{}, release func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.held, e.waiting = make(chan struct{}), make(chan struct{})
	held := e.held
	return e.waiting, sync.OnceFunc(func() { close(held) })
}

// deliveries is every delivery so far, and every refused one.
func (e *noticeEndpoint) deliveries() ([]toldNotice, []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.got), slices.Clone(e.refused)
}

// accepted are the positions of the deliveries answered 2xx, in order.
func (e *noticeEndpoint) accepted() []int64 {
	got, _ := e.deliveries()
	var out []int64
	for _, n := range got {
		if n.accepted {
			out = append(out, n.notice.Data.Position)
		}
	}
	return out
}

// hostFact appends one host fact to the merchant's log in its own
// transaction, as a billing transition records it.
func hostFact(t *testing.T, database *db.DB, mid billing.MerchantID, key string) {
	t.Helper()
	require.NoError(t, database.DataPool().MerchantTx(t.Context(), mid, func(ctx context.Context, tx pgx.Tx) error {
		return hostevents.Record(ctx, gen.New(tx), hostevents.Fact{
			MerchantID: mid.UUID(), EventType: string(billing.HostEventMandateRevoked), SubjectType: "mandate",
			SubjectID: uuid.New(), OccurredAt: time.Now(), Data: []byte(`{}`), DedupeKey: key,
		})
	}))
}

func notificationFact(t *testing.T, database *db.DB, mid billing.MerchantID) {
	t.Helper()
	require.NoError(t, database.DataPool().MerchantTx(t.Context(), mid, func(ctx context.Context, tx pgx.Tx) error {
		return eventlog.Append(ctx, gen.New(tx), eventlog.Event{
			MerchantID:  mid.UUID(),
			ID:          "ntf_" + uuid.NewString(),
			Source:      "notification",
			Type:        "one_off_purchase_completed",
			OccurredAt:  time.Now(),
			SubjectType: "customer",
			SubjectID:   uuid.NewString(),
			Data:        []byte(`{}`),
		})
	}))
}

// eventNoticeJobs are the world's event notice jobs, in states (all when
// none).
func eventNoticeJobs(t *testing.T, fleet *river.Client[pgx.Tx], states ...rivertype.JobState) []*rivertype.JobRow {
	t.Helper()
	params := river.NewJobListParams().Kinds(eventnotice.Kind).First(200)
	if len(states) > 0 {
		params = params.States(states...)
	}
	jobs, err := fleet.JobList(t.Context(), params)
	require.NoError(t, err)
	return jobs.Jobs
}

// noticesSettle runs each waiting notice job now (River schedules a
// follow-up or retry after a backoff) until every one has completed and the
// endpoint accepted want positions.
func noticesSettle(t *testing.T, fleet *river.Client[pgx.Tx], ep *noticeEndpoint, want []int64) {
	t.Helper()
	eventually(t, func() bool {
		done := true
		for _, job := range eventNoticeJobs(t, fleet) {
			require.NotContains(t, []rivertype.JobState{rivertype.JobStateCancelled, rivertype.JobStateDiscarded}, job.State, "notice job %d: %v", job.ID, job.Errors)
			if jobWaits(fleet, job) {
				_, _ = fleet.JobRetry(t.Context(), job.ID)
			}
			done = done && job.State == rivertype.JobStateCompleted
		}
		return done
	}, 30*time.Second, 20*time.Millisecond, "the notice jobs complete")
	require.Equal(t, want, ep.accepted(), "positions the host was told")
	_, refused := ep.deliveries()
	require.Empty(t, refused, "every delivery verifies")
}

// streamHead is the merchant's log position.
func streamHead(t *testing.T, database *db.DB, mid billing.MerchantID) int64 {
	t.Helper()
	stream, err := database.GenDirectory().GetEventLogStream(t.Context(), mid.UUID())
	require.NoError(t, err)
	return stream.Position
}

func TestEventNotices(t *testing.T) {
	t.Run("OR-J39-S63/a-fact-appended-posts-one-signed-notice-of-its-position", func(t *testing.T) {
		var ep *noticeEndpoint
		w := newWorld(t, withoutEventStore, fullWrites, eventNoticesTo(t, &ep))
		database := configuredDB(t, w)
		mid := w.alpha.MerchantID()
		start, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{})
		require.NoError(t, err)
		hostFact(t, database, mid, "told-1")
		require.Equal(t, int64(1), streamHead(t, database, mid))
		fleet := manualFleet(t, w)
		noticesSettle(t, fleet, ep, []int64{1})
		got, _ := ep.deliveries()
		require.Len(t, got, 1)
		n := got[0]
		require.Equal(t, billing.EventLogUpdated, n.notice.Type)
		require.Equal(t, mid, n.notice.Data.MerchantID)
		require.Equal(t, billing.MerchantEnvironmentTest, n.notice.Data.Environment)
		stream, err := database.GenDirectory().GetEventLogStream(t.Context(), mid.UUID())
		require.NoError(t, err)
		assert.Equal(t, "msg_"+strings.ReplaceAll(mid.String(), "-", "")+"_"+strings.ReplaceAll(stream.Epoch.String(), "-", "")+"_1", n.id)
		require.ElementsMatch(t, []string{"type", "data"}, fieldNames(n.raw), "a notice carries no event")
		require.ElementsMatch(t, []string{"merchant_id", "environment", "position"}, fieldNames(n.raw["data"].(map[string]any)))
		page, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{Cursor: start.NextCursor})
		require.NoError(t, err)
		require.Len(t, page.Data, 1, "the host reads what it was told of from its cursor")
		require.Equal(t, hostevents.ID("told-1"), page.Data[0].ID)
		require.Len(t, eventNoticeJobs(t, fleet), 1, "one fact, one job")
		hostFact(t, database, mid, "told-1")
		require.Equal(t, int64(1), streamHead(t, database, mid))
		require.Len(t, eventNoticeJobs(t, fleet), 1, "replaying a retained host ID queues no notice")
	})

	t.Run("OR-J39-S64/a-burst-is-told-once-and-facts-committed-during-a-post-by-one-follow-up", func(t *testing.T) {
		t.Run("only-a-private-fact-arrives-during-the-post", func(t *testing.T) {
			var ep *noticeEndpoint
			w := newWorld(t, withoutEventStore, fullWrites, eventNoticesTo(t, &ep))
			database := configuredDB(t, w)
			mid := w.alpha.MerchantID()
			waiting, release := ep.holdNext()
			defer release()
			hostFact(t, database, mid, "first-host-fact")
			fleet := manualFleet(t, w)
			select {
			case <-waiting:
			case <-time.After(20 * time.Second):
				t.Fatal("the notice of position 1 was not posted")
			}
			page, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{})
			require.NoError(t, err)
			require.Len(t, page.Data, 1)
			notificationFact(t, database, mid)
			release()
			next, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{Cursor: page.NextCursor})
			require.NoError(t, err)
			require.Empty(t, next.Data)
			noticesSettle(t, fleet, ep, []int64{1})
			require.Len(t, eventNoticeJobs(t, fleet), 1, "a private append during the post schedules no follow-up")
			got, _ := ep.deliveries()
			require.Len(t, got, 1)
		})

		t.Run("a-burst-and-a-new-host-fact", func(t *testing.T) {
			var ep *noticeEndpoint
			w := newWorld(t, withoutEventStore, fullWrites, eventNoticesTo(t, &ep))
			database := configuredDB(t, w)
			mid := w.alpha.MerchantID()
			for _, key := range []string{"burst-1", "burst-2", "burst-3", "burst-4", "burst-5"} {
				hostFact(t, database, mid, key)
			}
			fleet := manualFleet(t, w)
			noticesSettle(t, fleet, ep, []int64{5})
			require.Len(t, eventNoticeJobs(t, fleet), 1, "five facts before the job ran queue one notice")

			waiting, release := ep.holdNext()
			defer release()
			hostFact(t, database, mid, "during-1")
			select {
			case <-waiting:
			case <-time.After(20 * time.Second):
				t.Fatal("the notice of position 6 is posted")
			}
			for _, key := range []string{"during-2", "during-3", "during-4"} {
				hostFact(t, database, mid, key)
			}
			notificationFact(t, database, mid)
			require.Len(t, eventNoticeJobs(t, fleet, rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateScheduled,
				rivertype.JobStateRetryable, rivertype.JobStateRunning), 1, "facts committed while a notice is posted queue no second job")
			release()
			noticesSettle(t, fleet, ep, []int64{5, 6, 9})
			require.Equal(t, int64(10), streamHead(t, database, mid))
			require.Len(t, eventNoticeJobs(t, fleet), 3, "the post of 6 is followed by one notice of 9")
		})
	})

	t.Run("OR-J39-S65/a-failing-destination-is-retried-with-the-same-notice", func(t *testing.T) {
		var logs capturedLogs
		ep, destination := newNoticeEndpoint(t)
		a, _ := newPSPWorld(t, withoutEventStore, func(w *world) {
			w.deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		})
		rt := internalengine.Graph(a.engine).Runtime
		database := rt.DB
		mid := a.alpha.MerchantID()
		setDestination := func(url string) {
			t.Helper()
			editVaultDoc(t, a, "merchant", func(doc map[string]any) {
				doc["event_notices"] = billing.EventNoticesConfig{URL: url, Secrets: destination.Secrets}
			})
			set, err := rt.MerchantConfig.Reload(t.Context(), mid)
			require.NoError(t, err)
			require.NotNil(t, set.Merchant.Value.EventNotices)
			require.Equal(t, url, set.Merchant.Value.EventNotices.URL)
		}
		setDestination(destination.URL)
		ep.fail(2)
		hostFact(t, database, mid, "retried-1")
		fleet := manualFleet(t, a.world)
		noticesSettle(t, fleet, ep, []int64{1})
		got, _ := ep.deliveries()
		require.Len(t, got, 3, "two refused attempts, then the accepted one")
		for _, n := range got {
			require.Equal(t, got[0].id, n.id, "a retry is the same message")
			require.Equal(t, int64(1), n.notice.Data.Position)
		}
		jobs := eventNoticeJobs(t, fleet)
		require.Len(t, jobs, 1)
		require.Equal(t, 3, jobs[0].Attempt)
		require.Len(t, jobs[0].Errors, 2)
		const terminal = `"msg":"event notice delivery failed"`
		require.NotContains(t, logs.text(), terminal)

		before, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{})
		require.NoError(t, err)
		require.NoError(t, fleet.QueuePause(t.Context(), "billing", nil))
		ep.fail(1)
		hostFact(t, database, mid, "retry-exhausted")
		table := pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()
		updated, err := a.pool.Exec(t.Context(), "UPDATE "+table+" SET max_attempts = 1 WHERE kind = $1 AND state = 'available'", eventnotice.Kind)
		require.NoError(t, err)
		require.EqualValues(t, 1, updated.RowsAffected())
		require.NoError(t, fleet.QueueResume(t.Context(), "billing", nil))
		eventually(t, func() bool {
			return len(eventNoticeJobs(t, fleet, rivertype.JobStateDiscarded)) == 1
		}, 20*time.Second, 20*time.Millisecond)

		const invalid = "http://example.invalid/invalid-event-destination"
		setDestination(invalid)
		hostFact(t, database, mid, "invalid-destination")
		eventually(t, func() bool {
			return len(eventNoticeJobs(t, fleet, rivertype.JobStateCancelled)) == 1
		}, 20*time.Second, 20*time.Millisecond)
		var causes []string
		for _, line := range strings.Split(logs.text(), "\n") {
			if !strings.Contains(line, terminal) {
				continue
			}
			require.Contains(t, line, `"merchant_id":"`+mid.String()+`"`)
			require.NotContains(t, line, invalid)
			require.NotContains(t, line, destination.Secrets.SigningSecret)
			var entry struct{ Cause string }
			require.NoError(t, json.Unmarshal([]byte(line), &entry))
			causes = append(causes, entry.Cause)
		}
		require.Equal(t, []string{"retry_exhausted", "invalid_destination"}, causes)

		setDestination(destination.URL)
		hostFact(t, database, mid, "destination-repaired")
		eventually(t, func() bool {
			return len(eventNoticeJobs(t, fleet, rivertype.JobStateCompleted)) == 2
		}, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, []int64{1, 4}, ep.accepted())
		catchUp, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Cursor: before.NextCursor})
		require.NoError(t, err)
		require.Len(t, catchUp.Data, 3)
	})

	t.Run("OR-J39-S100/worker-health-reports-terminal-wakes-until-the-merchant-recovers", func(t *testing.T) {
		ep, destination := newNoticeEndpoint(t)
		a, _ := newPSPWorld(t, withoutEventStore)
		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()
		setDestination := func(url string) {
			t.Helper()
			editVaultDoc(t, a, "merchant", func(doc map[string]any) {
				doc["event_notices"] = billing.EventNoticesConfig{URL: url, Secrets: destination.Secrets}
			})
			_, err := rt.MerchantConfig.Reload(t.Context(), mid)
			require.NoError(t, err)
		}
		type failure struct {
			MerchantID billing.MerchantID `json:"merchant_id"`
			Cause      string             `json:"cause"`
			FailedAt   time.Time          `json:"failed_at"`
		}
		failures := func() []failure {
			t.Helper()
			var health []struct {
				Kind             string    `json:"kind"`
				TerminalFailures []failure `json:"terminal_failures"`
			}
			require.NoError(t, json.Unmarshal([]byte(hostCLI(t, a.world, "workers", "--json")), &health))
			for _, kind := range health {
				if kind.Kind == eventnotice.Kind {
					return kind.TerminalFailures
				}
			}
			t.Fatal("worker health is missing the event notice kind")
			return nil
		}
		fleet := manualFleet(t, a.world)
		assertFailure := func(state rivertype.JobState, cause string) {
			t.Helper()
			eventually(t, func() bool {
				return len(eventNoticeJobs(t, fleet, state)) == 1
			}, 20*time.Second, 20*time.Millisecond)
			job := eventNoticeJobs(t, fleet, state)[0]
			got := failures()
			require.Len(t, got, 1)
			require.Equal(t, mid, got[0].MerchantID)
			require.Equal(t, cause, got[0].Cause)
			sameInstant(t, *job.FinalizedAt, got[0].FailedAt)
		}

		setDestination("http://example.invalid/invalid-event-destination")
		hostFact(t, rt.DB, mid, "invalid-destination")
		assertFailure(rivertype.JobStateCancelled, "invalid_destination")

		setDestination(destination.URL)
		hostFact(t, rt.DB, mid, "destination-repaired")
		eventually(t, func() bool {
			return len(eventNoticeJobs(t, fleet, rivertype.JobStateCompleted)) == 1
		}, 20*time.Second, 20*time.Millisecond)
		require.Equal(t, []int64{2}, ep.accepted())
		require.Empty(t, failures())
		completed := eventNoticeJobs(t, fleet, rivertype.JobStateCompleted)
		require.Len(t, completed, 1)
		_, err := fleet.JobDelete(t.Context(), completed[0].ID)
		require.NoError(t, err)
		require.Empty(t, failures(), "recovery survives cleanup of the completed wake")

		require.NoError(t, fleet.QueuePause(t.Context(), "billing", nil))
		ep.fail(1)
		hostFact(t, rt.DB, mid, "retry-exhausted")
		table := pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()
		updated, err := a.pool.Exec(t.Context(), "UPDATE "+table+" SET max_attempts = 1 WHERE kind = $1 AND state = 'available'", eventnotice.Kind)
		require.NoError(t, err)
		require.EqualValues(t, 1, updated.RowsAffected())
		require.NoError(t, fleet.QueueResume(t.Context(), "billing", nil))
		assertFailure(rivertype.JobStateDiscarded, "retry_exhausted")
	})

	t.Run("OR-J39-S98/a-new-head-or-destination-gets-a-follow-up-wake", func(t *testing.T) {
		t.Run("a-new-head-during-the-last-failed-attempt", func(t *testing.T) {
			var ep *noticeEndpoint
			w := newWorld(t, withoutEventStore, fullWrites, eventNoticesTo(t, &ep))
			database := configuredDB(t, w)
			mid := w.alpha.MerchantID()
			fleet := manualFleet(t, w)
			require.NoError(t, fleet.QueuePause(t.Context(), "billing", nil))
			ep.fail(1)
			waiting, release := ep.holdNext()
			defer release()
			hostFact(t, database, mid, "last-attempt")
			table := pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()
			updated, err := w.pool.Exec(t.Context(), "UPDATE "+table+" SET max_attempts = 1 WHERE kind = $1", eventnotice.Kind)
			require.NoError(t, err)
			require.EqualValues(t, 1, updated.RowsAffected())
			require.NoError(t, fleet.QueueResume(t.Context(), "billing", nil))
			select {
			case <-waiting:
			case <-time.After(20 * time.Second):
				t.Fatal("the wake reached its destination")
			}
			hostFact(t, database, mid, "new-head")
			release()
			eventually(t, func() bool {
				return slices.Equal(ep.accepted(), []int64{2})
			}, 10*time.Second, 20*time.Millisecond, "the new head gets a fresh series")
			jobs := eventNoticeJobs(t, fleet)
			require.Len(t, jobs, 2)
			var discarded, followUp *rivertype.JobRow
			for _, job := range jobs {
				if job.State == rivertype.JobStateDiscarded {
					discarded = job
				} else {
					followUp = job
				}
			}
			require.NotNil(t, discarded)
			require.NotNil(t, followUp)
			require.Greater(t, followUp.MaxAttempts, discarded.MaxAttempts)
			require.GreaterOrEqual(t, followUp.ScheduledAt.Sub(*discarded.FinalizedAt), time.Second)
		})

		t.Run("a-destination-is-activated-during-a-wake", func(t *testing.T) {
			old, oldDestination := newNoticeEndpoint(t)
			replacement, newDestination := newNoticeEndpoint(t)
			a, _ := newPSPWorld(t, withoutEventStore)
			rt := internalengine.Graph(a.engine).Runtime
			mid := a.alpha.MerchantID()
			setDestination := func(dest billing.EventNoticesConfig) {
				t.Helper()
				editVaultDoc(t, a, "merchant", func(doc map[string]any) { doc["event_notices"] = dest })
				_, err := rt.MerchantConfig.Reload(t.Context(), mid)
				require.NoError(t, err)
			}
			setDestination(oldDestination)
			waiting, release := old.holdNext()
			defer release()
			hostFact(t, rt.DB, mid, "before-activation")
			fleet := manualFleet(t, a.world)
			select {
			case <-waiting:
			case <-time.After(20 * time.Second):
				t.Fatal("the wake reached its destination")
			}
			setDestination(newDestination)
			release()
			eventually(t, func() bool {
				return slices.Equal(replacement.accepted(), []int64{1})
			}, 10*time.Second, 20*time.Millisecond, "the replacement gets a wake for the current head")
			require.Len(t, eventNoticeJobs(t, fleet), 2)
		})
	})

	t.Run("OR-J39-S66/a-merchant-without-a-destination-queues-and-sends-nothing", func(t *testing.T) {
		var ep *noticeEndpoint
		w := newWorld(t, withoutEventStore, fullWrites, eventNoticesTo(t, &ep))
		database := configuredDB(t, w)
		fleet := manualFleet(t, w)
		hostFact(t, database, w.beta.MerchantID(), "untold-1")
		hostFact(t, database, w.beta.MerchantID(), "untold-2")
		require.Equal(t, int64(2), streamHead(t, database, w.beta.MerchantID()))
		require.Empty(t, eventNoticeJobs(t, fleet), "beta names no destination")
		hostFact(t, database, w.alpha.MerchantID(), "told-alpha")
		noticesSettle(t, fleet, ep, []int64{1})
		for _, job := range eventNoticeJobs(t, fleet) {
			var args eventnotice.Args
			require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
			require.Equal(t, w.alpha.MerchantID().UUID(), args.MerchantID, "only alpha's facts are told")
		}
		got, _ := ep.deliveries()
		require.Len(t, got, 1)
		require.Equal(t, w.alpha.MerchantID(), got[0].notice.Data.MerchantID)
	})

	t.Run("OR-J39-S67/a-readonly-merchant-tells-nothing-until-writes-return-then-the-latest-position", func(t *testing.T) {
		var ep *noticeEndpoint
		// The fixture's merchants start readonly, as a copied or restored
		// book does until it is armed.
		w := newWorld(t, withoutEventStore, eventNoticesTo(t, &ep))
		database := configuredDB(t, w)
		mid := w.alpha.MerchantID()
		hostFact(t, database, mid, "held-1")
		hostFact(t, database, mid, "held-2")
		fleet := manualFleet(t, w)
		// River gives a snooze back its attempt and counts it in metadata.
		eventually(t, func() bool {
			jobs := eventNoticeJobs(t, fleet)
			var held struct {
				Snoozes int `json:"snoozes"`
			}
			return len(jobs) == 1 && jobs[0].State == rivertype.JobStateScheduled &&
				json.Unmarshal(jobs[0].Metadata, &held) == nil && held.Snoozes >= 1
		}, 20*time.Second, 20*time.Millisecond, "the notice is held, not sent")
		hostFact(t, database, mid, "held-3")
		require.Len(t, eventNoticeJobs(t, fleet), 1, "a fact while held joins the held notice")
		got, refused := ep.deliveries()
		require.Empty(t, got, "a readonly merchant tells its host nothing")
		require.Empty(t, refused)

		setWritePosture(t, w, "full", mid)
		// Raising writes wakes the held job at once: no retry is forced here.
		eventually(t, func() bool {
			return slices.Equal(ep.accepted(), []int64{3})
		}, 20*time.Second, 20*time.Millisecond, "one notice of the latest position once writes return")
		eventually(t, func() bool {
			jobs := eventNoticeJobs(t, fleet)
			return len(jobs) == 1 && jobs[0].State == rivertype.JobStateCompleted
		}, 20*time.Second, 20*time.Millisecond)
		got, _ = ep.deliveries()
		require.Len(t, got, 1)
		require.Equal(t, int64(3), got[0].notice.Data.Position)
	})

	t.Run("internal-notification-facts-do-not-trigger-event-log-notices", func(t *testing.T) {
		var ep *noticeEndpoint
		w := newWorld(t, withoutEventStore, fullWrites, eventNoticesTo(t, &ep))
		database := configuredDB(t, w)
		mid := w.alpha.MerchantID()
		fleet := manualFleet(t, w)
		notificationFact(t, database, mid)
		require.Equal(t, int64(1), streamHead(t, database, mid))
		require.Empty(t, eventNoticeJobs(t, fleet), "internal notification facts must not queue event_log.updated notices")
		got, refused := ep.deliveries()
		require.Empty(t, got)
		require.Empty(t, refused)

		// A subsequent host fact queues and delivers one notice, and ListEvents returns only the host fact.
		hostFact(t, database, mid, "host-after-ntf")
		require.Equal(t, int64(2), streamHead(t, database, mid))
		noticesSettle(t, fleet, ep, []int64{2})
		page, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{})
		require.NoError(t, err)
		require.Len(t, page.Data, 1)
		require.Equal(t, "host", page.Data[0].Source)
		require.Equal(t, hostevents.ID("host-after-ntf"), page.Data[0].ID)
	})
}

func fieldNames(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
