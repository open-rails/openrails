package eventlog

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	shared "github.com/open-rails/helpers/eventlog"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/currency"
)

func TestSubjectIDAndPublicDataPrefixes(t *testing.T) {
	u := uuid.NewString()
	require.Equal(t, "sub_"+u, SubjectID("subscription", u))
	require.Equal(t, "dsp_"+u, SubjectID("dispute", u))
	require.Equal(t, "pm_"+u, SubjectID("payment_method", u))
	require.Equal(t, "wgr_"+u, SubjectID("credit_grant", u))
	require.Equal(t, "att_"+u, SubjectID("payment_attempt", u))
	require.Equal(t, u, SubjectID("customer", u))

	raw, err := PublicData(map[string]any{
		"dispute_id":          u,
		"payment_method_id":   u,
		"credit_grant_id":     u,
		"payment_attempt_id":  u,
		"refunded_payment_id": u,
		"amount":              json.Number("12500000"),
		"currency":            "USD",
	})
	require.NoError(t, err)
	wire, err := WireData(currency.Registry{}, raw)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(wire, &out))
	require.Equal(t, "dsp_"+u, out["dispute_id"])
	require.Equal(t, "pm_"+u, out["payment_method_id"])
	require.Equal(t, "wgr_"+u, out["credit_grant_id"])
	require.Equal(t, "att_"+u, out["payment_attempt_id"])
	require.Equal(t, "pay_"+u, out["refunded_payment_id"])
	require.Equal(t, "12.5", out["amount"])
}

type fakeSnapshot struct {
	stream shared.Stream
	rows   []shared.Record
	byPos  map[int64]string
}

func (f fakeSnapshot) Stream(context.Context, time.Time) (shared.Stream, error) { return f.stream, nil }
func (f fakeSnapshot) Boundary(_ context.Context, pos int64) (string, error) {
	id, ok := f.byPos[pos]
	if !ok {
		return "", shared.ErrExpiredCursor
	}
	return id, nil
}
func (f fakeSnapshot) Events(_ context.Context, after int64, _ []string, limit int) ([]shared.Record, error) {
	var out []shared.Record
	for _, r := range f.rows {
		if r.Position > after && r.Event.Source == "host" {
			out = append(out, r)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// TestCursorValidationWithTrailingNotificationHead verifies that filtering
// external reads to source='host' keeps helpers/eventlog cursor validation
// intact when trailing stream rows are internal source='notification' facts.
func TestCursorValidationWithTrailingNotificationHead(t *testing.T) {
	now := time.Now().UTC()
	host1 := shared.Record{Position: 1, Event: shared.Event{ID: "evt_" + uuid.NewString(), Source: "host", Type: "invoice.paid", Version: 1, OccurredAt: now, RecordedAt: now, Data: []byte(`{}`)}}
	ntf2ID := "ntf_" + uuid.NewString()
	snap := &fakeSnapshot{
		stream: shared.Stream{Epoch: "ep1", Head: shared.Position{Number: 2, ID: ntf2ID}},
		rows:   []shared.Record{host1},
		byPos:  map[int64]string{1: host1.Event.ID, 2: ntf2ID},
	}
	log := shared.Log{
		Source: "openrails", Scope: uuid.NewString(), Retention: eventRetention,
		Now:          func() time.Time { return now },
		ReadSnapshot: func(_ context.Context, fn func(shared.Snapshot) error) error { return fn(snap) },
	}

	page1, err := log.ListEvents(context.Background(), shared.Query{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page1.Events, 1)
	require.Equal(t, host1.Event.ID, page1.Events[0].ID)
	require.False(t, page1.HasMore)
	require.NotEmpty(t, page1.NextCursor)

	// Cursor rests at position 2 (the trailing notification row); reading again
	// with no new host events succeeds and returns empty.
	page2, err := log.ListEvents(context.Background(), shared.Query{After: page1.NextCursor, Limit: 10})
	require.NoError(t, err)
	require.Empty(t, page2.Events)

	// A new host event arrives at position 3; reading from the notification-head
	// cursor returns only the new host event.
	host3 := shared.Record{Position: 3, Event: shared.Event{ID: "evt_" + uuid.NewString(), Source: "host", Type: "subscription.renewed", Version: 1, OccurredAt: now, RecordedAt: now, Data: []byte(`{}`)}}
	snap.rows = append(snap.rows, host3)
	snap.byPos[3] = host3.Event.ID
	snap.stream.Head = shared.Position{Number: 3, ID: host3.Event.ID}

	page3, err := log.ListEvents(context.Background(), shared.Query{After: page1.NextCursor, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page3.Events, 1)
	require.Equal(t, host3.Event.ID, page3.Events[0].ID)
}
