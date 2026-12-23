//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/userinfo"
	"github.com/open-rails/helpers/eventlog"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/notice"
)

// erasedEvent is the customer.erased event type.
const erasedEvent = "customer.erased"
const erasureCleanupJob = "openrails.customer_erasure_cleanup"

// erasureFact is one customer.erased fact as alpha's log holds it.
type erasureFact struct {
	ID, Source, SubjectType, SubjectID string
	Data                               map[string]any
	Sequence                           int64
}

// erasureFacts are alpha's customer.erased facts in log order.
func erasureFacts(t *testing.T, a *authorityWorld) []erasureFact {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT id, source, subject_type, coalesce(subject_id, ''), data, recorded_at FROM "+
		pgx.Identifier{a.schema, "eventlog_events"}.Sanitize()+" WHERE merchant_id = $1 AND event_type = $2 ORDER BY position",
		a.alpha.MerchantID().UUID(), erasedEvent)
	require.NoError(t, err)
	defer rows.Close()
	var out []erasureFact
	for rows.Next() {
		var f erasureFact
		var data []byte
		var at time.Time
		require.NoError(t, rows.Scan(&f.ID, &f.Source, &f.SubjectType, &f.SubjectID, &data, &at))
		require.NoError(t, json.Unmarshal(data, &f.Data))
		f.Sequence = at.UnixMicro()
		out = append(out, f)
	}
	require.NoError(t, rows.Err())
	return out
}

// erasureDirectory is the host's directory with some users gone, as a host
// that deleted them answers, and some failing, as one that cannot read them.
type erasureDirectory struct {
	userinfo.Lookup
	mu            sync.Mutex
	gone, failing map[string]bool
}

// Get is Lookup's answer as the directory's state says.
func (d *erasureDirectory) Get(ctx context.Context, ids []string) (map[string]userinfo.User, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, id := range ids {
		if d.failing[id] {
			return nil, errors.New("directory unavailable")
		}
	}
	found, err := d.Lookup.Get(ctx, ids)
	for id := range found {
		if d.gone[id] {
			delete(found, id)
		}
	}
	return found, err
}

func (d *erasureDirectory) set(id string, gone, failing bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gone == nil {
		d.gone, d.failing = map[string]bool{}, map[string]bool{}
	}
	d.gone[id], d.failing[id] = gone, failing
}

// erasureState is the state of alpha's erasure of customer.
func erasureState(t *testing.T, a *authorityWorld, customer billing.CustomerID) (id uuid.UUID, state string) {
	t.Helper()
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id, state FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND kind = 'erase_contact' AND target = $2", a.alpha.MerchantID().UUID(), customer.UUID().String()).Scan(&id, &state))
	return id, state
}

func TestCustomerErasure(t *testing.T) {
	t.Run("OR-J07-S39/staff-erasure-reports-held-until-the-core-scrub-commits", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			w.limits = func(l *destructive.Limits) { l.ErasurePerHour = 1 }
		})
		staff := roleKey(t, a, "outcome-staff", billing.MerchantCustomerManage)
		spent, waiting := keptCustomer(t, a, "spent"), keptCustomer(t, a, "waiting")
		status, committed := a.request(t, http.MethodDelete, "/v1/customers/"+spent.String(), staff, nil)
		require.Equal(t, http.StatusOK, status)
		status, held := a.request(t, http.MethodDelete, "/v1/customers/"+waiting.String(), staff, nil)
		require.Equal(t, http.StatusAccepted, status, string(held))
		require.Contains(t, string(held), `"state":"held"`)
		require.NotContains(t, string(held), `"deleted":true`)
		require.Contains(t, string(committed), `"state":"committed"`)
		require.Len(t, erasureFacts(t, a), 1)
	})

	t.Run("OR-J07-S40/in-process-erasure-distinguishes-held-from-committed", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			w.limits = func(l *destructive.Limits) { l.ErasurePerHour = 1 }
		})
		staff, err := embedded.ActingFor(a.alpha, holdReviewer)
		require.NoError(t, err)
		spent, waiting := keptCustomer(t, a, "embedded-spent"), keptCustomer(t, a, "embedded-waiting")
		committed, err := staff.Customers().Delete(t.Context(), spent)
		require.NoError(t, err)
		held, err := staff.Customers().Delete(t.Context(), waiting)
		require.NoError(t, err)
		heldJSON, err := json.Marshal(held)
		require.NoError(t, err)
		require.Contains(t, string(heldJSON), `"state":"held"`)
		committedJSON, err := json.Marshal(committed)
		require.NoError(t, err)
		require.Contains(t, string(committedJSON), `"state":"committed"`)
		require.Len(t, erasureFacts(t, a), 1)
		// The host acting on its own can still commit while staff erasures wait.
		host := keptCustomer(t, a, "host-purge")
		result, err := a.alpha.Customers().Delete(t.Context(), host)
		require.NoError(t, err)
		hostJSON, err := json.Marshal(result)
		require.NoError(t, err)
		require.Contains(t, string(hostJSON), `"state":"committed"`)
	})

	t.Run("OR-J07-S41/completed-erasure-retries-return-the-original-receipt", func(t *testing.T) {
		a := newAuthorityWorld(t)
		customer := keptCustomer(t, a, "receipt")
		const email = "receipt@example.invalid"
		linked, unmatched, _ := importedCopies(t, a.world, customer.UUID(), email)
		params := billing.DeleteCustomerParams{Emails: []string{email}}
		first, err := a.alpha.Customers().Delete(t.Context(), customer, params)
		require.NoError(t, err)
		requireRefsOnly(t, a.world, linked, unmatched)
		id, _ := erasureState(t, a, customer)
		retry, err := a.alpha.Customers().Delete(t.Context(), customer, params)
		require.NoError(t, err)
		require.Len(t, erasureFacts(t, a), 1)
		retriedID, _ := erasureState(t, a, customer)
		require.Equal(t, id, retriedID)
		require.Equal(t, first, retry)
		raw, err := json.Marshal(retry)
		require.NoError(t, err)
		require.Contains(t, string(raw), id.String())
		require.Len(t, jobsOfKind(t, a.world, erasureCleanupJob), 1)
	})

	t.Run("OR-J07-S42/new-evidence-admits-another-erasure-once", func(t *testing.T) {
		a := newAuthorityWorld(t)
		customer := keptCustomer(t, a, "new-evidence")
		first, err := a.alpha.Customers().Delete(t.Context(), customer)
		require.NoError(t, err)
		const email = "new-evidence@example.invalid"
		linked, unmatched, _ := importedCopies(t, a.world, customer.UUID(), email)
		params := billing.DeleteCustomerParams{Emails: []string{email}}
		second, err := a.alpha.Customers().Delete(t.Context(), customer, params)
		require.NoError(t, err)
		requireRefsOnly(t, a.world, linked, unmatched)
		require.Len(t, erasureFacts(t, a), 2)
		retry, err := a.alpha.Customers().Delete(t.Context(), customer, params)
		require.NoError(t, err)
		require.Len(t, erasureFacts(t, a), 2)
		require.NotEqual(t, first, second)
		require.Equal(t, second, retry)
	})

	t.Run("OR-J07-S27/an-erasure-records-customer-erased-with-itself-naming-only-the-customer", func(t *testing.T) {
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			w.limits = func(l *destructive.Limits) { l.ErasurePerHour = 1 }
		})
		support := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "customer-erasure", billing.MerchantCustomerManage))
		erased, waiting, hosted := keptCustomer(t, a, "erased-event"), keptCustomer(t, a, "waiting-event"), keptCustomer(t, a, "hosted-event")
		contact := func(id billing.CustomerID) *billing.CustomerContact {
			t.Helper()
			read, err := a.alpha.Customers().Get(t.Context(), id)
			require.NoError(t, err)
			return read.Contact
		}

		// The fact commits with the erasure or neither does: refused, the
		// erasure erases nothing, and its retry runs both.
		restore := storageFault(t, a.world, a.schema, "eventlog_events", "NEW.event_type = '"+erasedEvent+"'")
		{
			_, err := support.Customers().Delete(t.Context(), erased)
			require.Error(t, err, "an erasure whose fact cannot be written fails")
		}
		require.NotNil(t, contact(erased), "and erases nothing")
		restore()
		require.Empty(t, erasureFacts(t, a))
		require.Empty(t, jobsOfKind(t, a.world, erasureCleanupJob), "the failed transaction queues no cleanup")
		{
			_, err := support.Customers().Delete(t.Context(), erased)
			require.NoError(t, err, "its retry runs it")
		}
		require.Nil(t, contact(erased))
		facts := erasureFacts(t, a)
		require.Len(t, facts, 1, "one fact of the one erasure")
		f := facts[0]
		require.True(t, strings.HasPrefix(f.ID, "evt_"), f.ID)
		require.Equal(t, "host", f.Source)
		require.Equal(t, "customer", f.SubjectType)
		require.Equal(t, erased.String(), f.SubjectID)
		require.Equal(t, map[string]any{"customer_id": erased.String(), "account_issuer": ""}, f.Data,
			"it names the customer and nothing of its person")
		action, state := erasureState(t, a, erased)
		require.Equal(t, "succeeded", state)
		jobs := jobsOfKind(t, a.world, erasureCleanupJob)
		require.Len(t, jobs, 1, "cleanup survives the commit even with no workers running")
		var args map[string]string
		require.NoError(t, json.Unmarshal(jobs[0].EncodedArgs, &args))
		require.Equal(t, map[string]string{
			"merchant_id": a.alpha.MerchantID().UUID().String(), "customer_id": erased.UUID().String(), "erasure_id": action.String(),
		}, args)

		// An erasure that waits for the budget has erased nothing, so it says
		// nothing yet.
		{
			_, err := support.Customers().Delete(t.Context(), waiting)
			require.NoError(t, err)
		}
		require.NotNil(t, contact(waiting), "it waits")
		require.Len(t, erasureFacts(t, a), 1, "a waiting erasure records no fact")
		require.Len(t, jobsOfKind(t, a.world, erasureCleanupJob), 1, "waiting erasure has no cleanup yet")

		// The host's own erasure in process runs at once, and is recorded.
		{
			_, err := a.alpha.Customers().Delete(t.Context(), hosted)
			require.NoError(t, err)
		}
		require.Nil(t, contact(hosted))
		facts = erasureFacts(t, a)
		require.Len(t, facts, 2)
		require.Equal(t, hosted.String(), facts[1].SubjectID)
		require.Greater(t, facts[1].Sequence, facts[0].Sequence)
	})

	t.Run("OR-J07-S28/a-host-reading-its-event-log-sees-the-erasure-of-its-customer", func(t *testing.T) {
		const issuer = "https://accounts.host-two.example"
		a, _ := newPaymentWorld(t, func(w *world) { w.deps.UserInfo = nil })
		erased := issuedCustomer(t, a, "read-erasure", issuer)
		paidExternally(t, a, erased, messageSale(t, a), "read-erasure")
		require.True(t, factEmitted(t, a.alpha, receiptEvent, erased))

		// Each of the host's readers rests at the log's head.
		readers := map[string]eventlog.Reader{"in process": a.alpha.Events(), "over HTTP": a.alphaRemote.Events()}
		erasures := []string{erasedEvent}
		cursors := map[string]string{}
		for name, reader := range readers {
			page, err := reader.ListEvents(t.Context(), eventlog.Query{Types: erasures})
			require.NoError(t, err, name)
			require.Empty(t, page.Events, name)
			cursors[name] = page.NextCursor
		}

		{
			_, err := a.alphaRemote.Customers().Delete(t.Context(), erased)
			require.NoError(t, err)
		}
		for name, reader := range readers {
			page, err := reader.ListEvents(t.Context(), eventlog.Query{After: cursors[name], Types: erasures})
			require.NoError(t, err, name)
			require.Len(t, page.Events, 1, "%s: the reader is told of the erasure", name)
			e := page.Events[0]
			require.Equal(t, erasedEvent, e.Type, name)
			require.Equal(t, "host", e.Source, name)
			require.Equal(t, a.alpha.MerchantID().String(), e.Scope, name)
			require.Equal(t, eventlog.Subject{Type: "customer", ID: erased.String()}, e.Subject, name)
			var data map[string]any
			require.NoError(t, json.Unmarshal(e.Data, &data), name)
			require.Equal(t, map[string]any{"customer_id": erased.String(), "account_issuer": issuer}, data,
				"%s: the customer as the issuer whose subject it is", name)
			next, err := reader.ListEvents(t.Context(), eventlog.Query{After: page.NextCursor, Types: erasures})
			require.NoError(t, err, name)
			require.Empty(t, next.Events, "%s: read once", name)
		}
		require.False(t, factEmitted(t, a.alpha, receiptEvent, erased), "the customer's notification facts are gone; its erasure is told")
		requireTypedHostFacts(t, eventLog(t, a.alpha))
	})

	t.Run("OR-J07-S29/an-erasure-scrubs-the-import-records-naming-the-email-the-hosts-directory-holds", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		alice := customerOf(a.alice)
		_, err := a.alpha.Customers().Update(t.Context(), alice, billing.UpdateCustomerParams{})
		require.NoError(t, err)
		require.NotContains(t, notifierContacts(t, a.pool, a.schema, a.alpha.MerchantID()), alice.UUID(), "OpenRails keeps no contact of hers")
		read, err := a.alpha.Customers().Get(t.Context(), alice)
		require.NoError(t, err)
		require.NotNil(t, read.Contact)
		require.Equal(t, a.alice.Email, deref(read.Contact.Email), "her email is the host directory's")

		// A PSP import holds records naming her email, in another case, one
		// of them matched to no customer.
		linked, unmatched, other := importedCopies(t, a.world, alice.UUID(), strings.ToUpper(a.alice.Email))
		{
			_, err := a.alphaRemote.Customers().Delete(t.Context(), alice)
			require.NoError(t, err)
		}
		requireRefsOnly(t, a.world, linked, unmatched)
		facts, data := importedCopy(t, a.world, other)
		require.Contains(t, facts, "name", "another person's record keeps its facts")
		require.Contains(t, data, "evidence")
	})

	t.Run("OR-J07-S30/an-erasure-admitted-before-its-user-is-deleted-scrubs-the-records-naming-the-users-email", func(t *testing.T) {
		directory := &erasureDirectory{}
		a := newAuthorityWorld(t, func(w *world) {
			directory.Lookup = w.deps.UserInfo
			w.deps.UserInfo = directory
			w.limits = func(l *destructive.Limits) { l.ErasurePerHour = 1 }
		})
		startFleet(t, a.world)
		support := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "customer-erasure", billing.MerchantCustomerManage))
		spent, alice := keptCustomer(t, a, "budget-spent"), customerOf(a.alice)
		_, err := a.alpha.Customers().Update(t.Context(), alice, billing.UpdateCustomerParams{})
		require.NoError(t, err)
		linked, unmatched, other := importedCopies(t, a.world, alice.UUID(), strings.ToUpper(a.alice.Email))

		// The first erasure spends the budget; hers is admitted and waits.
		{
			_, err := support.Customers().Delete(t.Context(), spent)
			require.NoError(t, err)
		}
		// The directory hides her soft-deleted account before the purge hook.
		directory.set(a.alice.ID, true, false)
		params := billing.DeleteCustomerParams{Emails: []string{" " + strings.ToUpper(a.alice.Email) + " ", a.alice.Email}}
		held, err := support.Customers().Delete(t.Context(), alice, params)
		require.NoError(t, err)
		require.Equal(t, billing.CustomerErasureHeld, held.State)
		id, state := erasureState(t, a, alice)
		require.Equal(t, "reserved", state)
		_, err = support.Customers().Delete(t.Context(), alice, params)
		require.NoError(t, err)
		replayed, state := erasureState(t, a, alice)
		require.Equal(t, id, replayed)
		require.Equal(t, "reserved", state)
		facts, _ := importedCopy(t, a.world, unmatched)
		require.Contains(t, facts, "email", "a waiting erasure erases nothing")

		reviewer := consoleStaff(t, a, "erasure-reviewer", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw := a.request(t, http.MethodPost, resolveHoldPath(onlyErasureHold(t, a.alpha).ID), reviewer, billing.ResolveIncidentParams{Reason: "reviewed"})
		require.Equal(t, http.StatusOK, status, string(raw))
		eventually(t, func() bool {
			_, state := erasureState(t, a, alice)
			return state == "succeeded"
		}, 30*time.Second, 100*time.Millisecond, "released, her erasure runs")
		committed, err := support.Customers().Delete(t.Context(), alice, params)
		require.NoError(t, err)
		require.Equal(t, billing.CustomerErasureCommitted, committed.State)
		require.Equal(t, held.ErasureID, committed.ErasureID)
		requireRefsOnly(t, a.world, linked, unmatched)
		facts, data := importedCopy(t, a.world, other)
		require.Contains(t, facts, "name", "another person's record keeps its facts")
		require.Contains(t, data, "evidence")
	})

	t.Run("OR-J07-S31/an-erasure-the-directory-cannot-read-waits-holding-back-no-other-and-raises-its-item-after-a-day", func(t *testing.T) {
		directory := &erasureDirectory{}
		a := newAuthorityWorld(t, func(w *world) {
			directory.Lookup = w.deps.UserInfo
			w.deps.UserInfo = directory
			w.limits = func(l *destructive.Limits) { l.ErasurePerHour = 2 }
		})
		support := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "customer-erasure", billing.MerchantCustomerManage))
		spent, kept, alice := []billing.CustomerID{keptCustomer(t, a, "budget-one"), keptCustomer(t, a, "budget-two")}, keptCustomer(t, a, "read-fine"), customerOf(a.alice)
		_, err := a.alpha.Customers().Update(t.Context(), alice, billing.UpdateCustomerParams{})
		require.NoError(t, err)
		markers := pgx.Identifier{a.schema, "erasure_cleanup_markers"}.Sanitize()
		_, err = a.pool.Exec(t.Context(), "CREATE TABLE "+markers+" (merchant_id uuid, customer_id uuid, PRIMARY KEY (merchant_id, customer_id))")
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+markers+" VALUES ($1, $3), ($2, $3)",
			a.alpha.MerchantID().UUID(), a.beta.MerchantID().UUID(), alice.UUID())
		require.NoError(t, err)
		var cleanupUnavailable atomic.Bool
		cleanupUnavailable.Store(true)
		engine.Graph(a.engine).Runtime.AddCustomerErasedHook(func(ctx context.Context, mid billing.MerchantID, customer billing.CustomerID) error {
			if mid == a.alpha.MerchantID() && customer == alice && cleanupUnavailable.Load() {
				return errors.New("cleanup store unavailable")
			}
			_, err := a.pool.Exec(ctx, "DELETE FROM "+markers+" WHERE merchant_id = $1 AND customer_id = $2", mid.UUID(), customer.UUID())
			return err
		})
		markerExists := func(mid billing.MerchantID) bool {
			t.Helper()
			var exists bool
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM "+markers+" WHERE merchant_id = $1 AND customer_id = $2)", mid.UUID(), alice.UUID()).Scan(&exists))
			return exists
		}
		fleet := startFleet(t, a.world)
		keptContact := func() *billing.CustomerContact {
			t.Helper()
			read, err := a.alpha.Customers().Get(t.Context(), kept)
			require.NoError(t, err)
			return read.Contact
		}

		// Two spend the budget; hers waits, and the next behind it.
		for _, id := range spent {
			{
				_, err := support.Customers().Delete(t.Context(), id)
				require.NoError(t, err)
			}
		}
		{
			_, err := support.Customers().Delete(t.Context(), alice)
			require.NoError(t, err)
		}
		{
			_, err := support.Customers().Delete(t.Context(), kept)
			require.NoError(t, err)
		}

		// Released while the directory cannot read her: hers waits, the next
		// runs, and the drain sleeps without spending its attempts.
		directory.set(a.alice.ID, false, true)
		reviewer := consoleStaff(t, a, "erasure-reviewer", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw := a.request(t, http.MethodPost, resolveHoldPath(onlyErasureHold(t, a.alpha).ID), reviewer, billing.ResolveIncidentParams{Reason: "reviewed"})
		require.Equal(t, http.StatusOK, status, string(raw))
		eventually(t, func() bool { return keptContact() == nil }, 30*time.Second, 100*time.Millisecond, "the erasure behind hers runs")
		action, state := erasureState(t, a, alice)
		require.Equal(t, "started", state, "hers waits for the directory")
		drains := func() []*rivertype.JobRow {
			t.Helper()
			jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(destructive.DrainErasuresKind).First(200))
			require.NoError(t, err)
			return jobs.Jobs
		}
		eventually(t, func() bool {
			for _, job := range drains() {
				if job.State == rivertype.JobStateScheduled && len(job.Errors) == 0 {
					return true
				}
			}
			return false
		}, 30*time.Second, 100*time.Millisecond, "the drain sleeps to try again, its attempts unspent")
		for _, job := range drains() {
			require.NotContains(t, []rivertype.JobState{rivertype.JobStateDiscarded, rivertype.JobStateCancelled, rivertype.JobStateRetryable}, job.State, "drain %d: %v", job.ID, job.Errors)
		}
		require.Empty(t, incidentsOf(t, a.alpha, "erasures.held", "", ""), "not yet a day")

		// A day on, it raises its item.
		a.clock.Advance(25 * time.Hour)
		eventually(t, func() bool {
			wakeJobs(t, fleet, destructive.DrainErasuresKind)
			return len(incidentsOf(t, a.alpha, "erasures.held", "", billing.IncidentOpen)) == 1
		}, 30*time.Second, 200*time.Millisecond, "an erasure the directory has not answered for a day is an item")
		held := incidentsOf(t, a.alpha, "erasures.held", "", billing.IncidentOpen)
		require.Equal(t, action.String(), held[0].ItemKey, "named by its erasure")

		// The directory answers: it runs, and its item clears.
		directory.set(a.alice.ID, false, false)
		eventually(t, func() bool {
			wakeJobs(t, fleet, destructive.DrainErasuresKind)
			_, state := erasureState(t, a, alice)
			return state == "succeeded"
		}, 30*time.Second, 200*time.Millisecond, "it runs once the directory answers")
		eventually(t, func() bool { return len(incidentsOf(t, a.alpha, "erasures.held", "", billing.IncidentOpen)) == 0 },
			30*time.Second, 100*time.Millisecond, "its item clears")

		// A failed cleanup is retried even though the core action succeeded.
		countAliceFacts := func() int {
			t.Helper()
			count := 0
			for _, fact := range erasureFacts(t, a) {
				if fact.SubjectID == alice.String() {
					count++
				}
			}
			return count
		}
		require.Equal(t, 1, countAliceFacts(), "the host fact already committed")
		require.True(t, markerExists(a.alpha.MerchantID()), "the cleanup store is still down")
		eventually(t, func() bool {
			wakeJobs(t, fleet, erasureCleanupJob)
			return len(incidentsOf(t, a.alpha, "erasures.cleanup", "", billing.IncidentOpen)) == 1
		}, 30*time.Second, 200*time.Millisecond, "repeated cleanup failure raises an incident")
		cleanup := onlyIncident(t, a.world, "erasures.cleanup")
		require.Equal(t, []string{action.String()}, incidentItems(t, a.alpha, cleanup.ID))
		cleanupUnavailable.Store(false)
		eventually(t, func() bool {
			wakeJobs(t, fleet, erasureCleanupJob)
			return !markerExists(a.alpha.MerchantID()) && len(incidentsOf(t, a.alpha, "erasures.cleanup", "", billing.IncidentOpen)) == 0
		}, 30*time.Second, 200*time.Millisecond, "cleanup recovers and clears its incident")
		require.True(t, markerExists(a.beta.MerchantID()), "cleanup leaves the other merchant's record intact")
		require.Equal(t, 1, countAliceFacts(), "cleanup never repeats the core action")
	})

	t.Run("OR-J07-S32/an-erasure-leaves-another-customers-records-that-share-its-address", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) { w.deps.UserInfo = nil })
		erased, sharer := keptCustomer(t, a, "shared-address"), billing.CustomerID(uuid.New())
		declareContact(t, a.alpha, sharer, "shared-too", "Shared-Address@directory.invalid")
		linked, unmatched, _ := importedCopies(t, a.world, erased.UUID(), "shared-address@directory.invalid")
		theirs, _, _ := importedCopies(t, a.world, sharer.UUID(), "shared-address@directory.invalid")
		{
			_, err := a.alphaRemote.Customers().Delete(t.Context(), erased)
			require.NoError(t, err)
		}
		requireRefsOnly(t, a.world, linked, unmatched)
		facts, data := importedCopy(t, a.world, theirs)
		require.Contains(t, facts, "email", "a record linked to another customer keeps its facts")
		require.Contains(t, facts, "name")
		require.Contains(t, data["remote"].([]any)[0], "email")

		const verified = "unprovisioned@directory.invalid"
		absent := billing.CustomerID(uuid.New())
		theirs, emailOnly, _ := importedCopies(t, a.world, sharer.UUID(), verified)
		_, err := a.alpha.Customers().Delete(t.Context(), absent)
		require.NoError(t, err)
		facts, _ = importedCopy(t, a.world, emailOnly)
		require.Contains(t, facts, "email", "without evidence an unknown customer is a no-op")
		_, err = a.alpha.Customers().Delete(t.Context(), absent, billing.DeleteCustomerParams{Emails: []string{verified}})
		require.NoError(t, err)
		requireUnmatchedRefsOnly(t, a.world, emailOnly)
		_, state := erasureState(t, a, absent)
		require.Equal(t, "succeeded", state)
		_, err = a.alpha.Customers().Get(t.Context(), absent)
		require.Error(t, err)
		facts, _ = importedCopy(t, a.world, theirs)
		require.Contains(t, facts, "email", "verified email evidence cannot erase another customer's record")
	})

	t.Run("OR-J39-S91/an-erasure-queues-no-withdrawal-for-a-customer-only-the-built-in-notifier-tells", func(t *testing.T) {
		const issuer = "https://published.example"
		a, _ := newPaymentWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			issuerEndpoint(t, w, issuer)
		})
		direct, published := keptCustomer(t, a, "direct-only"), issuedCustomer(t, a, "published", issuer)
		paidExternally(t, a, direct, messageSale(t, a), "direct-only")
		paidExternally(t, a, published, messageSale(t, a), "published")
		{
			_, err := a.alphaRemote.Customers().Delete(t.Context(), direct)
			require.NoError(t, err)
		}
		{
			_, err := a.alphaRemote.Customers().Delete(t.Context(), published)
			require.NoError(t, err)
		}
		facts := erasureFacts(t, a)
		require.Len(t, facts, 2)
		var withdrawals []notice.Args
		for _, args := range messageArgs(t, a.world) {
			if len(args.Erased) > 0 {
				withdrawals = append(withdrawals, args)
			}
		}
		require.Len(t, withdrawals, 1, "only the published customer's erasure withdraws its notices")
		require.Equal(t, facts[1].ID, withdrawals[0].EventID)
		require.Equal(t, published.String(), facts[1].SubjectID)
	})

	t.Run("OR-J39-S92/an-erasure-withdraws-its-notices-in-batches-and-a-refused-batch-holds-back-none", func(t *testing.T) {
		var endpoint *signedEndpoint
		a, _ := newPaymentWorld(t, notificationsEndpoint(t, &endpoint), func(w *world) { w.deps.UserInfo = nil })
		customer := keptCustomer(t, a, "many-notices")
		database := engine.Graph(a.engine).Runtime.DB
		var keys []string
		require.NoError(t, database.MerchantTx(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context, tx pgx.Tx) error {
			for range 150 {
				fact := models.NotificationEvent{ID: uuid.New(), CustomerID: customer.UUID(), EventType: receiptEvent}
				if err := subscriptions.CreateNotificationIfAbsent(ctx, database.NewWithPgxTx(tx), &fact); err != nil {
					return err
				}
				keys = append(keys, noticeOf(a.alpha, "event:"+fact.ID.String()))
			}
			return nil
		}), "150 receipts' facts, not yet told")
		endpoint.set(func(e *signedEndpoint) { e.refuseOrigin = keys[0] })

		{
			_, err := a.alphaRemote.Customers().Delete(t.Context(), customer)
			require.NoError(t, err)
		}
		startFleet(t, a.world)
		noticesDelivered(t, a.world)
		var withdrawn []string
		for _, m := range endpoint.to(customer.String()) {
			require.True(t, m.Withdrawn, "an erased customer is published nothing")
			withdrawn = append(withdrawn, m.Origin.ID)
		}
		require.ElementsMatch(t, keys[100:], withdrawn, "the batch after the refused one is withdrawn")
		first, last, next := endpoint.attempts(keys[0]), endpoint.attempts(keys[99]), endpoint.attempts(keys[100])
		require.Len(t, first, 1, "a refused batch is not sent again")
		require.Equal(t, first, last, "a hundred notices are one batch")
		require.NotEqual(t, first, next, "the rest another")
		refused := incidentsOf(t, a.alpha, incidents.NoticesRefused, "", "")
		require.Len(t, refused, 1, "the refused batch is an item")
		require.Equal(t, erasureFacts(t, a)[0].ID, refused[0].ItemKey, "named by the erasure")
	})

	t.Run("OR-J07-S37/a-provider-refresh-keeps-erased-import-records-scrubbed", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		alice := customerOf(a.alice)
		_, err := a.alpha.Customers().Update(t.Context(), alice, billing.UpdateCustomerParams{})
		require.NoError(t, err)

		mid := a.alpha.MerchantID()
		var pspID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT id FROM "+pgx.Identifier{a.schema, "psps"}.Sanitize()+" WHERE merchant_id = $1 AND key = 'stripe'",
			mid.UUID()).Scan(&pspID))

		database := engine.Graph(a.engine).Runtime.DB
		mctx := merchant.WithID(t.Context(), mid)
		now := a.clock.Now().UTC()
		custFacts := []byte(`{"customer_ref":["cus_alice"],"billing_id":["b1"],"email":["` + a.alice.Email + `"],"name":["Alice Erased"]}`)
		custData := []byte(`{"cards":[{"method_ref":"b1","last4":"4242"}],"remote":[{"customer_vault_id":"cus_alice","billing_id":"b1","email":"` + a.alice.Email + `","raw":{"first_name":"Alice"}}]}`)
		subFacts := []byte(`{"subscription_ref":["sub_alice"],"customer_ref":["cus_alice"],"plan":["gold"],"email":["` + strings.ToUpper(a.alice.Email) + `"],"name":["Alice Erased"]}`)
		subData := []byte(`{"plan":"gold","evidence":{"source":"stripe_psp_import","email":"` + a.alice.Email + `"},"remote":{"rail_subscription_id":"sub_alice","status":"active","email":"` + a.alice.Email + `","username":"alice","raw":{"x":1}}}`)
		freshFacts := []byte(`{"customer_ref":["cus_unseen"],"email":["unseen@directory.invalid"],"name":["Unseen Person"]}`)
		freshData := []byte(`{"remote":[{"customer_vault_id":"cus_unseen","email":"unseen@directory.invalid","raw":{"first_name":"Unseen"}}]}`)

		var impID, linkedID, unmatchedID uuid.UUID
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			imp, err := q.CreatePSPImport(ctx, gen.CreatePSPImportParams{
				MerchantID: mid.UUID(), PspID: pspID, Rail: "stripe", Rules: []byte("[]"),
			})
			if err != nil {
				return err
			}
			impID = imp.ID
			if err := q.UpsertPSPImportRecords(ctx, gen.UpsertPSPImportRecordsParams{
				MerchantID: mid.UUID(), ImportID: impID, PspID: pspID,
				Kinds: []string{"customer"}, Refs: []string{"cus_alice"},
				CustomerRefs: []string{"cus_alice"}, SubscriptionRefs: []string{""},
				OccurredAts: []time.Time{now}, Facts: [][]byte{custFacts}, Data: [][]byte{custData},
			}); err != nil {
				return err
			}
			if err := q.MergePSPImportRecords(ctx, gen.MergePSPImportRecordsParams{
				MerchantID: mid.UUID(), ImportID: impID, PspID: pspID,
				Kinds: []string{"subscription"}, Refs: []string{"sub_alice"},
				CustomerRefs: []string{"cus_alice"}, SubscriptionRefs: []string{"sub_alice"},
				OccurredAts: []time.Time{now}, Facts: [][]byte{subFacts}, Data: [][]byte{subData},
			}); err != nil {
				return err
			}
			custRows, err := q.ListImportRecordsBySource(ctx, gen.ListImportRecordsBySourceParams{
				MerchantID: mid.UUID(), Kind: "customer", SourceIds: []string{pspID.String() + ":cus_alice"},
			})
			if err != nil {
				return err
			}
			linkedID = custRows[0].ID
			subRows, err := q.ListImportRecordsBySource(ctx, gen.ListImportRecordsBySourceParams{
				MerchantID: mid.UUID(), Kind: "subscription", SourceIds: []string{pspID.String() + ":sub_alice"},
			})
			if err != nil {
				return err
			}
			unmatchedID = subRows[0].ID
			return q.SetPSPImportRecordLinks(ctx, gen.SetPSPImportRecordLinksParams{
				MerchantID: mid.UUID(), ImportID: impID,
				Ids: []uuid.UUID{linkedID}, States: []string{"linked"},
				CustomerIds: []uuid.UUID{alice.UUID()}, LinkedVias: []string{"rule:1"}, Reasons: []string{""},
			})
		}))

		// Erase the customer; both linked and email-matched import records are scrubbed.
		_, err = a.alphaRemote.Customers().Delete(t.Context(), alice)
		require.NoError(t, err)

		// Re-run both staging upserts with the original email + raw payloads and updated refs,
		// alongside a never-seen source record.
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			if err := q.UpsertPSPImportRecords(ctx, gen.UpsertPSPImportRecordsParams{
				MerchantID: mid.UUID(), ImportID: impID, PspID: pspID,
				Kinds: []string{"customer", "customer"}, Refs: []string{"cus_alice", "cus_unseen"},
				CustomerRefs: []string{"cus_alice_ref2", "cus_unseen"}, SubscriptionRefs: []string{"", ""},
				OccurredAts: []time.Time{now.Add(time.Minute), now.Add(time.Minute)},
				Facts:       [][]byte{custFacts, freshFacts}, Data: [][]byte{custData, freshData},
			}); err != nil {
				return err
			}
			return q.MergePSPImportRecords(ctx, gen.MergePSPImportRecordsParams{
				MerchantID: mid.UUID(), ImportID: impID, PspID: pspID,
				Kinds: []string{"subscription"}, Refs: []string{"sub_alice"},
				CustomerRefs: []string{"cus_alice_ref2"}, SubscriptionRefs: []string{"sub_alice"},
				OccurredAts: []time.Time{now.Add(time.Minute)}, Facts: [][]byte{subFacts}, Data: [][]byte{subData},
			})
		}))

		// Scrubbed records keep their record and import IDs, update refs, and never regain email or raw data.
		var gotImportID uuid.UUID
		var gotCustomerRef string
		var erasedAt *time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT import_id, customer_ref, erased_at FROM "+pgx.Identifier{a.schema, "import_records"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), linkedID).Scan(&gotImportID, &gotCustomerRef, &erasedAt))
		require.Equal(t, impID, gotImportID)
		require.Equal(t, "cus_alice_ref2", gotCustomerRef)
		require.NotNil(t, erasedAt)
		facts, data := importedCopy(t, a.world, linkedID)
		require.Equal(t, map[string]any{"customer_ref": []any{"cus_alice"}, "billing_id": []any{"b1"}}, facts)
		require.Equal(t, map[string]any{
			"cards":  []any{map[string]any{"method_ref": "b1", "last4": "4242"}},
			"remote": []any{map[string]any{"customer_vault_id": "cus_alice", "billing_id": "b1"}},
		}, data)

		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT import_id, customer_ref, erased_at FROM "+pgx.Identifier{a.schema, "import_records"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), unmatchedID).Scan(&gotImportID, &gotCustomerRef, &erasedAt))
		require.Equal(t, impID, gotImportID)
		require.Equal(t, "cus_alice_ref2", gotCustomerRef)
		require.NotNil(t, erasedAt)
		facts, data = importedCopy(t, a.world, unmatchedID)
		require.Equal(t, map[string]any{"subscription_ref": []any{"sub_alice"}, "customer_ref": []any{"cus_alice"}, "plan": []any{"gold"}}, facts)
		require.Equal(t, map[string]any{"plan": "gold", "remote": map[string]any{"rail_subscription_id": "sub_alice", "status": "active"}}, data)

		// Never-seen source record still keeps its email and raw data.
		var unseenID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(),
			"SELECT id, erased_at FROM "+pgx.Identifier{a.schema, "import_records"}.Sanitize()+" WHERE merchant_id = $1 AND kind = 'customer' AND source_id = $2",
			mid.UUID(), pspID.String()+":cus_unseen").Scan(&unseenID, &erasedAt))
		require.Nil(t, erasedAt)
		facts, data = importedCopy(t, a.world, unseenID)
		require.Contains(t, facts, "email")
		require.Contains(t, data["remote"].([]any)[0], "raw")
	})

	t.Run("OR-J07-S38/host-erasures-do-not-spend-the-staff-erasure-budget", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			w.limits = func(l *destructive.Limits) { l.ErasurePerHour = 2 }
		})
		support := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "customer-erasure", billing.MerchantCustomerManage))
		hostOne, hostTwo := keptCustomer(t, a, "host-purge-one"), keptCustomer(t, a, "host-purge-two")
		staffOne, staffTwo, staffThree := keptCustomer(t, a, "staff-erase-one"), keptCustomer(t, a, "staff-erase-two"), keptCustomer(t, a, "staff-erase-three")
		contact := func(id billing.CustomerID) *billing.CustomerContact {
			t.Helper()
			read, err := a.alpha.Customers().Get(t.Context(), id)
			require.NoError(t, err)
			return read.Contact
		}

		// Two successful host-origin purges leave their audit rows intact and do not spend the hourly budget of two.
		for _, id := range []billing.CustomerID{hostOne, hostTwo} {
			_, err := a.alpha.Customers().Delete(t.Context(), id)
			require.NoError(t, err)
			require.Nil(t, contact(id))
			var origin, state string
			var units int64
			require.NoError(t, a.pool.QueryRow(t.Context(),
				"SELECT origin, state, units FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+
					" WHERE merchant_id = $1 AND kind = 'erase_contact' AND target = $2",
				a.alpha.MerchantID().UUID(), id.UUID().String()).Scan(&origin, &state, &units))
			require.Equal(t, "host", origin)
			require.Equal(t, "succeeded", state)
			require.Equal(t, int64(1), units)
		}

		// The next two staff erasures run immediately within the hourly limit of two.
		for _, id := range []billing.CustomerID{staffOne, staffTwo} {
			_, err := support.Customers().Delete(t.Context(), id)
			require.NoError(t, err)
			_, state := erasureState(t, a, id)
			require.Equal(t, "succeeded", state)
			require.Nil(t, contact(id))
		}
		require.Empty(t, incidentsOf(t, a.alpha, incidents.HoldErasures, "", billing.IncidentOpen))

		// A third staff erasure exceeds the hourly limit of two and opens the hold.
		_, err := support.Customers().Delete(t.Context(), staffThree)
		require.NoError(t, err)
		_, state := erasureState(t, a, staffThree)
		require.Equal(t, "reserved", state)
		require.NotNil(t, contact(staffThree))
		require.Equal(t, incidents.HoldErasures, onlyErasureHold(t, a.alpha).Type)
	})
}
