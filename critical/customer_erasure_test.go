//go:build integration

package critical_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/eventlog"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/destructive"
)

// erasedEvent is the customer.erased event type.
const erasedEvent = "customer.erased"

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

func TestCustomerErasure(t *testing.T) {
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
		require.Error(t, support.Customers().Delete(t.Context(), erased), "an erasure whose fact cannot be written fails")
		require.NotNil(t, contact(erased), "and erases nothing")
		restore()
		require.Empty(t, erasureFacts(t, a))
		require.NoError(t, support.Customers().Delete(t.Context(), erased), "its retry runs it")
		require.Nil(t, contact(erased))
		facts := erasureFacts(t, a)
		require.Len(t, facts, 1, "one fact of the one erasure")
		f := facts[0]
		require.True(t, strings.HasPrefix(f.ID, "hev_"), f.ID)
		require.Equal(t, "host", f.Source)
		require.Equal(t, "customer", f.SubjectType)
		require.Equal(t, erased.String(), f.SubjectID)
		require.Equal(t, map[string]any{"customer_id": erased.String(), "account_id": erased.String(), "account_issuer": ""}, f.Data,
			"it names the customer and nothing of its person")

		// An erasure that waits for the budget has erased nothing, so it says
		// nothing yet.
		require.NoError(t, support.Customers().Delete(t.Context(), waiting))
		require.NotNil(t, contact(waiting), "it waits")
		require.Len(t, erasureFacts(t, a), 1, "a waiting erasure records no fact")

		// The host's own erasure in process runs at once, and is recorded.
		require.NoError(t, a.alpha.Customers().Delete(t.Context(), hosted))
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

		require.NoError(t, a.alphaRemote.Customers().Delete(t.Context(), erased))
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
			require.Equal(t, map[string]any{"customer_id": erased.String(), "account_id": erased.String(), "account_issuer": issuer}, data,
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
		require.NoError(t, a.alphaRemote.Customers().Delete(t.Context(), alice))
		requireRefsOnly(t, a.world, linked, unmatched)
		facts, data := importedCopy(t, a.world, other)
		require.Contains(t, facts, "name", "another person's record keeps its facts")
		require.Contains(t, data, "evidence")
	})
}
