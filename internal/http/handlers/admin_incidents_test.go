package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
)

func TestIncidentAudienceFiltering(t *testing.T) {
	mid := uuid.New()
	now := time.Date(2026, time.December, 5, 12, 0, 0, 0, time.UTC)

	makeRow := func(typ string, sev incidents.Severity, offset time.Duration) gen.BillingIncident {
		id := uuid.New()
		ts := now.Add(offset)
		m := mid
		return gen.BillingIncident{
			ID:          id,
			MerchantID:  &m,
			Type:        typ,
			Subject:     "subj-" + typ,
			Severity:    string(sev),
			State:       incidents.StateOpen,
			NeedsPerson: true,
			Episode:     1,
			OpenedAt:    ts,
			LastSeenAt:  ts,
			CreatedAt:   ts,
			UpdatedAt:   ts,
		}
	}

	// Interleave ops and merchant incidents across severity ranks and timestamps
	// so pagination must skip ops rows without producing short pages or broken cursors.
	opsCritical := makeRow(incidents.ErasuresHeld, incidents.Critical, 1*time.Minute)
	merchCritical := makeRow(incidents.AccessMissing, incidents.Critical, 2*time.Minute)
	opsHigh1 := makeRow(incidents.ReplicasDisagree, incidents.High, 3*time.Minute)
	merchHigh1 := makeRow(incidents.ConfigInvalid, incidents.High, 4*time.Minute)
	opsHigh2 := makeRow(incidents.UsageStoreBehind, incidents.High, 5*time.Minute)
	merchHigh2 := makeRow(incidents.UsageBatchExpired, incidents.High, 6*time.Minute)

	allRows := []gen.BillingIncident{opsCritical, merchCritical, opsHigh1, merchHigh1, opsHigh2, merchHigh2}
	allItems := make([]gen.BillingIncidentItem, 0, len(allRows))
	for _, r := range allRows {
		allItems = append(allItems, gen.BillingIncidentItem{
			IncidentID: r.ID,
			MerchantID: r.MerchantID,
			Type:       r.Type,
			Key:        "item-" + r.Type,
			LastSeenAt: r.CreatedAt,
			CreatedAt:  r.CreatedAt,
			UpdatedAt:  r.UpdatedAt,
		})
	}

	allowRoot := func(*httprequest.Request) error { return nil }
	denyRoot := func(*httprequest.Request) error { return billingauth.Refusal(billing.CodePermissionRequired) }
	rootDown := func(*httprequest.Request) error { return errors.New("authorization outage") }

	newReq := func(tx *fakeIncidentTx, method, target, body string) (*httptest.ResponseRecorder, *httprequest.Request) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		ctx := merchant.WithID(req.Context(), billing.MerchantID(mid))
		req = req.WithContext(ctx)
		rt := &app.Runtime{DB: db.NewWithPgxTx(slog.New(slog.DiscardHandler), tx)}
		r := httprequest.New(slog.New(slog.DiscardHandler), rec, req, rt)
		return rec, r
	}

	t.Run("ListIncidents excludes ops incidents for non-root and preserves pagination cursors", func(t *testing.T) {
		tx := &fakeIncidentTx{rows: slices.Clone(allRows), items: slices.Clone(allItems)}

		// Page 1 (limit=2): must return a full page of 2 merchant incidents + next cursor.
		rec, r := newReq(tx, http.MethodGet, "/v1/incidents?limit=2", "")
		ListIncidents(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, incidents.OpsTypes(), tx.lastExcludeTypes)

		var page1 billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page1))
		require.Len(t, page1.Items, 2, "must not return a short page when ops incidents sit between merchant incidents")
		require.Equal(t, billing.IncidentID(merchCritical.ID), page1.Items[0].ID)
		require.Equal(t, billing.IncidentID(merchHigh1.ID), page1.Items[1].ID)
		require.NotEmpty(t, page1.Next, "must include next cursor for remaining merchant incident")

		// Page 2 using cursor from page 1: must return the 3rd merchant incident and end pagination.
		rec, r = newReq(tx, http.MethodGet, "/v1/incidents?limit=2&cursor="+url.QueryEscape(page1.Next), "")
		ListIncidents(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var page2 billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page2))
		require.Len(t, page2.Items, 1)
		require.Equal(t, billing.IncidentID(merchHigh2.ID), page2.Items[0].ID)
		require.Empty(t, page2.Next)
	})

	t.Run("ListIncidents returns both merchant and ops incidents for root across pages", func(t *testing.T) {
		tx := &fakeIncidentTx{rows: slices.Clone(allRows), items: slices.Clone(allItems)}

		var collected []billing.IncidentID
		cursor := ""
		for {
			q := "/v1/incidents?limit=2"
			if cursor != "" {
				q += "&cursor=" + url.QueryEscape(cursor)
			}
			rec, r := newReq(tx, http.MethodGet, q, "")
			ListIncidents(allowRoot)(r)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Empty(t, tx.lastExcludeTypes)

			var page billing.ListPage[billing.Incident]
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
			for _, item := range page.Items {
				collected = append(collected, item.ID)
			}
			if page.Next == "" {
				break
			}
			cursor = page.Next
		}
		require.Equal(t, []billing.IncidentID{
			billing.IncidentID(opsCritical.ID),
			billing.IncidentID(merchCritical.ID),
			billing.IncidentID(opsHigh1.ID),
			billing.IncidentID(merchHigh1.ID),
			billing.IncidentID(opsHigh2.ID),
			billing.IncidentID(merchHigh2.ID),
		}, collected)
	})

	t.Run("ListIncidents ids lookup hides ops incidents from non-root and returns them for root", func(t *testing.T) {
		tx := &fakeIncidentTx{rows: slices.Clone(allRows), items: slices.Clone(allItems)}
		idsParam := billing.IncidentID(opsHigh1.ID).String() + "," + billing.IncidentID(merchHigh1.ID).String()

		rec, r := newReq(tx, http.MethodGet, "/v1/incidents?ids="+url.QueryEscape(idsParam), "")
		ListIncidents(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var merchPage billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &merchPage))
		require.Len(t, merchPage.Items, 1)
		require.Equal(t, billing.IncidentID(merchHigh1.ID), merchPage.Items[0].ID)

		rec, r = newReq(tx, http.MethodGet, "/v1/incidents?ids="+url.QueryEscape(idsParam), "")
		ListIncidents(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var rootPage billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rootPage))
		require.Len(t, rootPage.Items, 2)
		require.Equal(t, billing.IncidentID(opsHigh1.ID), rootPage.Items[0].ID)
		require.Equal(t, billing.IncidentID(merchHigh1.ID), rootPage.Items[1].ID)
	})

	t.Run("ListIncidents type wildcard excludes ops incidents for non-root", func(t *testing.T) {
		tx := &fakeIncidentTx{rows: slices.Clone(allRows), items: slices.Clone(allItems)}

		// usage.* matches UsageStoreBehind (ops) and UsageBatchExpired (merchant).
		rec, r := newReq(tx, http.MethodGet, "/v1/incidents?limit=10&type=usage.*", "")
		ListIncidents(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var merchPage billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &merchPage))
		require.Len(t, merchPage.Items, 1)
		require.Equal(t, incidents.UsageBatchExpired, merchPage.Items[0].Type)

		// Exact ops type returns empty for non-root, and returns the incident for root.
		rec, r = newReq(tx, http.MethodGet, "/v1/incidents?limit=10&type="+incidents.ReplicasDisagree, "")
		ListIncidents(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &merchPage))
		require.Empty(t, merchPage.Items)

		rec, r = newReq(tx, http.MethodGet, "/v1/incidents?limit=10&type="+incidents.ReplicasDisagree, "")
		ListIncidents(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var rootPage billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rootPage))
		require.Len(t, rootPage.Items, 1)
		require.Equal(t, billing.IncidentID(opsHigh1.ID), rootPage.Items[0].ID)
	})

	t.Run("an authorization outage answers 503 rather than hiding ops incidents", func(t *testing.T) {
		tx := &fakeIncidentTx{rows: slices.Clone(allRows), items: slices.Clone(allItems)}
		opsID, merchID := billing.IncidentID(opsHigh2.ID).String(), billing.IncidentID(merchHigh1.ID).String()
		for _, c := range []struct{ target, id string }{{"/v1/incidents?limit=10", ""}, {"/v1/incidents/" + opsID, opsID}} {
			rec, r := newReq(tx, http.MethodGet, c.target, "")
			handler := ListIncidents(rootDown)
			if c.id != "" {
				r.Request.SetPathValue("id", c.id)
				handler = GetIncident(rootDown)
			}
			handler(r)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			var errResp api.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			require.Equal(t, billing.CodeAuthorizationUnavailable, errResp.Error.Code)
		}
		// A merchant-audience incident asks nothing of root.
		rec, r := newReq(tx, http.MethodGet, "/v1/incidents/"+merchID, "")
		r.Request.SetPathValue("id", merchID)
		GetIncident(rootDown)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("single-incident endpoints return 404 for ops incidents to non-root and succeed for root", func(t *testing.T) {
		noopPerm := func(*httprequest.Request, billing.Permission, billing.Permission) error { return nil }
		noopStaff := func(*httprequest.Request, string, int64) error { return nil }
		noopHold := func(*httprequest.Request, gen.BillingIncident) bool { return true }

		opsID := billing.IncidentID(opsHigh2.ID).String()
		merchID := billing.IncidentID(merchHigh1.ID).String()
		futureUntil := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)

		// Non-root gets 404 resource_not_found on every single-incident endpoint for an ops incident.
		for _, tc := range []struct {
			name    string
			method  string
			path    string
			action  string
			body    string
			handler func(RootCan) func(*httprequest.Request)
		}{
			{"GetIncident", http.MethodGet, "/v1/incidents/" + opsID, "", "", GetIncident},
			{"ListIncidentItems", http.MethodGet, "/v1/incidents/" + opsID + "/items", "", "", ListIncidentItems},
			{"AcknowledgeIncident", http.MethodPost, "/v1/incidents/" + opsID + "/acknowledge", "", "", AcknowledgeIncident},
			{"SnoozeIncident", http.MethodPost, "/v1/incidents/" + opsID + "/snooze", "", `{"until":"` + futureUntil + `"}`, SnoozeIncident},
			{"DismissIncident", http.MethodPost, "/v1/incidents/" + opsID + "/dismiss", "", `{"reason":"test"}`, DismissIncident},
			{"ResolveIncident", http.MethodPost, "/v1/incidents/" + opsID + "/resolve", "", `{"reason":"test"}`, func(rc RootCan) func(*httprequest.Request) { return ResolveIncident(rc, noopHold) }},
			{"ActOnIncident", http.MethodPost, "/v1/incidents/" + opsID + "/actions/refund_charge", string(incidents.ActionRefundCharge), `{"reason":"test"}`, func(rc RootCan) func(*httprequest.Request) { return ActOnIncident(rc, noopPerm, noopStaff) }},
		} {
			t.Run("non-root/"+tc.name, func(t *testing.T) {
				tx := &fakeIncidentTx{rows: slices.Clone(allRows), items: slices.Clone(allItems)}
				rec, r := newReq(tx, tc.method, tc.path, tc.body)
				r.Request.SetPathValue("id", opsID)
				if tc.action != "" {
					r.Request.SetPathValue("action", tc.action)
				}
				tc.handler(denyRoot)(r)
				require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
				var errResp api.ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
				require.Equal(t, billing.CodeResourceNotFound, errResp.Error.Code)
			})
		}

		// Non-root can still read merchant-audience incidents and their items.
		tx := &fakeIncidentTx{rows: slices.Clone(allRows), items: slices.Clone(allItems)}
		rec, r := newReq(tx, http.MethodGet, "/v1/incidents/"+merchID, "")
		r.Request.SetPathValue("id", merchID)
		GetIncident(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var got billing.Incident
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Equal(t, billing.IncidentID(merchHigh1.ID), got.ID)

		rec, r = newReq(tx, http.MethodGet, "/v1/incidents/"+merchID+"/items", "")
		r.Request.SetPathValue("id", merchID)
		ListIncidentItems(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// Root can read, list items, acknowledge, snooze, and reach action dispatch on ops incidents.
		rec, r = newReq(tx, http.MethodGet, "/v1/incidents/"+opsID, "")
		r.Request.SetPathValue("id", opsID)
		GetIncident(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Equal(t, billing.IncidentID(opsHigh2.ID), got.ID)

		rec, r = newReq(tx, http.MethodGet, "/v1/incidents/"+opsID+"/items", "")
		r.Request.SetPathValue("id", opsID)
		ListIncidentItems(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var itemsPage billing.ListPage[billing.IncidentItem]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &itemsPage))
		require.Len(t, itemsPage.Items, 1)

		rec, r = newReq(tx, http.MethodPost, "/v1/incidents/"+opsID+"/acknowledge", "")
		r.Request.SetPathValue("id", opsID)
		AcknowledgeIncident(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec, r = newReq(tx, http.MethodPost, "/v1/incidents/"+opsID+"/snooze", `{"until":"`+futureUntil+`"}`)
		r.Request.SetPathValue("id", opsID)
		SnoozeIncident(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec, r = newReq(tx, http.MethodPost, "/v1/incidents/"+opsID+"/actions/refund_charge", `{"reason":"test"}`)
		r.Request.SetPathValue("id", opsID)
		r.Request.SetPathValue("action", string(incidents.ActionRefundCharge))
		ActOnIncident(allowRoot, noopPerm, noopStaff)(r)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "root must pass loadIncident and hit incident_not_actionable rather than 404: %s", rec.Body.String())
		var errResp api.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		require.Equal(t, billing.CodeIncidentNotActionable, errResp.Error.Code)
	})
}

// fakeIncidentTx implements the subset of pgx.Tx used by incident handlers so
// list/pagination/get/items/action audience filtering is tested in-memory.
type fakeIncidentTx struct {
	pgx.Tx
	rows             []gen.BillingIncident
	items            []gen.BillingIncidentItem
	lastExcludeTypes []string
}

func (f *fakeIncidentTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "-- name: ListIncidents :many"):
		return f.queryListIncidents(args), nil
	case strings.Contains(sql, "-- name: ListIncidentsByIDs :many"):
		return f.queryListIncidentsByIDs(args), nil
	case strings.Contains(sql, "-- name: TallyIncidentItems :many"):
		ids := args[0].([]uuid.UUID)
		out := make([][]any, 0, len(ids))
		for _, id := range ids {
			var open int64
			var lastKey string
			for _, it := range f.items {
				if it.IncidentID == id && it.ClearedAt == nil {
					open++
					lastKey = it.Key
				}
			}
			out = append(out, []any{id, open, lastKey})
		}
		return &fakeRows{rows: out}, nil
	case strings.Contains(sql, "-- name: ListIncidentItems :many"):
		incID := args[0].(uuid.UUID)
		includeCleared := args[1].(bool)
		after := args[2].(string)
		limit := int(args[3].(int32))
		var matched []gen.BillingIncidentItem
		for _, it := range f.items {
			if it.IncidentID != incID {
				continue
			}
			if !includeCleared && it.ClearedAt != nil {
				continue
			}
			if it.Key <= after {
				continue
			}
			matched = append(matched, it)
		}
		slices.SortFunc(matched, func(a, b gen.BillingIncidentItem) int { return strings.Compare(a.Key, b.Key) })
		if len(matched) > limit {
			matched = matched[:limit]
		}
		out := make([][]any, 0, len(matched))
		for _, it := range matched {
			out = append(out, itemValues(it))
		}
		return &fakeRows{rows: out}, nil
	case strings.Contains(sql, "-- name: CountHeldOperations :many"):
		return &fakeRows{}, nil
	case strings.Contains(sql, "-- name: AcknowledgeIncidents :many"),
		strings.Contains(sql, "-- name: SnoozeIncidents :many"):
		return &fakeRows{}, nil
	default:
		return nil, fmt.Errorf("fakeIncidentTx.Query: unexpected SQL: %s", sql)
	}
}

func (f *fakeIncidentTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "-- name: GetIncident :one"):
		id := args[0].(uuid.UUID)
		mid := args[1].(*uuid.UUID)
		for _, r := range f.rows {
			if r.ID == id && sameMerchant(r.MerchantID, mid) {
				return &fakeRow{vals: incidentValues(r)}
			}
		}
		return &fakeRow{err: pgx.ErrNoRows}
	case strings.Contains(sql, "-- name: CountHeldReads :one"):
		return &fakeRow{vals: []any{int64(0)}}
	default:
		return &fakeRow{err: fmt.Errorf("fakeIncidentTx.QueryRow: unexpected SQL: %s", sql)}
	}
}

func (f *fakeIncidentTx) queryListIncidents(args []any) pgx.Rows {
	mid := args[0].(uuid.UUID)
	stateArg := args[1].(*string)
	typeArg := args[2].(*string)
	excludeTypes := args[3].([]string)
	sevArg := args[4].(*string)
	afterRank := args[10].(*int32)
	afterAt := args[11].(*time.Time)
	afterID := args[12].(*uuid.UUID)
	limit := int(args[13].(int32))

	f.lastExcludeTypes = slices.Clone(excludeTypes)
	wantState := incidents.StateOpen
	if stateArg != nil {
		wantState = *stateArg
	}

	var matched []gen.BillingIncident
	for _, r := range f.rows {
		if r.MerchantID == nil || *r.MerchantID != mid {
			continue
		}
		if r.State != wantState {
			continue
		}
		if typeArg != nil && !matchesTypeFilter(r.Type, *typeArg) {
			continue
		}
		if len(excludeTypes) > 0 && slices.Contains(excludeTypes, r.Type) {
			continue
		}
		if sevArg != nil && r.Severity != *sevArg {
			continue
		}
		if afterRank != nil && !afterKeyset(r, *afterRank, *afterAt, *afterID) {
			continue
		}
		matched = append(matched, r)
	}
	sortIncidents(matched)
	if len(matched) > limit {
		matched = matched[:limit]
	}
	out := make([][]any, 0, len(matched))
	for _, r := range matched {
		out = append(out, incidentValues(r))
	}
	return &fakeRows{rows: out}
}

func (f *fakeIncidentTx) queryListIncidentsByIDs(args []any) pgx.Rows {
	ids := args[0].([]uuid.UUID)
	mid := args[1].(*uuid.UUID)
	excludeTypes := args[2].([]string)
	f.lastExcludeTypes = slices.Clone(excludeTypes)

	var matched []gen.BillingIncident
	for _, r := range f.rows {
		if !slices.Contains(ids, r.ID) || !sameMerchant(r.MerchantID, mid) {
			continue
		}
		if len(excludeTypes) > 0 && slices.Contains(excludeTypes, r.Type) {
			continue
		}
		matched = append(matched, r)
	}
	sortIncidents(matched)
	out := make([][]any, 0, len(matched))
	for _, r := range matched {
		out = append(out, incidentValues(r))
	}
	return &fakeRows{rows: out}
}

func matchesTypeFilter(typ, filter string) bool {
	if strings.HasSuffix(filter, ".*") {
		return strings.HasPrefix(typ, strings.TrimSuffix(filter, "*"))
	}
	return typ == filter
}

func afterKeyset(r gen.BillingIncident, rank int32, at time.Time, id uuid.UUID) bool {
	rRank := incidents.Severity(r.Severity).Rank()
	if rRank != rank {
		return rRank > rank
	}
	if !r.CreatedAt.Equal(at) {
		return r.CreatedAt.After(at)
	}
	return strings.Compare(r.ID.String(), id.String()) > 0
}

func sortIncidents(rows []gen.BillingIncident) {
	slices.SortFunc(rows, func(a, b gen.BillingIncident) int {
		if ra, rb := incidents.Severity(a.Severity).Rank(), incidents.Severity(b.Severity).Rank(); ra != rb {
			if ra < rb {
				return -1
			}
			return 1
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			if a.CreatedAt.Before(b.CreatedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID.String(), b.ID.String())
	})
}

func sameMerchant(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func incidentValues(r gen.BillingIncident) []any {
	return []any{
		r.ID, r.MerchantID, r.Type, r.Rail, r.PspID, r.Subject, r.Severity, r.State,
		r.NeedsPerson, r.Episode, r.Action, r.Evidence, r.ItemsDropped, r.OpenedAt,
		r.LastSeenAt, r.ResolvedAt, r.ResolvedBy, r.Reason, r.ExpiresAt,
		r.AcknowledgedAt, r.AcknowledgedBy, r.SnoozedUntil, r.SnoozedBy,
		r.LastSeenRun, r.ImportID, r.CreatedAt, r.UpdatedAt,
	}
}

func itemValues(i gen.BillingIncidentItem) []any {
	return []any{
		i.IncidentID, i.MerchantID, i.Type, i.Key, i.Body, i.LastSeenAt, i.ClearedAt,
		i.DismissedAt, i.DismissedBy, i.Action, i.ActedBy, i.ActedAt, i.IntentIds,
		i.CreatedAt, i.UpdatedAt,
	}
}

func assignScan(vals []any, dest ...any) error {
	if len(vals) != len(dest) {
		return fmt.Errorf("scan column count mismatch: have %d, want %d", len(vals), len(dest))
	}
	for i := range vals {
		switch d := dest[i].(type) {
		case *uuid.UUID:
			*d = vals[i].(uuid.UUID)
		case **uuid.UUID:
			*d = vals[i].(*uuid.UUID)
		case *[]uuid.UUID:
			*d = vals[i].([]uuid.UUID)
		case *string:
			*d = vals[i].(string)
		case **string:
			*d = vals[i].(*string)
		case *bool:
			*d = vals[i].(bool)
		case *int32:
			*d = vals[i].(int32)
		case *int64:
			*d = vals[i].(int64)
		case *[]byte:
			*d = vals[i].([]byte)
		case *time.Time:
			*d = vals[i].(time.Time)
		case **time.Time:
			*d = vals[i].(*time.Time)
		default:
			return fmt.Errorf("unsupported scan destination %T at column %d", dest[i], i)
		}
	}
	return nil
}

type fakeRow struct {
	vals []any
	err  error
}

func (r *fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return assignScan(r.vals, dest...)
}

type fakeRows struct {
	pgx.Rows
	rows [][]any
	idx  int
	err  error
}

func (r *fakeRows) Close()                        {}
func (r *fakeRows) Err() error                    { return r.err }
func (r *fakeRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription {
	return nil
}
func (r *fakeRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}
func (r *fakeRows) Scan(dest ...any) error {
	if r.idx == 0 || r.idx > len(r.rows) {
		return errors.New("fakeRows.Scan called out of bounds")
	}
	return assignScan(r.rows[r.idx-1], dest...)
}
func (r *fakeRows) Values() ([]any, error) { return r.rows[r.idx-1], nil }
func (r *fakeRows) RawValues() [][]byte    { return nil }
func (r *fakeRows) Conn() *pgx.Conn        { return nil }
