//go:build integration

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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
	"github.com/open-rails/openrails/internal/migrate"
)

func TestIncidentAudienceFiltering(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "handlers_inc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, time.December, 5, 12, 0, 0, 0, time.UTC)

	type seededFixture struct {
		mid           uuid.UUID
		opsCritical   uuid.UUID
		merchCritical uuid.UUID
		opsHigh1      uuid.UUID
		merchHigh1    uuid.UUID
		opsHigh2      uuid.UUID
		merchHigh2    uuid.UUID
	}

	seedMerchant := func(t *testing.T) seededFixture {
		t.Helper()
		mid := uuid.New()
		_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid, "inc-aud-"+mid.String()[:8])
		require.NoError(t, err)

		insertRow := func(typ string, sev incidents.Severity, offset time.Duration) uuid.UUID {
			id := uuid.New()
			ts := now.Add(offset)
			_, err := database.DataPool().Exec(ctx, `
				INSERT INTO billing.incidents (
					id, merchant_id, type, subject, severity, state, needs_person,
					episode, opened_at, last_seen_at, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, true, 1, $7, $7, $7, $7)
			`, id, mid, typ, "subj-"+typ, string(sev), incidents.StateOpen, ts)
			require.NoError(t, err)

			_, err = database.DataPool().Exec(ctx, `
				INSERT INTO billing.incident_items (
					incident_id, merchant_id, type, key, last_seen_at, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, $5, $5)
			`, id, mid, typ, "item-"+typ, ts)
			require.NoError(t, err)
			return id
		}

		// Interleave ops and merchant incidents across severity ranks and timestamps
		// so pagination must skip ops rows without producing short pages or broken cursors.
		return seededFixture{
			mid:           mid,
			opsCritical:   insertRow(incidents.ErasuresHeld, incidents.Critical, 1*time.Minute),
			merchCritical: insertRow(incidents.AccessMissing, incidents.Critical, 2*time.Minute),
			opsHigh1:      insertRow(incidents.ReplicasDisagree, incidents.High, 3*time.Minute),
			merchHigh1:    insertRow(incidents.ConfigInvalid, incidents.High, 4*time.Minute),
			opsHigh2:      insertRow(incidents.UsageStoreBehind, incidents.High, 5*time.Minute),
			merchHigh2:    insertRow(incidents.UsageBatchExpired, incidents.High, 6*time.Minute),
		}
	}

	allowRoot := func(*httprequest.Request) error { return nil }
	denyRoot := func(*httprequest.Request) error { return billingauth.Refusal(billing.CodePermissionRequired) }
	rootDown := func(*httprequest.Request) error { return errors.New("authorization outage") }

	newReq := func(mid uuid.UUID, method, target, body string) (*httptest.ResponseRecorder, *httprequest.Request) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req = req.WithContext(merchant.WithID(req.Context(), billing.MerchantID(mid)))
		rt := &app.Runtime{DB: database}
		r := httprequest.New(slog.New(slog.DiscardHandler), rec, req, rt)
		return rec, r
	}

	t.Run("ListIncidents excludes ops incidents for non-root and preserves pagination cursors", func(t *testing.T) {
		f := seedMerchant(t)

		// Page 1 (limit=2): must return a full page of 2 merchant incidents + next cursor.
		rec, r := newReq(f.mid, http.MethodGet, "/v1/incidents?limit=2", "")
		ListIncidents(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var page1 billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page1))
		require.Len(t, page1.Items, 2, "must not return a short page when ops incidents sit between merchant incidents")
		require.Equal(t, billing.IncidentID(f.merchCritical), page1.Items[0].ID)
		require.Equal(t, billing.IncidentID(f.merchHigh1), page1.Items[1].ID)
		require.NotEmpty(t, page1.Next, "must include next cursor for remaining merchant incident")

		// Page 2 using cursor from page 1: must return the 3rd merchant incident and end pagination.
		rec, r = newReq(f.mid, http.MethodGet, "/v1/incidents?limit=2&cursor="+url.QueryEscape(page1.Next), "")
		ListIncidents(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var page2 billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page2))
		require.Len(t, page2.Items, 1)
		require.Equal(t, billing.IncidentID(f.merchHigh2), page2.Items[0].ID)
		require.Empty(t, page2.Next)
	})

	t.Run("ListIncidents returns both merchant and ops incidents for root across pages", func(t *testing.T) {
		f := seedMerchant(t)

		var collected []billing.IncidentID
		cursor := ""
		for {
			q := "/v1/incidents?limit=2"
			if cursor != "" {
				q += "&cursor=" + url.QueryEscape(cursor)
			}
			rec, r := newReq(f.mid, http.MethodGet, q, "")
			ListIncidents(allowRoot)(r)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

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
			billing.IncidentID(f.opsCritical),
			billing.IncidentID(f.merchCritical),
			billing.IncidentID(f.opsHigh1),
			billing.IncidentID(f.merchHigh1),
			billing.IncidentID(f.opsHigh2),
			billing.IncidentID(f.merchHigh2),
		}, collected)
	})

	t.Run("ListIncidents ids lookup hides ops incidents from non-root and returns them for root", func(t *testing.T) {
		f := seedMerchant(t)
		idsParam := billing.IncidentID(f.opsHigh1).String() + "," + billing.IncidentID(f.merchHigh1).String()

		rec, r := newReq(f.mid, http.MethodGet, "/v1/incidents?ids="+url.QueryEscape(idsParam), "")
		ListIncidents(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var merchPage billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &merchPage))
		require.Len(t, merchPage.Items, 1)
		require.Equal(t, billing.IncidentID(f.merchHigh1), merchPage.Items[0].ID)

		rec, r = newReq(f.mid, http.MethodGet, "/v1/incidents?ids="+url.QueryEscape(idsParam), "")
		ListIncidents(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var rootPage billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rootPage))
		require.Len(t, rootPage.Items, 2)
		require.Equal(t, billing.IncidentID(f.opsHigh1), rootPage.Items[0].ID)
		require.Equal(t, billing.IncidentID(f.merchHigh1), rootPage.Items[1].ID)
	})

	t.Run("ListIncidents type wildcard excludes ops incidents for non-root", func(t *testing.T) {
		f := seedMerchant(t)

		// usage.* matches UsageStoreBehind (ops) and UsageBatchExpired (merchant).
		rec, r := newReq(f.mid, http.MethodGet, "/v1/incidents?limit=10&type=usage.*", "")
		ListIncidents(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var merchPage billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &merchPage))
		require.Len(t, merchPage.Items, 1)
		require.Equal(t, incidents.UsageBatchExpired, merchPage.Items[0].Type)

		// Exact ops type returns empty for non-root, and returns the incident for root.
		rec, r = newReq(f.mid, http.MethodGet, "/v1/incidents?limit=10&type="+incidents.ReplicasDisagree, "")
		ListIncidents(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &merchPage))
		require.Empty(t, merchPage.Items)

		rec, r = newReq(f.mid, http.MethodGet, "/v1/incidents?limit=10&type="+incidents.ReplicasDisagree, "")
		ListIncidents(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var rootPage billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rootPage))
		require.Len(t, rootPage.Items, 1)
		require.Equal(t, billing.IncidentID(f.opsHigh1), rootPage.Items[0].ID)
	})

	t.Run("an authorization outage answers 503 rather than hiding ops incidents", func(t *testing.T) {
		f := seedMerchant(t)
		opsID, merchID := billing.IncidentID(f.opsHigh2).String(), billing.IncidentID(f.merchHigh1).String()
		for _, c := range []struct{ target, id string }{{"/v1/incidents?limit=10", ""}, {"/v1/incidents/" + opsID, opsID}} {
			rec, r := newReq(f.mid, http.MethodGet, c.target, "")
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
		rec, r := newReq(f.mid, http.MethodGet, "/v1/incidents/"+merchID, "")
		r.Request.SetPathValue("id", merchID)
		GetIncident(rootDown)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("single-incident endpoints return 404 for ops incidents to non-root and succeed for root", func(t *testing.T) {
		noopPerm := func(*httprequest.Request, billing.Permission, billing.Permission) error { return nil }
		noopStaff := func(*httprequest.Request, string, int64) error { return nil }
		noopHold := func(*httprequest.Request, gen.BillingIncident) bool { return true }

		f := seedMerchant(t)
		opsID := billing.IncidentID(f.opsHigh2).String()
		merchID := billing.IncidentID(f.merchHigh1).String()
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
				rec, r := newReq(f.mid, tc.method, tc.path, tc.body)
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
		rec, r := newReq(f.mid, http.MethodGet, "/v1/incidents/"+merchID, "")
		r.Request.SetPathValue("id", merchID)
		GetIncident(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var got billing.Incident
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Equal(t, billing.IncidentID(f.merchHigh1), got.ID)

		rec, r = newReq(f.mid, http.MethodGet, "/v1/incidents/"+merchID+"/items", "")
		r.Request.SetPathValue("id", merchID)
		ListIncidentItems(denyRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		// Root can read, list items, acknowledge, snooze, and reach action dispatch on ops incidents.
		rec, r = newReq(f.mid, http.MethodGet, "/v1/incidents/"+opsID, "")
		r.Request.SetPathValue("id", opsID)
		GetIncident(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Equal(t, billing.IncidentID(f.opsHigh2), got.ID)

		rec, r = newReq(f.mid, http.MethodGet, "/v1/incidents/"+opsID+"/items", "")
		r.Request.SetPathValue("id", opsID)
		ListIncidentItems(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var itemsPage billing.ListPage[billing.IncidentItem]
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &itemsPage))
		require.Len(t, itemsPage.Items, 1)

		rec, r = newReq(f.mid, http.MethodPost, "/v1/incidents/"+opsID+"/acknowledge", "")
		r.Request.SetPathValue("id", opsID)
		AcknowledgeIncident(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec, r = newReq(f.mid, http.MethodPost, "/v1/incidents/"+opsID+"/snooze", `{"until":"`+futureUntil+`"}`)
		r.Request.SetPathValue("id", opsID)
		SnoozeIncident(allowRoot)(r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		rec, r = newReq(f.mid, http.MethodPost, "/v1/incidents/"+opsID+"/actions/refund_charge", `{"reason":"test"}`)
		r.Request.SetPathValue("id", opsID)
		r.Request.SetPathValue("action", string(incidents.ActionRefundCharge))
		ActOnIncident(allowRoot, noopPerm, noopStaff)(r)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "root must pass loadIncident and hit incident_not_actionable rather than 404: %s", rec.Body.String())
		var errResp api.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		require.Equal(t, billing.CodeIncidentNotActionable, errResp.Error.Code)
	})
}
