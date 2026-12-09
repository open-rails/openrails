package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/merchants"
)

type stubConsoleAuth struct {
	root billingauth.Scope
	by   map[string]stubConsoleVerified
}

func (a stubConsoleAuth) RootScope(context.Context) (billingauth.Scope, error) { return a.root, nil }
func (a stubConsoleAuth) Authenticate(r *http.Request) (billingauth.Verified, error) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	v, ok := a.by[tok]
	if !ok {
		return nil, auth.ErrUnauthenticated
	}
	return v, nil
}

type stubConsoleVerified struct {
	id         billingauth.Identity
	boundScope billingauth.Scope
	perms      map[string]bool
}

func (v stubConsoleVerified) Identity() billingauth.Identity { return v.id }
func (v stubConsoleVerified) BoundScope() billingauth.Scope  { return v.boundScope }
func (v stubConsoleVerified) Can(_ context.Context, scope billingauth.Scope, perm string) (bool, error) {
	return v.perms[scope.ID+":"+perm], nil
}

type stubConsoleDirectory struct {
	issuer                string
	listActiveCalled      bool
	userMerchants         map[string][]billing.UserMerchant
	merchantScopes        map[billing.MerchantID]auth.Scope
	globalActiveMerchants []billing.MerchantID
}

func (d *stubConsoleDirectory) Issuer() string { return d.issuer }
func (d *stubConsoleDirectory) ListActiveMerchantIDs(context.Context, billing.PageRequest) (*billing.ListPage[billing.MerchantID], error) {
	d.listActiveCalled = true
	return &billing.ListPage[billing.MerchantID]{Items: d.globalActiveMerchants}, nil
}
func (d *stubConsoleDirectory) MerchantOfScope(context.Context, auth.Scope) (*merchants.Merchant, bool, error) {
	return nil, false, nil
}
func (d *stubConsoleDirectory) ListUserMerchants(_ context.Context, userID string) ([]billing.UserMerchant, error) {
	return d.userMerchants[userID], nil
}
func (d *stubConsoleDirectory) MerchantScope(_ context.Context, mid billing.MerchantID) (auth.Scope, error) {
	return d.merchantScopes[mid], nil
}

func TestConsoleMerchantsDeploymentConfigViewerDoesNotLeakDirectory(t *testing.T) {
	const issuer = "https://auth.example"
	rootScope := billingauth.Scope{Authority: issuer, ID: "root"}
	alphaID := billing.MerchantID(uuid.MustParse("11111111-1111-1111-1111-111111111111"))
	betaID := billing.MerchantID(uuid.MustParse("22222222-2222-2222-2222-222222222222"))
	alphaScope := billingauth.Scope{Authority: issuer, ID: alphaID.String()}

	interactive := func(sub string) billingauth.Identity {
		return billingauth.Identity{
			Issuer:      issuer,
			Subject:     sub,
			SubjectKind: billingauth.SubjectUser,
			Invoker:     billingauth.Invoker{Issuer: issuer, ID: sub},
			Credential:  billingauth.Credential{Kind: billingauth.CredentialSession, ID: "sess-" + sub},
		}
	}

	dir := &stubConsoleDirectory{
		issuer:                issuer,
		globalActiveMerchants: []billing.MerchantID{alphaID, betaID},
		userMerchants: map[string][]billing.UserMerchant{
			"viewer-no-merchants": nil,
			"admin-no-merchants":  nil,
			"viewer-with-alpha": {
				{ID: alphaID, Slug: "alpha", DisplayName: "Alpha", Role: "analyst"},
			},
		},
		merchantScopes: map[billing.MerchantID]auth.Scope{
			alphaID: alphaScope,
		},
	}

	s := &Server{
		auth: stubConsoleAuth{
			root: rootScope,
			by: map[string]stubConsoleVerified{
				"dc-viewer": {
					id: interactive("viewer-no-merchants"),
					perms: map[string]bool{
						"root:" + string(billing.RootDeploymentConfigRead): true,
					},
				},
				"dc-admin": {
					id: interactive("admin-no-merchants"),
					perms: map[string]bool{
						"root:" + string(billing.RootDeploymentConfigRead):   true,
						"root:" + string(billing.RootDeploymentConfigManage): true,
					},
				},
				"dc-viewer-with-alpha": {
					id: interactive("viewer-with-alpha"),
					perms: map[string]bool{
						"root:" + string(billing.RootDeploymentConfigRead):           true,
						alphaID.String() + ":" + string(billing.MerchantMetricsRead): true,
					},
				},
			},
		},
		consoleDir: dir,
	}

	call := func(token string) consoleMerchantPage {
		t.Helper()
		dir.listActiveCalled = false
		req := httptest.NewRequest(http.MethodGet, "/admin/merchants", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		s.consoleMerchants(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("token %q status = %d, want 200; body=%s", token, rec.Code, rec.Body.String())
		}
		var page consoleMerchantPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode page: %v", err)
		}
		return page
	}

	// RootDeploymentConfigViewer: root=false, deployment_config=read, data=[], global directory never queried.
	viewer := call("dc-viewer")
	if viewer.Root {
		t.Fatalf("dc-viewer got root=true, want false")
	}
	if viewer.DeploymentConfig != billing.AccessRead {
		t.Fatalf("dc-viewer deployment_config = %q, want %q", viewer.DeploymentConfig, billing.AccessRead)
	}
	if len(viewer.Data) != 0 {
		t.Fatalf("dc-viewer leaked merchants: %+v", viewer.Data)
	}
	if dir.listActiveCalled {
		t.Fatalf("dc-viewer must never query ListActiveMerchantIDs")
	}

	// RootDeploymentConfigAdmin: root=false, deployment_config=update, data=[], global directory never queried.
	admin := call("dc-admin")
	if admin.Root {
		t.Fatalf("dc-admin got root=true, want false")
	}
	if admin.DeploymentConfig != billing.AccessUpdate {
		t.Fatalf("dc-admin deployment_config = %q, want %q", admin.DeploymentConfig, billing.AccessUpdate)
	}
	if len(admin.Data) != 0 {
		t.Fatalf("dc-admin leaked merchants: %+v", admin.Data)
	}
	if dir.listActiveCalled {
		t.Fatalf("dc-admin must never query ListActiveMerchantIDs")
	}

	// RootDeploymentConfigViewer who is also a member of alpha: gets ONLY alpha, never beta.
	mixed := call("dc-viewer-with-alpha")
	if mixed.Root {
		t.Fatalf("dc-viewer-with-alpha got root=true, want false")
	}
	if mixed.DeploymentConfig != billing.AccessRead {
		t.Fatalf("dc-viewer-with-alpha deployment_config = %q, want %q", mixed.DeploymentConfig, billing.AccessRead)
	}
	if len(mixed.Data) != 1 || mixed.Data[0].ID != alphaID.String() {
		t.Fatalf("dc-viewer-with-alpha data = %+v, want only alpha (%s)", mixed.Data, alphaID)
	}
	if dir.listActiveCalled {
		t.Fatalf("dc-viewer-with-alpha must never query ListActiveMerchantIDs")
	}
}

func TestConsoleMerchantsExposesEnvironmentAndPairing(t *testing.T) {
	const issuer = "https://auth.example"
	rootScope := billingauth.Scope{Authority: issuer, ID: "root"}
	liveID := billing.MerchantID(uuid.MustParse("33333333-3333-3333-3333-333333333333"))
	testID := billing.MerchantID(uuid.MustParse("44444444-4444-4444-4444-444444444444"))
	soloID := billing.MerchantID(uuid.MustParse("55555555-5555-5555-5555-555555555555"))
	liveScope := billingauth.Scope{Authority: issuer, ID: liveID.String()}
	testScope := billingauth.Scope{Authority: issuer, ID: testID.String()}
	soloScope := billingauth.Scope{Authority: issuer, ID: soloID.String()}

	dir := &stubConsoleDirectory{
		issuer: issuer,
		userMerchants: map[string][]billing.UserMerchant{
			"staff-1": {
				{
					ID:               liveID,
					Slug:             "acme",
					Environment:      billing.MerchantEnvironmentLive,
					PairedMerchantID: &testID,
					DisplayName:      "Acme",
					Role:             "owner",
				},
				{
					ID:               testID,
					Slug:             "acme",
					Environment:      billing.MerchantEnvironmentTest,
					PairedMerchantID: &liveID,
					DisplayName:      "Acme",
					Role:             "owner",
				},
				{
					ID:          soloID,
					Slug:        "solo",
					Environment: billing.MerchantEnvironmentLive,
					DisplayName: "Solo",
					Role:        "support",
				},
			},
		},
		merchantScopes: map[billing.MerchantID]auth.Scope{
			liveID: liveScope,
			testID: testScope,
			soloID: soloScope,
		},
	}

	s := &Server{
		auth: stubConsoleAuth{
			root: rootScope,
			by: map[string]stubConsoleVerified{
				"staff": {
					id: billingauth.Identity{
						Issuer:      issuer,
						Subject:     "staff-1",
						SubjectKind: billingauth.SubjectUser,
						Invoker:     billingauth.Invoker{Issuer: issuer, ID: "staff-1"},
						Credential:  billingauth.Credential{Kind: billingauth.CredentialSession, ID: "sess-staff"},
					},
					perms: map[string]bool{
						liveID.String() + ":" + string(billing.MerchantMetricsRead):  true,
						testID.String() + ":" + string(billing.MerchantMetricsRead):  true,
						soloID.String() + ":" + string(billing.MerchantCustomerRead): true,
					},
				},
			},
		},
		consoleDir: dir,
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/merchants", nil)
	req.Header.Set("Authorization", "Bearer staff")
	rec := httptest.NewRecorder()
	s.consoleMerchants(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	var page consoleMerchantPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(page.Data) != 3 {
		t.Fatalf("len(data) = %d, want 3", len(page.Data))
	}
	if page.Data[0].Environment != billing.MerchantEnvironmentLive || page.Data[0].PairedMerchantID == nil || *page.Data[0].PairedMerchantID != testID.String() {
		t.Fatalf("live merchant = %+v, want live paired with %s", page.Data[0], testID)
	}
	if page.Data[1].Environment != billing.MerchantEnvironmentTest || page.Data[1].PairedMerchantID == nil || *page.Data[1].PairedMerchantID != liveID.String() {
		t.Fatalf("test merchant = %+v, want test paired with %s", page.Data[1], liveID)
	}
	if page.Data[2].Environment != billing.MerchantEnvironmentLive || page.Data[2].PairedMerchantID != nil {
		t.Fatalf("solo merchant = %+v, want unpaired live", page.Data[2])
	}
}

func TestConsoleCreateMerchantMapsConflictToHTTP409(t *testing.T) {
	const issuer = "https://auth.example"
	rootScope := billingauth.Scope{Authority: issuer, ID: "root"}
	s := &Server{
		auth: stubConsoleAuth{
			root: rootScope,
			by: map[string]stubConsoleVerified{
				"owner": {
					id: billingauth.Identity{
						Issuer:      issuer,
						Subject:     "owner-1",
						SubjectKind: billingauth.SubjectUser,
						Invoker:     billingauth.Invoker{Issuer: issuer, ID: "owner-1"},
						Credential:  billingauth.Credential{Kind: billingauth.CredentialSession, ID: "sess-owner"},
					},
					perms: map[string]bool{
						"root:" + string(billing.RootMerchantsCreate): true,
					},
				},
			},
		},
		consoleDir: &stubConsoleDirectory{issuer: issuer},
		provision: func(context.Context, billing.ProvisionMerchantParams) (*billing.ProvisionMerchantResult, error) {
			return nil, billing.ErrConflict
		},
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/merchants", strings.NewReader(`{"name":"wedged-shop"}`))
	req.Header.Set("Authorization", "Bearer owner")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.consoleCreateMerchant(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), string(billing.CodeResourceConflict)) {
		t.Fatalf("body = %s, want code %s", rec.Body.String(), billing.CodeResourceConflict)
	}
}
