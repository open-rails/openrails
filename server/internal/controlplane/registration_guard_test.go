package controlplane

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-rails/authkit/iam"
)

func TestRegistrationGuard(t *testing.T) {
	postRemoteApp := iam.Route{Method: http.MethodPost, Path: "/auth/v1/groups/{group_id}/remote-applications"}
	patchRemoteApp := iam.Route{Method: http.MethodPatch, Path: "/auth/v1/groups/{group_id}/remote-applications/{id}"}
	postOAuthClient := iam.Route{Method: http.MethodPost, Path: "/auth/v1/groups/{group_id}/oauth-clients"}
	patchOAuthClient := iam.Route{Method: http.MethodPatch, Path: "/auth/v1/groups/{group_id}/oauth-clients/{client_id}"}

	serve := func(t *testing.T, route iam.Route, lookup RemoteAppIssuer, body string, pathValues map[string]string) (int, string, bool, string) {
		t.Helper()
		var reached bool
		var downstreamBody string
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reached = true
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read downstream body: %v", err)
			}
			downstreamBody = string(raw)
			w.WriteHeader(http.StatusOK)
		})
		handler := RegistrationGuard(lookup)(route, next)
		req := httptest.NewRequest(route.Method, "/test", strings.NewReader(body))
		for k, v := range pathValues {
			req.SetPathValue(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String(), reached, downstreamBody
	}

	t.Run("mixed-case and unicode-folded keys are refused", func(t *testing.T) {
		cases := []struct {
			name  string
			route iam.Route
			body  string
			code  string
		}{
			{
				name:  "POST remote-app uppercase JWKS_URI",
				route: postRemoteApp,
				body:  `{"issuer":"https://app.example.com","JWKS_URI":"http://169.254.169.254/latest/meta-data"}`,
				code:  "invalid_remote_application",
			},
			{
				name:  "POST remote-app mixed-case ISSUER with no keys",
				route: postRemoteApp,
				body:  `{"ISSUER":"http://127.0.0.1:8200"}`,
				code:  "invalid_remote_application",
			},
			{
				name:  "POST remote-app long-s folded jwk_uri",
				route: postRemoteApp,
				body:  "{\"issuer\":\"https://app.example.com\",\"jwk\u017f_uri\":\"http://127.0.0.1:8200/jwks\"}",
				code:  "invalid_remote_application",
			},
			{
				name:  "POST remote-app kelvin-sign folded jwks_uri",
				route: postRemoteApp,
				body:  "{\"issuer\":\"https://app.example.com\",\"jw\u212as_uri\":\"http://127.0.0.1:8200/jwks\"}",
				code:  "invalid_remote_application",
			},
			{
				name:  "PATCH remote-app mixed-case JWKS_URI",
				route: patchRemoteApp,
				body:  `{"Jwks_Uri":"http://127.0.0.1:8200/jwks"}`,
				code:  "invalid_remote_application",
			},
			{
				name:  "POST oauth-client mixed-case Backchannel_Logout_URI",
				route: postOAuthClient,
				body:  `{"Backchannel_Logout_URI":"http://127.0.0.1:8200/logout"}`,
				code:  "invalid_oauth_client",
			},
			{
				name:  "PATCH oauth-client mixed-case JWKS_URI",
				route: patchOAuthClient,
				body:  `{"JWKS_URI":"https://10.0.0.1/jwks.json"}`,
				code:  "invalid_oauth_client",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				status, resp, reached, _ := serve(t, tc.route, nil, tc.body, nil)
				if reached {
					t.Fatalf("expected guard refusal, downstream handler ran (status %d)", status)
				}
				if status != http.StatusBadRequest || !strings.Contains(resp, tc.code) {
					t.Fatalf("got status %d body %q, want 400 containing %q", status, resp, tc.code)
				}
			})
		}
	})

	t.Run("duplicate case-folded keys are refused", func(t *testing.T) {
		cases := []struct {
			name  string
			route iam.Route
			body  string
		}{
			{
				name:  "lower and upper JWKS_URI",
				route: postRemoteApp,
				body:  `{"issuer":"https://app.example.com","jwks_uri":"https://good.example.com/jwks","JWKS_URI":"http://169.254.169.254/"}`,
			},
			{
				name:  "exact duplicate jwks_uri",
				route: postRemoteApp,
				body:  `{"issuer":"https://app.example.com","jwks_uri":"http://169.254.169.254/","jwks_uri":"https://good.example.com/jwks"}`,
			},
			{
				name:  "duplicate backchannel_logout_uri",
				route: postOAuthClient,
				body:  `{"backchannel_logout_uri":"https://good.example.com/logout","BACKCHANNEL_LOGOUT_URI":"http://127.0.0.1/logout"}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				status, resp, reached, _ := serve(t, tc.route, nil, tc.body, nil)
				if reached {
					t.Fatalf("expected duplicate key refusal, downstream handler ran")
				}
				if status != http.StatusBadRequest {
					t.Fatalf("got status %d body %q, want 400", status, resp)
				}
			})
		}
	})

	t.Run("malformed JSON fails closed", func(t *testing.T) {
		for _, body := range []string{
			``,
			`{`,
			`{"jwks_uri":`,
			`null`,
			`[]`,
			`"hello"`,
			`{"issuer":"https://app.example.com"}{"extra":true}`,
			`{"issuer":"https://app.example.com","jwks_uri":123}`,
			`{"issuer":"https://app.example.com","public_keys":"not-an-array"}`,
		} {
			status, resp, reached, _ := serve(t, postRemoteApp, nil, body, nil)
			if reached {
				t.Fatalf("body %q: expected fail-closed refusal, downstream handler ran", body)
			}
			if status != http.StatusBadRequest || !strings.Contains(resp, "invalid_remote_application") {
				t.Fatalf("body %q: got status %d body %q, want 400 invalid_remote_application", body, status, resp)
			}
		}
	})

	t.Run("whitespace jwks_uri or empty spaced public_keys checks issuer on POST", func(t *testing.T) {
		for _, body := range []string{
			`{"issuer":"http://127.0.0.1:9","jwks_uri":"   "}`,
			`{"issuer":"http://127.0.0.1:9","public_keys":[ ]}`,
		} {
			status, resp, reached, _ := serve(t, postRemoteApp, nil, body, nil)
			if reached {
				t.Fatalf("body %q: expected refusal, downstream handler ran", body)
			}
			if status != http.StatusBadRequest || !strings.Contains(resp, "invalid_remote_application") {
				t.Fatalf("body %q: got status %d body %q, want 400", body, status, resp)
			}
		}
	})

	t.Run("PATCH remote-application clearing key source validates stored issuer", func(t *testing.T) {
		privateLookup := func(_ context.Context, groupID, appID string) (string, error) {
			if groupID != "grp-1" || appID != "app-1" {
				return "", iam.ErrRemoteApplicationNotFound
			}
			return "http://127.0.0.1:9000", nil
		}
		publicLookup := func(_ context.Context, groupID, appID string) (string, error) {
			return "https://app.example.com", nil
		}
		errLookup := func(_ context.Context, _, _ string) (string, error) {
			return "", errors.New("db unavailable")
		}
		ids := map[string]string{"group_id": "grp-1", "id": "app-1"}

		// Clearing static keys or jwks_uri on an app with a private issuer is refused.
		for _, body := range []string{
			`{"public_keys":[]}`,
			`{"PUBLIC_KEYS":[ ]}`,
			`{"jwks_uri":""}`,
			`{"JWKS_URI":"   "}`,
		} {
			status, resp, reached, _ := serve(t, patchRemoteApp, privateLookup, body, ids)
			if reached {
				t.Fatalf("body %q: expected refusal for private stored issuer, downstream handler ran", body)
			}
			if status != http.StatusBadRequest || !strings.Contains(resp, "invalid_remote_application") {
				t.Fatalf("body %q: got status %d body %q, want 400", body, status, resp)
			}
		}

		// Clearing without a lookup or when lookup errors fails closed.
		for name, lookup := range map[string]RemoteAppIssuer{"nil": nil, "error": errLookup} {
			status, _, reached, _ := serve(t, patchRemoteApp, lookup, `{"public_keys":[]}`, ids)
			if reached || status != http.StatusBadRequest {
				t.Fatalf("lookup %s: got status %d reached=%v, want 400 refused", name, status, reached)
			}
		}

		// Clearing on an app with a public HTTPS issuer is allowed.
		for _, body := range []string{`{"public_keys":[]}`, `{"jwks_uri":""}`} {
			status, resp, reached, downstream := serve(t, patchRemoteApp, publicLookup, body, ids)
			if !reached || status != http.StatusOK || downstream != body {
				t.Fatalf("body %q: got status %d reached=%v body=%q downstream=%q, want 200", body, status, reached, resp, downstream)
			}
		}

		// Non-clearing PATCHes on a private-issuer app remain allowed.
		for _, body := range []string{
			`{"enabled":false}`,
			`{"public_keys":null}`,
			`{"jwks_uri":null}`,
			`{"jwks_uri":"https://keys.example.com/jwks.json"}`,
			`{"public_keys":[{"kid":"k1","public_key_pem":"pem"}]}`,
		} {
			status, resp, reached, _ := serve(t, patchRemoteApp, privateLookup, body, ids)
			if !reached || status != http.StatusOK {
				t.Fatalf("body %q: got status %d reached=%v body=%q, want 200", body, status, reached, resp)
			}
		}

		// Unknown app id passes through so AuthKit returns 404 without leaking.
		status, _, reached, _ := serve(t, patchRemoteApp, privateLookup, `{"public_keys":[]}`, map[string]string{"group_id": "grp-1", "id": "missing"})
		if !reached || status != http.StatusOK {
			t.Fatalf("missing app: got status %d reached=%v, want pass-through", status, reached)
		}
	})

	t.Run("valid payloads pass through with original body intact", func(t *testing.T) {
		body := `{"issuer":"https://app.example.com","jwks_uri":"https://app.example.com/jwks.json"}`
		status, _, reached, downstream := serve(t, postRemoteApp, nil, body, nil)
		if !reached || status != http.StatusOK || downstream != body {
			t.Fatalf("got status %d reached=%v downstream=%q, want 200 with original body", status, reached, downstream)
		}
	})
}
