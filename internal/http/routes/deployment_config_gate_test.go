package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	auth "github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/deploymentdocs"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/integrations/vault"
)

type dcStubRootAuth struct {
	root billingauth.Scope
	by   map[string]dcStubVerified
}

func (a dcStubRootAuth) RootScope(context.Context) (billingauth.Scope, error) { return a.root, nil }

func (a dcStubRootAuth) Authenticate(r *http.Request) (billingauth.Verified, error) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	v, ok := a.by[tok]
	if !ok {
		return nil, auth.ErrUnauthenticated
	}
	return v, nil
}

type dcStubVerified struct {
	id         billingauth.Identity
	boundScope billingauth.Scope
	perms      map[string]bool
}

func (v dcStubVerified) Identity() billingauth.Identity { return v.id }
func (v dcStubVerified) BoundScope() billingauth.Scope  { return v.boundScope }
func (v dcStubVerified) Can(_ context.Context, scope billingauth.Scope, perm string) (bool, error) {
	return v.perms[scope.ID+":"+perm], nil
}

type memDepSource struct {
	rev int64
	env deploymentdocs.Envelope
}

func (m *memDepSource) Writable() bool    { return true }
func (m *memDepSource) VaultPath() string { return "secret/data/openrails/deployment" }
func (m *memDepSource) Load(context.Context) (deploymentdocs.Stored, error) {
	if m.rev == 0 {
		return deploymentdocs.Stored{}, nil
	}
	return deploymentdocs.Stored{Found: true, Revision: m.rev, Envelope: m.env}, nil
}
func (m *memDepSource) LoadVersion(ctx context.Context, _ int64) (deploymentdocs.Stored, error) {
	return m.Load(ctx)
}
func (m *memDepSource) Metadata(context.Context) (vault.DocumentMetadata, error) {
	return vault.DocumentMetadata{}, nil
}
func (m *memDepSource) Put(_ context.Context, env deploymentdocs.Envelope, cas int64) (deploymentdocs.Stored, error) {
	if cas != m.rev {
		return deploymentdocs.Stored{}, &deploymentdocs.CASMismatchError{Expected: cas, Current: m.rev}
	}
	m.rev++
	m.env = env
	return deploymentdocs.Stored{Found: true, Revision: m.rev, Envelope: env}, nil
}

func TestAuthRootDeploymentConfigGateAndZeroMerchants(t *testing.T) {
	rootScope := billingauth.Scope{Authority: "https://auth.example", ID: "root"}
	merchantScope := billingauth.Scope{Authority: "https://auth.example", ID: "00000000-0000-0000-0000-000000000001"}

	authStub := dcStubRootAuth{
		root: rootScope,
		by: map[string]dcStubVerified{
			"merchant-bound": {
				id: billingauth.Identity{
					Issuer:      "https://auth.example",
					Subject:     "merchant-user",
					SubjectKind: billingauth.SubjectUser,
					Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "merchant-user"},
					Credential:  billingauth.Credential{Kind: billingauth.CredentialSession, ID: "sess-1"},
				},
				boundScope: merchantScope,
				// Even if Can somehow returned true on root, boundScope != root MUST refuse!
				perms: map[string]bool{
					"root:root:deployment-config:read":   true,
					"root:root:deployment-config:manage": true,
				},
			},
			"root-no-perm": {
				id: billingauth.Identity{
					Issuer:      "https://auth.example",
					Subject:     "root-other",
					SubjectKind: billingauth.SubjectUser,
					Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "root-other"},
					Credential:  billingauth.Credential{Kind: billingauth.CredentialSession, ID: "sess-2"},
				},
				perms: map[string]bool{
					"root:root:config:manage": true,
				},
			},
			"root-reader": {
				id: billingauth.Identity{
					Issuer:      "https://auth.example",
					Subject:     "root-viewer",
					SubjectKind: billingauth.SubjectUser,
					Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "root-viewer"},
					Credential:  billingauth.Credential{Kind: billingauth.CredentialSession, ID: "sess-3"},
				},
				perms: map[string]bool{
					"root:root:deployment-config:read": true,
				},
			},
			"root-machine": {
				id: billingauth.Identity{
					Issuer:      "https://auth.example",
					Subject:     "ci-bot",
					SubjectKind: billingauth.SubjectApplication,
					Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "ci-bot"},
					Credential:  billingauth.Credential{Kind: billingauth.CredentialAPIKey, ID: "key-1"},
				},
				perms: map[string]bool{
					"root:root:deployment-config:read":   true,
					"root:root:deployment-config:manage": true,
				},
			},
			"root-person": {
				id: billingauth.Identity{
					Issuer:      "https://auth.example",
					Subject:     "operator-1",
					Email:       "op@example.com",
					SubjectKind: billingauth.SubjectUser,
					Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "operator-1"},
					Credential:  billingauth.Credential{Kind: billingauth.CredentialSession, ID: "sess-4"},
				},
				perms: map[string]bool{
					"root:root:deployment-config:read":   true,
					"root:root:deployment-config:manage": true,
				},
			},
		},
	}

	logger := slog.New(slog.DiscardHandler)
	pins := map[string]config.LockSource{config.LockKeyRateLimitsPurchase: config.LockSourceConfigFile}
	cache := deploymentdocs.NewCache(logger, billing.DefaultConfig(), pins, &memDepSource{})
	defer cache.Close()

	// Note: rt.DB is nil (0 merchants, no Postgres needed for AuthRoot routes!).
	rt := &app.Runtime{
		Log:              logger,
		Config:           new(billing.DefaultConfig()),
		DeploymentConfig: cache,
	}

	table := &router.Table{Log: logger}
	RegisterStaffRoutes(logger, router.NewMux(table, "/v1", rt), rt, Options{
		Auth:   authStub,
		Groups: billing.RouteGroups{MerchantConfig: true},
	})
	handler := table.Handler()

	doReq := func(method, path, token, body string) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != "" {
			rdr = bytes.NewReader([]byte(body))
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	assertErrCode := func(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode billing.ErrorCode) {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("status = %d, want %d; body=%s", rec.Code, wantStatus, rec.Body.String())
		}
		var resp struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode error envelope: %v (%s)", err, rec.Body.String())
		}
		if resp.Error.Code != string(wantCode) {
			t.Fatalf("error.code = %q, want %q; body=%s", resp.Error.Code, wantCode, rec.Body.String())
		}
	}

	// 1. Unauthenticated -> 401
	assertErrCode(t, doReq(GET, "/v1/deployment/configuration", "", ""), http.StatusUnauthorized, billing.CodeAuthenticationRequired)

	// 2. Merchant-bound token -> 403 permission_required
	assertErrCode(t, doReq(GET, "/v1/deployment/configuration", "merchant-bound", ""), http.StatusForbidden, billing.CodePermissionRequired)
	assertErrCode(t, doReq(PATCH, "/v1/deployment/configuration", "merchant-bound", `{"pci_compliance":"saq_d"}`), http.StatusForbidden, billing.CodePermissionRequired)

	// 3. Root without deployment-config permission -> 403 permission_required
	assertErrCode(t, doReq(GET, "/v1/deployment/configuration", "root-no-perm", ""), http.StatusForbidden, billing.CodePermissionRequired)

	// 4. Root reader -> 200 on GET/history/export, 403 on PATCH/POST
	if rec := doReq(GET, "/v1/deployment/configuration", "root-reader", ""); rec.Code != http.StatusOK {
		t.Fatalf("reader GET failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(GET, "/v1/deployment/configuration/history", "root-reader", ""); rec.Code != http.StatusOK {
		t.Fatalf("reader history failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(GET, "/v1/deployment/configuration/export?clean=true", "root-reader", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/yaml") {
		t.Fatalf("reader export failed: %d ct=%s body=%s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	assertErrCode(t, doReq(PATCH, "/v1/deployment/configuration", "root-reader", `{"pci_compliance":"saq_d"}`), http.StatusForbidden, billing.CodePermissionRequired)
	assertErrCode(t, doReq(POST, "/v1/deployment/configuration/solana-cranker/generate", "root-reader", `{}`), http.StatusForbidden, billing.CodePermissionRequired)

	// 5. Non-person machine token holding root:deployment-config:manage -> 200 on GET, 403 person_required on PATCH/POST
	if rec := doReq(GET, "/v1/deployment/configuration", "root-machine", ""); rec.Code != http.StatusOK {
		t.Fatalf("machine GET failed: %d %s", rec.Code, rec.Body.String())
	}
	assertErrCode(t, doReq(PATCH, "/v1/deployment/configuration", "root-machine", `{"pci_compliance":"saq_d"}`), http.StatusForbidden, billing.CodePersonRequired)
	assertErrCode(t, doReq(POST, "/v1/deployment/configuration/solana-cranker/generate", "root-machine", `{}`), http.StatusForbidden, billing.CodePersonRequired)

	// 6. Interactive root person -> SAQ-D upgrade requires attest_saq_d + reason; works with 0 merchants!
	assertErrCode(t, doReq(PATCH, "/v1/deployment/configuration", "root-person", `{"expected_revision":0,"pci_compliance":"saq_d","reason":"enable saq_d"}`), http.StatusBadRequest, billing.CodeInvalidParam)
	assertErrCode(t, doReq(PATCH, "/v1/deployment/configuration", "root-person", `{"expected_revision":0,"pci_compliance":"saq_d","attest_saq_d":true}`), http.StatusBadRequest, billing.CodeInvalidParam)
	rec := doReq(PATCH, "/v1/deployment/configuration", "root-person", `{"expected_revision":0,"pci_compliance":"saq_d","attest_saq_d":true,"reason":"enable saq_d"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("person PATCH failed: %d %s", rec.Code, rec.Body.String())
	}
	var state billing.DeploymentConfigurationState
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if state.Revision != 1 || state.Effective.PCICompliance != billing.PCIComplianceSAQD {
		t.Fatalf("unexpected PATCH state: %+v", state)
	}

	// Locked field returns 409 config_field_locked.
	assertErrCode(t, doReq(PATCH, "/v1/deployment/configuration", "root-person", `{"expected_revision":1,"rate_limits":{"purchase":{"requests_per_minute":5}}}`), http.StatusConflict, billing.CodeConfigFieldLocked)

	// Stale revision returns 409 revision_mismatch.
	assertErrCode(t, doReq(PATCH, "/v1/deployment/configuration", "root-person", `{"expected_revision":0,"pci_compliance":"saq_a"}`), http.StatusConflict, billing.CodeRevisionMismatch)

	// GenerateSolanaCranker returns 200 and arms rebilling.
	rec = doReq(POST, "/v1/deployment/configuration/solana-cranker/generate", "root-person", `{"expected_revision":1}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("person POST generate failed: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if state.Revision != 2 || !state.Effective.SolanaRebillingArmed || len(state.Effective.Solana.Crankers) != 1 || state.Effective.Solana.Crankers[0].PublicKey == "" {
		t.Fatalf("unexpected generate state: %+v", state)
	}

	// Read-only deployment returns 405 deployment_config_read_only on PATCH & POST.
	rt.DeploymentConfig = deploymentdocs.NewCache(logger, billing.DefaultConfig(), nil, deploymentdocs.ReadOnlySource{})
	assertErrCode(t, doReq(PATCH, "/v1/deployment/configuration", "root-person", `{"pci_compliance":"saq_d"}`), http.StatusMethodNotAllowed, billing.CodeDeploymentConfigReadOnly)
	assertErrCode(t, doReq(POST, "/v1/deployment/configuration/solana-cranker/generate", "root-person", `{}`), http.StatusMethodNotAllowed, billing.CodeDeploymentConfigReadOnly)
}

type merchantOnlyCatalogAuth struct {
	dcStubRootAuth
}

func (merchantOnlyCatalogAuth) KnownPermission(name string) bool {
	return strings.HasPrefix(name, "merchant:")
}

func TestRegisterStaffRoutesMerchantOnlyPermissionCatalogSkipsAuthRoot(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	cache := deploymentdocs.NewCache(logger, billing.DefaultConfig(), nil, &memDepSource{})
	defer cache.Close()

	rt := &app.Runtime{
		Log:              logger,
		Config:           new(billing.DefaultConfig()),
		DeploymentConfig: cache,
	}

	table := &router.Table{Log: logger}
	// Must NOT panic when the host PermissionCatalog only declares merchant:* permissions.
	RegisterStaffRoutes(logger, router.NewMux(table, "/v1", rt), rt, Options{
		Auth: merchantOnlyCatalogAuth{
			dcStubRootAuth: dcStubRootAuth{
				root: billingauth.Scope{Authority: "https://auth.example", ID: "root"},
			},
		},
		Groups: billing.RouteGroups{MerchantConfig: true},
	})

	// AuthRoot deployment config route is skipped (404).
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(GET, "/v1/deployment/configuration", nil)
	table.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when AuthRoot routes are skipped, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestHostGateAdmitRejectsAuthRoot(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	g := NewHostGate(&app.Runtime{
		Log:    logger,
		Config: new(billing.DefaultConfig()),
	})
	var rootRoute Route
	for _, r := range Catalog() {
		if r.Auth == AuthRoot {
			rootRoute = r
			break
		}
	}
	if rootRoute.Path == "" {
		t.Fatal("expected at least one AuthRoot route in Catalog")
	}
	if _, _, err := g.Admit(context.Background(), rootRoute.Key(), billing.MerchantID{}, nil, 0, nil); err == nil {
		t.Fatal("HostGate.Admit must reject AuthRoot routes")
	}
}

func TestDeploymentConfigAuthRootRefusesSpoofedHostIdentity(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	cache := deploymentdocs.NewCache(logger, billing.DefaultConfig(), nil, &memDepSource{})
	defer cache.Close()

	rootScope := billingauth.Scope{Authority: "https://auth.example", ID: "root"}
	authStub := dcStubRootAuth{
		root: rootScope,
		by: map[string]dcStubVerified{
			"spoofed-host-no-perms": {
				id: billingauth.Identity{
					Issuer:      billingauth.HostIssuer,
					Subject:     hostSubject,
					SubjectKind: billingauth.SubjectApplication,
					Invoker:     billingauth.Invoker{Issuer: billingauth.HostIssuer, ID: hostSubject},
				},
			},
			"spoofed-host-with-perm": {
				id: billingauth.Identity{
					Issuer:      billingauth.HostIssuer,
					Subject:     hostSubject,
					SubjectKind: billingauth.SubjectApplication,
					Invoker:     billingauth.Invoker{Issuer: billingauth.HostIssuer, ID: hostSubject},
				},
				perms: map[string]bool{
					"root:" + string(billing.RootDeploymentConfigManage): true,
				},
			},
		},
	}

	rt := &app.Runtime{
		Log:              logger,
		Config:           new(billing.DefaultConfig()),
		DeploymentConfig: cache,
	}
	table := &router.Table{Log: logger}
	RegisterStaffRoutes(logger, router.NewMux(table, "/v1", rt), rt, Options{
		Auth:   authStub,
		Groups: billing.RouteGroups{MerchantConfig: true},
	})
	handler := table.Handler()

	doReq := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Spoofed HostIssuer/hostSubject without in-process HostPrincipal context MUST NOT bypass root permission check.
	rec := doReq(GET, "/v1/deployment/configuration", "spoofed-host-no-perms", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("spoofed host GET status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
	// Even with root:deployment-config:manage, spoofed HostIssuer/hostSubject is an application and MUST NOT bypass Person gate.
	rec = doReq(PATCH, "/v1/deployment/configuration", "spoofed-host-with-perm", `{"rate_limits":{"webhook":{"requests_per_minute":50}}}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), string(billing.CodePersonRequired)) {
		t.Fatalf("spoofed host PATCH status = %d, want 403 person_required (%s)", rec.Code, rec.Body.String())
	}
}

func TestDeploymentConfigAdminRateLimitEnforcedOnAuthRoot(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	cache := deploymentdocs.NewCache(logger, billing.DefaultConfig(), nil, &memDepSource{})
	defer cache.Close()

	rootScope := billingauth.Scope{Authority: "https://auth.example", ID: "root"}
	authStub := dcStubRootAuth{
		root: rootScope,
		by: map[string]dcStubVerified{
			"root-person": {
				id: billingauth.Identity{
					Issuer:      "https://auth.example",
					Subject:     "op-rate-limited",
					SubjectKind: billingauth.SubjectUser,
					Invoker:     billingauth.Invoker{Issuer: "https://auth.example", ID: "op-rate-limited"},
					Credential:  billingauth.Credential{Kind: billingauth.CredentialSession, ID: "sess-rate-limit"},
				},
				perms: map[string]bool{
					"root:" + string(billing.RootDeploymentConfigManage): true,
				},
			},
		},
	}

	abuse := abusestate.New(logger, nil)
	rt := &app.Runtime{
		Log:              logger,
		Config:           new(billing.DefaultConfig()),
		DeploymentConfig: cache,
		AbuseState:       abuse,
	}
	table := &router.Table{Log: logger}
	RegisterStaffRoutes(logger, router.NewMux(table, "/v1", rt), rt, Options{
		Auth:         authStub,
		Groups:       billing.RouteGroups{MerchantConfig: true},
		AdminLimiter: middleware.NewAdminOperationLimiter(logger, abuse),
	})
	handler := table.Handler()

	var limited bool
	for i := 0; i < 12; i++ {
		req := httptest.NewRequest(PATCH, "/v1/deployment/configuration", strings.NewReader(`{"rate_limits":{"webhook":{"requests_per_minute":100}}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer root-person")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			if !strings.Contains(rec.Body.String(), string(billing.CodeRateLimitExceeded)) {
				t.Fatalf("429 response missing rate_limit_exceeded: %s", rec.Body.String())
			}
			limited = true
			break
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("attempt %d: unexpected status %d (%s)", i, rec.Code, rec.Body.String())
		}
	}
	if !limited {
		t.Fatal("expected AdminOperationLimiter to rate limit PATCH /v1/deployment/configuration after 10/min")
	}
}
