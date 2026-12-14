//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	internalengine "github.com/open-rails/openrails/internal/engine"
	gateholds "github.com/open-rails/openrails/internal/holds"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// gateRefusals are the codes the route gate refuses with before a handler
// runs; any other answer is the admitted request's own.
var gateRefusals = []string{
	"authentication_required", "permission_required", "application_required", "merchant_unresolved",
	"invoker_scoped_principal", "authentication_unavailable", "authorization_unavailable",
	"credential_expired", "credential_revoked",
}

var routeWildcard = regexp.MustCompile(`\{[^}]+\}`)

// probeRoute sends route's request with credential, each path wildcard a
// UUID and a write's body an empty object, and answers its status and code.
func probeRoute(t *testing.T, a *authorityWorld, route httproutes.Route, credential string) (int, string) {
	t.Helper()
	var body any
	if route.Method != http.MethodGet && route.Method != http.MethodDelete {
		body = map[string]any{}
	}
	status, raw := a.request(t, route.Method, routeWildcard.ReplaceAllString(route.Path, "11111111-1111-4111-8111-111111111111"), credential, body)
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &envelope)
	return status, envelope.Error.Code
}

// gateRefused reports an answer of the route gate, not of the handler.
func gateRefused(status int, code string) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden && code == "" || slices.Contains(gateRefusals, code)
}

// roleKey is a new API key of alpha's, an application holding exactly perms
// there through a custom role named name.
func roleKey(t *testing.T, a *authorityWorld, name string, perms ...billing.Permission) string {
	t.Helper()
	granted := make([]iam.Perm, 0, len(perms))
	for _, p := range perms {
		granted = append(granted, mustPermission(t, string(p)))
	}
	role, err := a.auth.Groups().CreateRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewGroupRole{Name: name, Permissions: granted})
	require.NoError(t, err)
	key, err := a.auth.APIKeys().Create(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewAPIKey{Name: name, Role: role.Name})
	require.NoError(t, err)
	return key.Secret
}

// merchantPermissions are billing.Permissions' merchant: names but those
// left out.
func merchantPermissions(out ...billing.Permission) []billing.Permission {
	var kept []billing.Permission
	for _, p := range billing.Permissions() {
		if p.Persona() == billing.MerchantGroupPersona && !slices.Contains(out, p) {
			kept = append(kept, p)
		}
	}
	return kept
}

func roleName(prefix string, p billing.Permission) string {
	return prefix + "-" + p.Resource() + "-" + p.Action()
}

// catalogProbe is a world's credentials for probing the route catalog: per
// merchant: name a key holding every other one and a key holding it alone;
// per root: name a person holding it alone (with root:admin-rate-limits:unlock,
// which only the hold clear asks for) and a person holding every other root:
// name.
type catalogProbe struct {
	*authorityWorld
	twins, others                     map[billing.Permission]iam.Role
	lacking, holding, twin, otherRoot map[billing.Permission]string
}

func newCatalogProbe(t *testing.T, configure ...func(*world)) *catalogProbe {
	t.Helper()
	p := &catalogProbe{twins: map[billing.Permission]iam.Role{}, others: map[billing.Permission]iam.Role{},
		lacking: map[billing.Permission]string{}, holding: map[billing.Permission]string{}, twin: map[billing.Permission]string{}, otherRoot: map[billing.Permission]string{}}
	var roots []billing.Permission
	for _, perm := range billing.Permissions() {
		if perm.Persona() == "root" {
			roots = append(roots, perm)
		}
	}
	p.authorityWorld = newAuthorityWorldWithAuth(t, func(c *authkit.Config) {
		for _, root := range roots {
			if root == billing.RootAdminRateLimitsUnlock {
				continue
			}
			p.twins[root] = c.Roles.Root.Role(roleName("twin", root), mustPermission(t, string(root)), mustPermission(t, string(billing.RootAdminRateLimitsUnlock)))
			var rest []iam.Grant
			for _, other := range roots {
				if other != root {
					rest = append(rest, mustPermission(t, string(other)))
				}
			}
			p.others[root] = c.Roles.Root.Role(roleName("others", root), rest...)
		}
	}, append([]func(*world){func(w *world) { w.deps.UserInfo = nil }}, configure...)...)
	return p
}

// credential is cache's credential for perm, minted once.
func credential(cache map[billing.Permission]string, perm billing.Permission, mint func() string) string {
	if _, ok := cache[perm]; !ok {
		cache[perm] = mint()
	}
	return cache[perm]
}

// rootPerson signs in a new person holding role in the root scope only.
func (p *catalogProbe) rootPerson(t *testing.T, role iam.Role) string {
	t.Helper()
	user := authtest.NewUser(t, p.auth)
	authtest.GrantRole(t, p.auth, iam.RootGroup(), iam.UserSubject(user.ID), role)
	return signIn(t, p.auth, user).AccessToken
}

// probe sends every mounted catalog route on a tier that checks a permission:
// a key with every merchant: name but its own, and a person with every root:
// name but its own, are refused; a person holding its root: name alone is
// admitted on a merchant route and refused application_required on a
// programmatic one, where a key holding its merchant: name alone is admitted.
// It answers how many it probed and the keys the world leaves unmounted.
func (p *catalogProbe) probe(t *testing.T) (int, []string) {
	t.Helper()
	groups := embedded.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Metrics: true, Programmatic: true}
	mountedRoutes, err := p.engine.Routes(embedded.Routes{Auth: p.auth.Authenticator(), RouteGroups: groups})
	require.NoError(t, err)
	mounted := map[string]bool{}
	for _, route := range mountedRoutes {
		mounted[route.Method+" "+route.Path] = true
	}
	checked, unmounted := 0, []string{}
	for _, route := range httproutes.Catalog() {
		pair := route.Needs()
		switch route.Auth {
		case httproutes.AuthMerchant, httproutes.AuthApplication:
			require.Len(t, pair.Names(), 2, "%s names its merchant: and root: permission", route.Key())
		case httproutes.AuthRoot:
			require.Empty(t, pair.Merchant, "%s is root-only and names no merchant: permission", route.Key())
			require.NotEmpty(t, pair.Root, "%s names its root: permission", route.Key())
		default:
			require.Empty(t, pair.Names(), "%s's tier checks no permission", route.Key())
			continue
		}
		if !mounted[route.Key()] {
			unmounted = append(unmounted, route.Key())
			continue
		}
		checked++
		refused := func(credential string, code billing.ErrorCode, who string) {
			t.Helper()
			status, got := probeRoute(t, p.authorityWorld, route, credential)
			require.Equal(t, http.StatusForbidden, status, "%s admitted %s (%s)", route.Key(), who, got)
			if got != "" {
				require.Equal(t, string(code), got, route.Key())
			}
		}
		if route.Auth == httproutes.AuthRoot {
			refused(p.alphaKey.Secret, billing.CodePermissionRequired, "a merchant key")
			person := credential(p.twin, pair.Root, func() string { return p.rootPerson(t, p.twins[pair.Root]) })
			others := credential(p.otherRoot, pair.Root, func() string { return p.rootPerson(t, p.others[pair.Root]) })
			refused(others, billing.CodePermissionRequired, "a person with every root: name but "+string(pair.Root))
			status, code := probeRoute(t, p.authorityWorld, route, person)
			require.False(t, gateRefused(status, code), "%s refused its root permission %s: %d %s", route.Key(), pair.Root, status, code)
			continue
		}
		person := credential(p.twin, pair.Root, func() string { return p.rootPerson(t, p.twins[pair.Root]) })
		others := credential(p.otherRoot, pair.Root, func() string { return p.rootPerson(t, p.others[pair.Root]) })
		refused(credential(p.lacking, pair.Merchant, func() string {
			return roleKey(t, p.authorityWorld, roleName("lacks", pair.Merchant), merchantPermissions(pair.Merchant)...)
		}), billing.CodePermissionRequired, "a key without "+string(pair.Merchant))
		if route.Auth == httproutes.AuthMerchant {
			refused(others, billing.CodePermissionRequired, "a person with every root: name but "+string(pair.Root))
			status, code := probeRoute(t, p.authorityWorld, route, person)
			require.False(t, gateRefused(status, code), "%s refused its root twin %s: %d %s", route.Key(), pair.Root, status, code)
			continue
		}
		// A programmatic route takes an application: a person is refused
		// whatever it holds. An AuthKit application is bound to its own
		// group, so its merchant: name is what admits it.
		refused(person, billing.CodeApplicationRequired, "a person holding "+string(pair.Root))
		refused(others, billing.CodeApplicationRequired, "a person with every other root: name")
		key := credential(p.holding, pair.Merchant, func() string {
			return roleKey(t, p.authorityWorld, roleName("holds", pair.Merchant), pair.Merchant)
		})
		status, code := probeRoute(t, p.authorityWorld, route, key)
		require.False(t, gateRefused(status, code), "%s refused an application holding %s: %d %s", route.Key(), pair.Merchant, status, code)
	}
	return checked, unmounted
}

func TestRoutePermissions(t *testing.T) {
	t.Run("OR-J01-S20/every-route-refuses-a-credential-without-its-permission", func(t *testing.T) {
		// A file-configured merchant mounts every gated route but these; a new
		// one this world leaves out is named here.
		checked, unmounted := newCatalogProbe(t).probe(t)
		require.ElementsMatch(t, []string{
			"PUT /v1/card-vaults/{key}",
			"PUT /v1/tax-providers/{key}",
			"PUT /v1/shipping-providers/{key}",
			"POST /v1/psps",
			"PATCH /v1/psps/{id}",
			"DELETE /v1/psps/{id}",
			"PATCH /v1/configuration",
		}, unmounted)
		require.Greater(t, checked, 100, "the catalog's gated routes are mounted and probed")

		// With Vault-held configuration every gated route mounts: the
		// configuration edits are probed too.
		addr, token := os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"), os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN")
		require.NotEmpty(t, addr, "the configuration edits need real Vault")
		require.NotEmpty(t, token)
		t.Setenv(vaulttest.AddrEnv, addr)
		t.Setenv(vaulttest.TokenEnv, token)
		vault := vaulttest.New(t)
		all, none := newCatalogProbe(t, func(w *world) {
			w.cfg.Vault = vault.Config()
			w.deps.Vault = vault.Client()
		}).probe(t)
		require.Empty(t, none, "every gated route mounts with Vault")
		require.Equal(t, checked+len(unmounted), all)
		t.Logf("probed %d and %d mounted routes of the catalog", checked, all)
	})
	t.Run("OR-J01-S21/a-config-only-credential-cannot-approve-a-refund", func(t *testing.T) {
		a := newAuthorityWorld(t)
		refund := raiseRecommendation(t, a, "ownership:refund", recommend.RefundChargeOffer(billing.PaymentID(uuid.New()), 0, billing.RefundDuplicate))
		before, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", refund)
		require.NoError(t, err)

		config := consoleStaff(t, a, "config-only", billing.MerchantConfigRead, billing.MerchantConfigManage)
		status, raw := actOn(t, a, config, refund, incidents.ActionRefundCharge, billing.IncidentActionParams{Items: []string{"ownership:refund"}, Reason: "refund the later purchase"})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		after, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", refund)
		require.NoError(t, err)
		require.Equal(t, before.Status, after.Status, "a refused action leaves the incident as it was")
		require.Equal(t, before.OpenItems, after.OpenItems)
		// A resolution that touches no customer stays the configuration's.
		raiseRecommendation(t, a, "ownership:acknowledge", recommend.Offers{})
		status, raw = a.request(t, "POST", "/v1/incidents/"+refund.String()+"/resolve", config, billing.ResolveIncidentParams{Item: "ownership:acknowledge", Reason: "acknowledged"})
		require.Equal(t, http.StatusOK, status, string(raw))

		// Holding customer support's manage permission too, the action runs,
		// and finds no such payment.
		both := consoleStaff(t, a, "config-and-support", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw = actOn(t, a, both, refund, incidents.ActionRefundCharge, billing.IncidentActionParams{Items: []string{"ownership:refund"}, Reason: "refund the later purchase"})
		require.NotEqual(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_param"`)
	})
	t.Run("OR-J01-S23/an-incident-approval-spends-its-actions-operation-limit", func(t *testing.T) {
		a := newAuthorityWorld(t)
		// Windows are minute-aligned: count them on the world's clock, which
		// stands still.
		internalengine.Graph(a.engine).Runtime.AbuseState.SetClock(a.clock.Now)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "limited", DisplayName: "Limited"})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		person := consoleStaff(t, a, "support-person", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		// A full batch of grants spends the person's grant limit for the minute.
		hours := 1
		items := make([]billing.CreateEntitlementGrantParams, billing.MaxBatchItems)
		for i := range items {
			items[i] = billing.CreateEntitlementGrantParams{CustomerID: customer, ProductID: product.ID, Hours: &hours}
		}
		status, raw := a.request(t, "POST", "/v1/entitlement-grants/batch", person, billing.CreateEntitlementGrantBatchParams{Items: items}, map[string]string{"Idempotency-Key": uuid.NewString()})
		require.NotEqual(t, http.StatusTooManyRequests, status, string(raw))
		// Approving a grant grants a product too, so it spends the same limit
		// and is refused.
		grant := raiseRecommendationOn(t, a, incidents.AccessUnjustified, "ownership:grant", recommend.GrantAccessOffer(customer, product.ID, "legitimize"))
		status, raw = actOn(t, a, person, grant, incidents.ActionGrantAccess, billing.IncidentActionParams{Reason: "legitimize"})
		require.Equal(t, http.StatusTooManyRequests, status, string(raw))
		require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
		open, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", grant)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentOpen, open.Status, "a refused action leaves the incident open")
	})
	t.Run("OR-J01-S71/an-incident-grant-spends-one-operation-per-item-it-names", func(t *testing.T) {
		a := newAuthorityWorld(t)
		// Windows are minute-aligned: count them on the world's clock, which
		// stands still.
		internalengine.Graph(a.engine).Runtime.AbuseState.SetClock(a.clock.Now)
		customer := customerOf(a.alice)
		product := func(key string) billing.ProductID {
			t.Helper()
			created, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key})
			require.NoError(t, err)
			return created.ID
		}
		person := consoleStaff(t, a, "support-person", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		// approve approves grant_access on the items named, answering the
		// Retry-After too.
		approve := func(id billing.IncidentID, items ...string) (int, string, []byte) {
			t.Helper()
			body, err := json.Marshal(billing.IncidentActionParams{Items: items, Reason: "legitimize"})
			require.NoError(t, err)
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.server.URL+"/v1/incidents/"+id.String()+"/actions/"+string(incidents.ActionGrantAccess), bytes.NewReader(body))
			require.NoError(t, err)
			present(a.tb, a.auth, request, person)
			request.Header.Set("Content-Type", "application/json")
			response, err := a.server.Client().Do(request)
			require.NoError(t, err)
			defer response.Body.Close()
			raw, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			return response.StatusCode, response.Header.Get("Retry-After"), raw
		}
		// The person's own grants spend all but two of the minute's limit.
		hours := 1
		batched := product("batched")
		items := make([]billing.CreateEntitlementGrantParams, billing.MaxBatchItems-2)
		for i := range items {
			items[i] = billing.CreateEntitlementGrantParams{CustomerID: customer, ProductID: batched, Hours: &hours}
		}
		status, raw := a.request(t, "POST", "/v1/entitlement-grants/batch", person, billing.CreateEntitlementGrantBatchParams{Items: items}, map[string]string{"Idempotency-Key": uuid.NewString()})
		require.NotEqual(t, http.StatusTooManyRequests, status, string(raw))
		// One approval granting two products spends the two left.
		two := raiseRecommendationsOn(t, a, incidents.AccessUnjustified, "ownership:grants", map[string]recommend.Offers{
			"ownership:grant-1": recommend.GrantAccessOffer(customer, product("first"), "legitimize"),
			"ownership:grant-2": recommend.GrantAccessOffer(customer, product("second"), "legitimize"),
		})
		status, _, raw = approve(two, "ownership:grant-1", "ownership:grant-2")
		require.Equal(t, http.StatusOK, status, string(raw))
		var granted billing.IncidentActionResult
		require.NoError(t, json.Unmarshal(raw, &granted))
		require.Len(t, granted.Done, 2)
		// So the minute's next approval is refused, and the person told when
		// to come back.
		one := raiseRecommendationOn(t, a, incidents.AccessUnjustified, "ownership:grant-3", recommend.GrantAccessOffer(customer, product("third"), "legitimize"))
		status, retry, raw := approve(one, "ownership:grant-3")
		require.Equal(t, http.StatusTooManyRequests, status, string(raw))
		require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
		seconds, err := strconv.Atoi(retry)
		require.NoError(t, err, "Retry-After %q", retry)
		require.Positive(t, seconds)
		open, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", one)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentOpen, open.Status, "a refused action leaves the incident open")
	})
	t.Run("OR-J01-S66/an-incident-action-needs-its-own-permission-pair-and-a-person", func(t *testing.T) {
		a := newAuthorityWorld(t)
		refund := raiseRecommendation(t, a, "ownership:refund", recommend.RefundChargeOffer(billing.PaymentID(uuid.New()), 0, billing.RefundDuplicate))
		hold := openControlsHold(t, a)
		params := billing.IncidentActionParams{Reason: "decided"}
		// Releasing what a hold holds is the pending actions' manage
		// permission: the configuration and customer support alone are not.
		support := consoleStaff(t, a, "support-person", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw := actOn(t, a, support, hold, incidents.ActionReleaseHeld, params)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		// A refund is customer support's: the pending actions' alone are not.
		decider := consoleStaff(t, a, "deciding-person", billing.MerchantConfigManage, billing.MerchantPendingActionsManage)
		status, raw = actOn(t, a, decider, refund, incidents.ActionRefundCharge, params)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		status, raw = actOn(t, a, decider, hold, incidents.ActionReleaseHeld, billing.IncidentActionParams{Reason: "decided", Expect: ptr(0)})
		require.Equal(t, http.StatusOK, status, string(raw))
		// An action the incident's type does not offer is refused.
		status, raw = actOn(t, a, support, refund, incidents.ActionReleaseHeld, params)
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"incident_not_actionable"`)
		// Every permission is not a person: an API key is refused.
		key := roleKey(t, a, "everything", billing.MerchantConfigManage, billing.MerchantCustomerManage, billing.MerchantPendingActionsManage)
		status, raw = actOn(t, a, key, refund, incidents.ActionRefundCharge, params)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"person_required"`)
	})
}

func TestDirectoryAuthority(t *testing.T) {
	t.Run("OR-J07-S18/a-hosts-erase-customer-erases-its-contact", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, withDirectEmail(t, mail))
		customer := keptCustomer(t, a, "kept")
		paidExternally(t, a, customer, messageSale(t, a), "host-erased-receipt")
		startFleet(t, a.world)
		eventually(t, func() bool { return len(mail.to("kept@directory.invalid")) == 1 }, 30*time.Second, 20*time.Millisecond, "its receipt is sent")
		before, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, before.Items, 1)
		invoiceKept := func() {
			t.Helper()
			after, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
			require.NoError(t, err)
			require.Len(t, after.Items, 1)
			require.Equal(t, before.Items[0].ID, after.Items[0].ID)
			require.Equal(t, before.Items[0].Status, after.Items[0].Status)
		}
		contactErased := func() {
			t.Helper()
			read, err := a.alpha.Customers().Get(t.Context(), customer)
			require.NoError(t, err)
			require.Equal(t, customer, read.ID)
			require.True(t, read.Contact == nil || read.Contact.Email == nil, "no contact: %+v", read.Contact)
		}

		{
			_, err := a.alpha.Customers().Delete(t.Context(), customer)
			require.NoError(t, err)
		}
		contactErased()
		invoiceKept()
		// A customer the merchant has no record of has nothing to erase.
		{
			_, err := a.alpha.Customers().Delete(t.Context(), billing.CustomerID(uuid.New()))
			require.NoError(t, err)
		}

		// Over HTTP, customer support's manage permission erases a customer;
		// the configuration's alone is refused.
		other := keptCustomer(t, a, "erased-over-http")
		status, raw := a.request(t, "DELETE", "/v1/customers/"+other.String(), roleKey(t, a, "config-erasure", billing.MerchantConfigManage), nil)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		remote := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "customer-erasure", billing.MerchantCustomerManage))
		{
			_, err := remote.Customers().Delete(t.Context(), other)
			require.NoError(t, err)
		}
		read, err := a.alpha.Customers().Get(t.Context(), other)
		require.NoError(t, err)
		require.Nil(t, read.Contact)
	})
	t.Run("OR-J07-S22/a-retried-erasure-answers-the-waiting-one", func(t *testing.T) {
		a, _ := newPaymentWorld(t, func(w *world) { w.limits = func(l *destructive.Limits) { l.ErasurePerHour = 1 } })
		remote := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "customer-erasure", billing.MerchantCustomerManage))
		spent, waiting := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		for _, customer := range []billing.CustomerID{spent, waiting} {
			_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{})
			require.NoError(t, err)
		}
		// The first spends the budget of one; the second waits, and the
		// application's retries of it answer that erasure.
		{
			_, err := remote.Customers().Delete(t.Context(), spent)
			require.NoError(t, err)
		}
		for range 3 {
			{
				_, err := remote.Customers().Delete(t.Context(), waiting)
				require.NoError(t, err)
			}
		}
		var erasures int
		var state string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*), min(state) FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+" WHERE merchant_id = $1 AND kind = 'erase_contact' AND target = $2",
			a.alpha.MerchantID().UUID(), waiting.UUID().String()).Scan(&erasures, &state))
		require.Equal(t, 1, erasures, "a retry is the same erasure and spends no more of the budget")
		require.Equal(t, "reserved", state)
	})
	t.Run("OR-J07-S09/a-held-erasure-erases-nothing-until-it-runs", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			w.limits = func(l *destructive.Limits) { l.ErasurePerHour = 2 }
		})
		startFleet(t, a.world)
		support := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "customer-erasure", billing.MerchantCustomerManage))
		names := make([]string, 4)
		customers := make([]billing.CustomerID, 4)
		for i := range customers {
			names[i] = "bulk-" + uuid.NewString()[:8]
			customers[i] = keptCustomer(t, a, names[i])
		}
		contact := func(id billing.CustomerID) *billing.CustomerContact {
			t.Helper()
			read, err := a.alpha.Customers().Get(t.Context(), id)
			require.NoError(t, err)
			return read.Contact
		}
		// A bulk erasure past the budget of two: two run, the third trips the
		// erasure hold and the fourth waits behind it.
		for _, id := range customers {
			{
				_, err := support.Customers().Delete(t.Context(), id)
				require.NoError(t, err)
			}
		}
		for _, id := range customers[:2] {
			require.Nil(t, contact(id), "an erasure within the budget runs")
		}
		kept := func(why string) {
			t.Helper()
			for i, id := range customers[2:] {
				name, kept := names[2+i], contact(id)
				require.NotNil(t, kept, why)
				require.Equal(t, name+"@directory.invalid", deref(kept.Email), why)
				found, err := invoke[*billing.ListPage[billing.Customer]](t.Context(), a.alpha, "ListCustomers", billing.CustomerListParams{Search: name})
				require.NoError(t, err)
				require.Len(t, found.Items, 1, why)
			}
		}
		kept("a held erasure erases nothing")
		hold := onlyErasureHold(t, a.alpha)
		resolve := resolveHoldPath(hold.ID)
		status, raw := a.request(t, "POST", resolve, consoleStaff(t, a, "support-only", billing.MerchantCustomerManage), billing.ResolveIncidentParams{Reason: "mine to release"})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		kept("nor after a refused reset")

		// Resolved, the held erasures run and take the contacts.
		reviewer := consoleStaff(t, a, "erasure-reviewer", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw = a.request(t, "POST", resolve, reviewer, billing.ResolveIncidentParams{Reason: "reviewed"})
		require.Equal(t, http.StatusOK, status, string(raw))
		eventually(t, func() bool { return contact(customers[2]) == nil && contact(customers[3]) == nil }, 30*time.Second, 100*time.Millisecond,
			"the held erasures run once the hold is cleared")
	})
	t.Run("OR-J07-S08/erasures-keep-their-own-budget-and-are-never-lost", func(t *testing.T) {
		// A root operator holding the unlock and the configuration's root
		// name, and nothing of customer support.
		var operator iam.Role
		a := newAuthorityWorldWithAuth(t, func(c *authkit.Config) {
			operator = c.Roles.Root.Role("hold-operator", mustPermission(t, string(billing.RootConfigManage)), mustPermission(t, string(billing.RootAdminRateLimitsUnlock)))
		}, func(w *world) {
			w.deps.UserInfo = nil
			w.limits = func(l *destructive.Limits) { l.ErasurePerHour, l.Merchant.Hour = 2, flat(2) }
		})
		// The fleet starts once the hold is resolved and time has passed.
		fleet := hostFleet(t, a.world, 2)
		fleet.PeriodicJobs().Clear()
		support := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "customer-erasure", billing.MerchantCustomerManage))
		users := make([]billing.CustomerID, 5)
		for i := range users {
			users[i] = keptCustomer(t, a, "user-"+uuid.NewString()[:8])
		}
		erasure := func(target billing.CustomerID) (issuer, actor, state string) {
			t.Helper()
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT actor_issuer, actor_id, state FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+" WHERE merchant_id = $1 AND kind = 'erase_contact' AND target = $2 ORDER BY admission_sequence DESC LIMIT 1",
				a.alpha.MerchantID().UUID(), target.String()).Scan(&issuer, &actor, &state))
			return issuer, actor, state
		}
		// The key an erasure names: audit only, beside the principal whose
		// allowance it spends.
		credential := func(target billing.CustomerID) string {
			t.Helper()
			var key string
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT credential FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+" WHERE merchant_id = $1 AND kind = 'erase_contact' AND target = $2 ORDER BY admission_sequence DESC LIMIT 1",
				a.alpha.MerchantID().UUID(), target.String()).Scan(&key))
			return key
		}
		contact := func(id billing.CustomerID) *billing.CustomerContact {
			t.Helper()
			customer, err := a.alpha.Customers().Get(t.Context(), id)
			require.NoError(t, err, "an erasure keeps the customer's billing")
			return customer.Contact
		}

		// Two erasures fit the budget: each runs at once and names the
		// application that asked.
		var issuer, actor string
		for _, id := range users[:2] {
			{
				_, err := support.Customers().Delete(t.Context(), id)
				require.NoError(t, err)
			}
			var state string
			issuer, actor, state = erasure(id)
			require.NotEmpty(t, issuer)
			require.NotEmpty(t, actor)
			require.Equal(t, "succeeded", state)
			require.Nil(t, contact(id))
		}
		// Each erasure that ran at once left its own drain queued, to run it
		// again had the run not finished.
		drains, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(destructive.DrainErasuresKind).States(rivertype.JobStateScheduled))
		require.NoError(t, err)
		require.Len(t, drains.Jobs, 2, "each started erasure queues its own drain")

		// The third waits, its contact kept, and the merchant's erasure hold
		// opens.
		{
			_, err := support.Customers().Delete(t.Context(), users[2])
			require.NoError(t, err)
		}
		_, _, state := erasure(users[2])
		require.Equal(t, "reserved", state)
		require.NotNil(t, contact(users[2]), "a waiting erasure erases nothing yet")
		hold := onlyErasureHold(t, a.alpha)
		require.Equal(t, incidents.HoldErasures, hold.Type)
		require.Equal(t, "hour", hold.Evidence["window"])
		require.EqualValues(t, 2, hold.Evidence["observed"])
		require.EqualValues(t, 1, hold.Evidence["requested"])
		require.EqualValues(t, 2, hold.Evidence["limit"])
		require.Nil(t, hold.ExpiresAt, "only a person ends it")
		trigger, target, _ := holdEvidence(t, a.alpha, hold)
		require.Equal(t, issuer, trigger.Issuer)
		require.Equal(t, actor, trigger.ID)
		require.Equal(t, users[2].String(), target)
		// Another key is under the same merchant hold: its erasure waits too.
		// A merchant's keys are one principal; each erasure names the key
		// that asked.
		other := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "other-erasure", billing.MerchantCustomerManage))
		{
			_, err := other.Customers().Delete(t.Context(), users[3])
			require.NoError(t, err)
		}
		_, otherActor, state := erasure(users[3])
		require.Equal(t, "reserved", state)
		require.Equal(t, actor, otherActor, "a merchant's keys are one principal")
		otherKey := credential(users[3])
		require.NotEqual(t, credential(users[2]), otherKey, "each erasure names its own key")

		// Two actors' access revocations fit the merchant's quota, which
		// erasures do not spend. The third trips its breaker.
		grants := destructiveAccesses(t, a, 3, "erasure-scope-access")
		for i, grant := range grants {
			staff := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "support-"+strconv.Itoa(i), billing.MerchantCustomerManage))
			_, err := staff.Entitlements().Revoke(t.Context(), grant.ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
			if i < 2 {
				require.NoError(t, err)
				continue
			}
			requireCode(t, err, billing.CodeRateLimitExceeded)
		}
		require.NotEqual(t, hold.ID, onlyTrip(t, a.alpha).ID, "the merchant's trip is an incident of its own")
		require.Equal(t, hold.ID, onlyErasureHold(t, a.alpha).ID)

		// A person holding both merchant:config:manage and
		// merchant:customer:manage resolves the erasure hold; one holding
		// either alone cannot. The waiting erasures then run, though the
		// merchant's trip stays open.
		resolve := resolveHoldPath(hold.ID)
		for _, alone := range []billing.Permission{billing.MerchantConfigManage, billing.MerchantCustomerManage} {
			token := consoleStaff(t, a, roleName("alone", alone), alone)
			require.False(t, holdResets(t, a, token).MerchantErasures, "%s alone", alone)
			status, raw := a.request(t, "POST", resolve, token, billing.ResolveIncidentParams{Reason: "reviewed"})
			require.Equal(t, http.StatusForbidden, status, string(raw))
			require.Contains(t, string(raw), `"code":"permission_required"`)
		}
		reviewer := consoleStaff(t, a, "erasure-reviewer", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		require.True(t, holdResets(t, a, reviewer).MerchantErasures)
		status, raw := a.request(t, "POST", resolve, reviewer, billing.ResolveIncidentParams{Reason: "the customers asked"})
		require.Equal(t, http.StatusOK, status, string(raw))
		// The budget restarts at the reset: what the drain runs after it
		// spends the new one.
		a.clock.Advance(time.Minute)
		require.NoError(t, a.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		eventually(t, func() bool {
			_, _, second := erasure(users[2])
			_, _, third := erasure(users[3])
			return second == "succeeded" && third == "succeeded"
		}, 30*time.Second, 100*time.Millisecond, "the queue drains once the hold is cleared")
		require.Nil(t, contact(users[2]))
		require.Nil(t, contact(users[3]))
		require.Equal(t, otherKey, credential(users[3]), "the drained erasure keeps the key that asked")
		require.Equal(t, billing.IncidentResolved, incidentByID(t, a.alpha, hold.ID).Status)

		// The next erasure past the budget opens the hold again, a new
		// episode; a root operator holding root:admin-rate-limits:unlock
		// resolves it.
		{
			_, err := support.Customers().Delete(t.Context(), users[4])
			require.NoError(t, err)
		}
		again := onlyErasureHold(t, a.alpha)
		require.Equal(t, hold.ID, again.ID)
		require.EqualValues(t, 2, again.Episode, "a second episode of the erasure hold")
		user := authtest.NewUser(t, a.auth)
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(user.ID), operator)
		operatorToken := signIn(t, a.auth, user).AccessToken
		require.True(t, holdResets(t, a, operatorToken).MerchantErasures)
		status, raw = a.request(t, "POST", resolveHoldPath(again.ID), operatorToken, billing.ResolveIncidentParams{Reason: "reviewed by the operator"})
		require.Equal(t, http.StatusOK, status, string(raw))
		eventually(t, func() bool {
			_, _, state := erasure(users[4])
			return state == "succeeded"
		}, 30*time.Second, 100*time.Millisecond, "the queue drains once the operator clears the hold")
	})
}

// onlyErasureHold is the one erasure hold open at client's merchant.
func onlyErasureHold(t *testing.T, client *openrails.Client) billing.Incident {
	t.Helper()
	found := incidentsOf(t, client, incidents.HoldErasures, "", "")
	require.Len(t, found, 1)
	return found[0]
}

// keptCustomer is a new customer of alpha's whose kept contact a book
// declared: name as its username and name@directory.invalid as its email.
func keptCustomer(t *testing.T, a *authorityWorld, name string) billing.CustomerID {
	t.Helper()
	id := billing.CustomerID(uuid.New())
	declareContact(t, a.alpha, id, name, name+"@directory.invalid")
	return id
}

// raiseRecommendation records item on alpha's duplicate-ownership incident,
// as a converge pass does, recommending rec; the items share the one
// incident, each approved by its key.
func raiseRecommendation(t *testing.T, a *authorityWorld, item string, offers recommend.Offers) billing.IncidentID {
	t.Helper()
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	body, err := json.Marshal(offers.Map())
	require.NoError(t, err)
	var row gen.BillingIncident
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		row, err = incidents.Raise(ctx, database.Gen(ctx), incidents.Incident{Merchant: a.alpha.MerchantID().UUID(), Type: converge.KindDuplicateOwner.Type,
			Subject: converge.KindDuplicateOwner.Subject, Evidence: body}, incidents.Item{Key: item, Body: body})
		return err
	}))
	return billing.IncidentID(row.ID)
}

// raiseRecommendationOn records item on alpha's incident of typ, as its
// raiser does, carrying offers.
func raiseRecommendationOn(t *testing.T, a *authorityWorld, typ, item string, offers recommend.Offers) billing.IncidentID {
	t.Helper()
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	body, err := json.Marshal(offers.Map())
	require.NoError(t, err)
	var row gen.BillingIncident
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		row, err = incidents.Raise(ctx, database.Gen(ctx), incidents.Incident{Merchant: a.alpha.MerchantID().UUID(), Type: typ, Subject: item, Evidence: body},
			incidents.Item{Key: item, Body: body})
		return err
	}))
	return billing.IncidentID(row.ID)
}

// ownerRemote is alpha's handle over HTTP as alice, its owner in person:
// an incident action takes a person.
func ownerRemote(t *testing.T, a *authorityWorld) *openrails.Client {
	t.Helper()
	return a.remote(t, a.alpha.MerchantID(), a.aliceToken)
}

// raiseRecommendationsOn records items on one alpha incident of typ about
// subject, each carrying its own offers.
func raiseRecommendationsOn(t *testing.T, a *authorityWorld, typ, subject string, recs map[string]recommend.Offers) billing.IncidentID {
	t.Helper()
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	items := make([]incidents.Item, 0, len(recs))
	for key, offers := range recs {
		body, err := json.Marshal(offers.Map())
		require.NoError(t, err)
		items = append(items, incidents.Item{Key: key, Body: body})
	}
	var row gen.BillingIncident
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		row, err = incidents.Raise(ctx, database.Gen(ctx), incidents.Incident{Merchant: a.alpha.MerchantID().UUID(), Type: typ, Subject: subject}, items...)
		return err
	}))
	return billing.IncidentID(row.ID)
}

// actOn approves action on incident id as token, over HTTP.
func actOn(t *testing.T, a *authorityWorld, token string, id billing.IncidentID, action incidents.Action, params billing.IncidentActionParams) (int, []byte) {
	t.Helper()
	return a.request(t, "POST", "/v1/incidents/"+id.String()+"/actions/"+string(action), token, params)
}

// openControlsHold opens alpha's hold of its limited writes, as the gate
// does when it first parks work on it.
func openControlsHold(t *testing.T, a *authorityWorld) billing.IncidentID {
	t.Helper()
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	var id uuid.UUID
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		return db.Atomic(ctx, database.Gen(ctx), func(q *gen.Queries) error {
			id, err = gateholds.Park(ctx, q, gateholds.Control(a.alpha.MerchantID().UUID(), incidents.ControlLimited, "write posture limited: critical"))
			return err
		})
	}))
	return billing.IncidentID(id)
}
