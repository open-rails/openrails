//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/proposals"
	"github.com/open-rails/openrails/internal/reconcile"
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
	role, err := a.auth.CreateGroupRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewGroupRole{Name: name, Permissions: granted})
	require.NoError(t, err)
	key, err := a.auth.CreateAPIKey(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewAPIKey{Name: name, Role: role.Name})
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
	groups := openrails.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Metrics: true, Programmatic: true}
	mountedRoutes, err := p.engine.Routes(openrails.Routes{Auth: p.auth.Authenticator(), RouteGroups: groups})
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
		refused(credential(p.lacking, pair.Merchant, func() string {
			return roleKey(t, p.authorityWorld, roleName("lacks", pair.Merchant), merchantPermissions(pair.Merchant)...)
		}), billing.CodePermissionRequired, "a key without "+string(pair.Merchant))
		person := credential(p.twin, pair.Root, func() string { return p.rootPerson(t, p.twins[pair.Root]) })
		others := credential(p.otherRoot, pair.Root, func() string { return p.rootPerson(t, p.others[pair.Root]) })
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
			"PUT /v1/merchant/custodians/{key}",
			"POST /v1/merchant/psps",
			"PATCH /v1/merchant/psps/{id}",
			"PATCH /v1/merchant/configuration",
			"POST /v1/merchant/alert-webhooks",
			"DELETE /v1/merchant/alert-webhooks/{id}",
			"PATCH /v1/merchant/alert-webhooks/{id}",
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
		refund := raiseRecommendation(t, a, "ownership:refund", recommend.CancelAndRefundRec(billing.SubscriptionID{}, billing.PaymentID(uuid.New())))
		ack := raiseRecommendation(t, a, "ownership:acknowledge", recommend.Recommendation{Action: recommend.ActionAckResume})
		before, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", refund)
		require.NoError(t, err)

		config := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "config-only", billing.MerchantConfigRead, billing.MerchantConfigManage))
		_, err = invoke[*billing.FindingResolution](t.Context(), config, "ResolveFinding", refund, billing.ResolveFindingParams{Outcome: billing.FindingApprove, SubjectKey: "ownership:refund", Notes: "refund the later purchase"})
		requireCode(t, err, billing.CodePermissionRequired)
		after, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", refund)
		require.NoError(t, err)
		require.Equal(t, before.Status, after.Status, "a refused approval leaves the finding as it was")
		// A resolution that touches no customer stays the configuration's.
		_, err = invoke[*billing.FindingResolution](t.Context(), config, "ResolveFinding", ack, billing.ResolveFindingParams{Outcome: billing.FindingApprove, SubjectKey: "ownership:acknowledge", Notes: "acknowledged"})
		require.NoError(t, err)

		// Holding customer support's manage permission too, the approval runs
		// its action, which finds no such payment.
		both := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "config-and-support", billing.MerchantConfigManage, billing.MerchantCustomerManage))
		_, err = invoke[*billing.FindingResolution](t.Context(), both, "ResolveFinding", refund, billing.ResolveFindingParams{Outcome: billing.FindingApprove, SubjectKey: "ownership:refund", Notes: "refund the later purchase"})
		var refusal *billing.StatusError
		require.ErrorAs(t, err, &refusal)
		require.NotEqual(t, billing.CodePermissionRequired, refusal.Code, refusal.Error())
	})
	t.Run("OR-J01-S23/a-finding-approval-spends-its-actions-operation-limit", func(t *testing.T) {
		a := newAuthorityWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "limited", DisplayName: "Limited"})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		person := consoleStaff(t, a, "support-person", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		// A full batch of grants spends the person's grant limit for the minute.
		hours := 1
		items := make([]billing.CreateProductAccessParams, billing.MaxBatchItems)
		for i := range items {
			items[i] = billing.CreateProductAccessParams{CustomerID: customer, ProductID: product.ID, Hours: &hours}
		}
		status, raw := a.request(t, "POST", "/v1/admin/product-access", person, billing.CreateProductAccessBatchParams{Items: items}, map[string]string{"Idempotency-Key": uuid.NewString()})
		require.NotEqual(t, http.StatusTooManyRequests, status, string(raw))
		// Approving a grant recommendation grants a product too, so it spends
		// the same limit and is refused.
		grant := raiseRecommendation(t, a, "ownership:grant", recommend.GrantProductRec(customer, product.ID, "legitimize"))
		status, raw = a.request(t, "POST", "/v1/merchant/findings/"+grant.String()+"/resolve", person, billing.ResolveFindingParams{Outcome: billing.FindingApprove, Notes: "legitimize"})
		require.Equal(t, http.StatusTooManyRequests, status, string(raw))
		require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
		open, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", grant)
		require.NoError(t, err)
		require.Nil(t, open.Resolution, "a refused approval leaves the finding open")
	})
	t.Run("OR-J01-S25/an-approval-is-one-operation-however-many-changes-it-carries", func(t *testing.T) {
		a := newAuthorityWorld(t)
		approve := func(person string, ids ...billing.FindingID) (int, []byte) {
			return a.request(t, "POST", "/v1/merchant/pending-actions/proposals/approve", person, billing.ApproveProposalsParams{IDs: ids, Notes: "the provider's terms"},
				map[string]string{"Idempotency-Key": uuid.NewString()})
		}
		corrections := func(n int) []billing.FindingID {
			var ids []billing.FindingID
			for range n {
				ids = append(ids, raiseProposal(t, a, billing.ChangeCorrectSubscription))
			}
			return ids
		}
		// The subscription-change route allows ten operations a minute. One
		// approval of eleven corrections is one operation, and goes through.
		bulk := consoleStaff(t, a, "bulk-person", billing.MerchantPendingActionsManage, billing.MerchantCustomerManage)
		status, raw := approve(bulk, corrections(11)...)
		require.Equal(t, http.StatusOK, status, string(raw))
		// Eleven separate approvals in a minute are eleven: the eleventh is
		// refused.
		single := consoleStaff(t, a, "single-person", billing.MerchantPendingActionsManage, billing.MerchantCustomerManage)
		for i, id := range corrections(11) {
			status, raw := approve(single, id)
			if i < 10 {
				require.Equal(t, http.StatusOK, status, "approval %d: %s", i+1, raw)
				continue
			}
			require.Equal(t, http.StatusTooManyRequests, status, string(raw))
			require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
			f, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", id)
			require.NoError(t, err)
			require.Nil(t, f.Resolution, "a refused approval approves nothing")
		}
	})
	t.Run("OR-J01-S26/a-proposal-rewritten-before-its-lock-is-held-to-the-kinds-allowed", func(t *testing.T) {
		a := newAuthorityWorld(t)
		proposal := raiseProposal(t, a, billing.ChangeRecordCharge)
		// A pull rewrites the proposal into a cancel after the approval
		// checked its kind, before the approval locks it.
		cancel, err := json.Marshal(reconcile.Change{FindingChange: billing.FindingChange{Kind: billing.ChangeCancelSubscription}})
		require.NoError(t, err)
		var once sync.Once
		remove := failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point != failpoint.BeforeLock || site.Kind != proposals.FailpointKind || site.Operation != proposal.UUID() {
				return nil
			}
			var err error
			once.Do(func() {
				_, err = a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "operator_findings"}.Sanitize()+" SET change = $1 WHERE merchant_id = $2 AND id = $3", cancel, a.alpha.MerchantID().UUID(), proposal.UUID())
			})
			return err
		})
		defer remove()
		status, raw := a.request(t, "POST", "/v1/merchant/pending-actions/proposals/approve", consoleStaff(t, a, "deciding-person", billing.MerchantPendingActionsManage),
			billing.ApproveProposalsParams{IDs: []billing.FindingID{proposal}, Notes: "the provider's facts"}, map[string]string{"Idempotency-Key": uuid.NewString()})
		require.Equal(t, http.StatusOK, status, string(raw))
		var out billing.ProposalResults
		require.NoError(t, json.Unmarshal(raw, &out))
		require.Len(t, out.Data, 1)
		require.Equal(t, billing.ProposalFailed, out.Data[0].Outcome)
		require.NotNil(t, out.Data[0].Error)
		require.Equal(t, billing.CodePermissionRequired, out.Data[0].Error.Code, out.Data[0].Error.Message)
		f, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", proposal)
		require.NoError(t, err)
		require.Nil(t, f.Resolution)
	})
	t.Run("OR-J01-S22/proposals-are-decided-with-the-pending-actions-permission-and-each-changes-own-route", func(t *testing.T) {
		a := newAuthorityWorld(t)
		approve := func(token string, finding billing.FindingID) (int, []byte) {
			return a.request(t, "POST", "/v1/merchant/pending-actions/proposals/approve", token, billing.ApproveProposalsParams{IDs: []billing.FindingID{finding}, Notes: "the provider's facts"},
				map[string]string{"Idempotency-Key": uuid.NewString()})
		}
		// The merchant's configuration is not the inbox: it neither lists
		// nor decides a proposal.
		configOnly := consoleStaff(t, a, "config-person", billing.MerchantConfigRead, billing.MerchantConfigManage)
		status, raw := a.request(t, "GET", "/v1/merchant/pending-actions/proposals", configOnly, nil)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		status, raw = approve(configOnly, raiseProposal(t, a, billing.ChangeRecordCharge))
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)

		// The pending actions' permissions list and decide them, with no
		// configuration access.
		decider := consoleStaff(t, a, "deciding-person", billing.MerchantPendingActionsRead, billing.MerchantPendingActionsManage)
		status, raw = a.request(t, "GET", "/v1/merchant/pending-actions/proposals?limit=100", decider, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		// A cancel ends access; a correction moves the price and terms a
		// subscription bills on: each is customer support's too, asked before
		// anything runs.
		for _, kind := range []billing.ChangeKind{billing.ChangeCancelSubscription, billing.ChangeCorrectSubscription} {
			proposal := raiseProposal(t, a, kind)
			before, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", proposal)
			require.NoError(t, err)
			status, raw := approve(decider, proposal)
			require.Equal(t, http.StatusForbidden, status, "%s: %s", kind, raw)
			require.Contains(t, string(raw), `"code":"permission_required"`)
			after, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", proposal)
			require.NoError(t, err)
			require.Equal(t, before.Status, after.Status, "a refused approval leaves the %s proposal open", kind)
		}
		// A recorded charge only records what the provider billed: the
		// pending actions' permission approves it alone.
		status, raw = approve(decider, raiseProposal(t, a, billing.ChangeRecordCharge))
		require.Equal(t, http.StatusOK, status, string(raw))
		dismissed := raiseProposal(t, a, billing.ChangeCancelSubscription)
		status, raw = a.request(t, "POST", "/v1/merchant/pending-actions/proposals/dismiss", decider, billing.DismissProposalsParams{IDs: []billing.FindingID{dismissed}, Notes: "kept"})
		require.Equal(t, http.StatusOK, status, string(raw))
		// Holding customer support's manage permission too, the cancel's
		// approval runs.
		status, raw = approve(consoleStaff(t, a, "deciding-support-person", billing.MerchantPendingActionsManage, billing.MerchantCustomerManage), raiseProposal(t, a, billing.ChangeCancelSubscription))
		require.Equal(t, http.StatusOK, status, string(raw))
	})
}

func TestDirectoryAuthority(t *testing.T) {
	t.Run("OR-J07-S18/a-hosts-erase-customer-erases-its-contact-and-message-log", func(t *testing.T) {
		mail := &alertMailbox{}
		a, _ := newPaymentWorld(t, func(w *world) { w.deps.Email = mail })
		customer := keptCustomer(t, a, "kept")
		paidExternally(t, a, customer, messageSale(t, a), "host-erased-receipt")
		startFleet(t, a.world)
		log := settledMessages(t, a.world, customer, 1)
		require.Equal(t, billing.MessageSent, log[0].Status)
		require.Equal(t, "kept@directory.invalid", deref(log[0].Recipient))
		require.Len(t, mail.to("kept@directory.invalid"), 1)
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

		require.NoError(t, a.alpha.Customers().Delete(t.Context(), customer))
		contactErased()
		log, err = customerMessages(t, a.alpha, customer)
		require.NoError(t, err)
		require.Empty(t, log, "erasure removes the message log and its recipient")
		invoiceKept()
		// A customer the merchant has no record of has nothing to erase.
		require.NoError(t, a.alpha.Customers().Delete(t.Context(), billing.CustomerID(uuid.New())))

		// Over HTTP, customer support's manage permission erases a customer;
		// the configuration's alone is refused.
		other := keptCustomer(t, a, "erased-over-http")
		status, raw := a.request(t, "DELETE", "/v1/admin/customers/"+other.String(), roleKey(t, a, "config-erasure", billing.MerchantConfigManage), nil)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		remote := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "customer-erasure", billing.MerchantCustomerManage))
		require.NoError(t, remote.Customers().Delete(t.Context(), other))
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
		require.NoError(t, remote.Customers().Delete(t.Context(), spent))
		for range 3 {
			require.NoError(t, remote.Customers().Delete(t.Context(), waiting))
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
			require.NoError(t, support.Customers().Delete(t.Context(), id))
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
		holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Len(t, holds.Items, 1)
		clear := "/v1/merchant/erasure-holds/" + holds.Items[0].ID.String() + "/clear"
		status, raw := a.request(t, "POST", clear, consoleStaff(t, a, "support-only", billing.MerchantCustomerManage), billing.ClearDestructiveHoldParams{Reason: "mine to release"})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		kept("nor after a refused clear")

		// Cleared, the held erasures run and take the contacts.
		reviewer := consoleStaff(t, a, "erasure-reviewer", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw = a.request(t, "POST", clear, reviewer, billing.ClearDestructiveHoldParams{Reason: "reviewed"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Eventually(t, func() bool { return contact(customers[2]) == nil && contact(customers[3]) == nil }, 30*time.Second, 100*time.Millisecond,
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
		fleet := quietFleet(t, a.world)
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
			require.NoError(t, support.Customers().Delete(t.Context(), id))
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
		require.NoError(t, support.Customers().Delete(t.Context(), users[2]))
		_, _, state := erasure(users[2])
		require.Equal(t, "reserved", state)
		require.NotNil(t, contact(users[2]), "a waiting erasure erases nothing yet")
		holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Len(t, holds.Items, 1)
		hold := holds.Items[0]
		require.Equal(t, "erasure", hold.Scope)
		require.Equal(t, "erase_contact", hold.Action)
		require.EqualValues(t, 2, hold.Observed)
		require.EqualValues(t, 1, hold.Requested)
		require.EqualValues(t, 2, hold.Ceiling)
		trigger, target, _ := holdEvidence(t, a, hold)
		require.Equal(t, issuer, trigger.Issuer)
		require.Equal(t, actor, trigger.ID)
		require.Equal(t, users[2].String(), target)
		// Another key is under the same merchant hold: its erasure waits too.
		// A merchant's keys are one principal; each erasure names the key
		// that asked.
		other := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "other-erasure", billing.MerchantCustomerManage))
		require.NoError(t, other.Customers().Delete(t.Context(), users[3]))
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
			err := staff.Access().Revoke(t.Context(), grant.ID, billing.RevokeProductAccessParams{Reason: "operator correction"})
			if i < 2 {
				require.NoError(t, err)
				continue
			}
			requireCode(t, err, billing.CodeRateLimitExceeded)
		}
		holds, err = invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Len(t, holds.Items, 2)

		// A person holding both merchant:config:manage and
		// merchant:customer:manage clears the erasure hold; one holding either
		// alone cannot. The waiting erasures then run, though the merchant's
		// trip stays open.
		clear := "/v1/merchant/erasure-holds/" + hold.ID.String() + "/clear"
		for _, alone := range []billing.Permission{billing.MerchantConfigManage, billing.MerchantCustomerManage} {
			status, raw := a.request(t, "POST", clear, consoleStaff(t, a, roleName("alone", alone), alone), billing.ClearDestructiveHoldParams{Reason: "reviewed"})
			require.Equal(t, http.StatusForbidden, status, string(raw))
			require.Contains(t, string(raw), `"code":"permission_required"`)
		}
		reviewer := consoleStaff(t, a, "erasure-reviewer", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw := a.request(t, "POST", clear, reviewer, billing.ClearDestructiveHoldParams{Reason: "the customers asked"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Eventually(t, func() bool {
			_, _, second := erasure(users[2])
			_, _, third := erasure(users[3])
			return second == "succeeded" && third == "succeeded"
		}, 30*time.Second, 100*time.Millisecond, "the queue drains once the hold is cleared")
		require.Nil(t, contact(users[2]))
		require.Nil(t, contact(users[3]))
		require.Equal(t, otherKey, credential(users[3]), "the drained erasure keeps the key that asked")
		stored, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{IDs: []billing.DestructiveHoldID{hold.ID}})
		require.NoError(t, err)
		require.NotNil(t, stored.Items[0].ClearedAt)

		// The next erasure past the budget opens the hold again; a root
		// operator holding root:admin-rate-limits:unlock clears it through the
		// hold route.
		require.NoError(t, support.Customers().Delete(t.Context(), users[4]))
		holds, err = invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		var again billing.DestructiveHold
		for _, h := range holds.Items {
			if h.Scope == "erasure" && h.ClearedAt == nil {
				again = h
			}
		}
		require.NotEqual(t, hold.ID, again.ID, "a second erasure hold")
		user := authtest.NewUser(t, a.auth)
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(user.ID), operator)
		status, raw = a.request(t, "POST", "/v1/merchant/destructive-holds/"+again.ID.String()+"/clear", signIn(t, a.auth, user).AccessToken, billing.ClearDestructiveHoldParams{Reason: "reviewed by the operator"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Eventually(t, func() bool {
			_, _, state := erasure(users[4])
			return state == "succeeded"
		}, 30*time.Second, 100*time.Millisecond, "the queue drains once the operator clears the hold")
	})
}

// keptCustomer is a new customer of alpha's whose kept contact a book
// declared: name as its username and name@directory.invalid as its email.
func keptCustomer(t *testing.T, a *authorityWorld, name string) billing.CustomerID {
	t.Helper()
	id := billing.CustomerID(uuid.New())
	declareContact(t, a.alpha, id, name, name+"@directory.invalid")
	return id
}

// raiseRecommendation records subject on alpha's duplicate-ownership finding,
// recommending rec; the records share the one finding, each approved by its
// subject key.
func raiseRecommendation(t *testing.T, a *authorityWorld, subject string, rec recommend.Recommendation) billing.FindingID {
	t.Helper()
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	var finding reconcile.FindingRecord
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		finding, err = (&reconcile.PGStore{DB: database, Now: a.clock.Now}).RaiseFinding(ctx, reconcile.RaisedFinding{Type: "consistency.duplicate.ownership",
			SubjectKey: subject, Severity: reconcile.SeverityHigh, Evidence: map[string]any{recommend.EvidenceKey: rec.Map()}})
		return err
	}))
	return billing.FindingID(finding.ID)
}

// raiseProposal opens a pull proposal of alpha's, as a pull writes one, whose
// change is of kind and names nothing to change: the approve route decides on
// its kind before anything runs.
func raiseProposal(t *testing.T, a *authorityWorld, kind billing.ChangeKind) billing.FindingID {
	t.Helper()
	database, err := producerDB(a.pool, a.schema)
	require.NoError(t, err)
	var finding reconcile.FindingRecord
	// A cancel or a revoke ends access, as the change builder marks them.
	change := billing.FindingChange{Kind: kind, ObservedAt: a.clock.Now().UTC()}
	change.Effects.EndsAccess = kind == billing.ChangeCancelSubscription || kind == billing.ChangeRevokeAccess
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		finding, err = (&reconcile.PGStore{DB: database, Now: a.clock.Now}).UpsertFinding(ctx, uuid.New(), reconcile.Finding{Type: reconcile.FindingLocalActiveRemoteDead,
			SubjectKey: "subscription:" + uuid.NewString(), Severity: reconcile.SeverityHigh, Status: reconcile.FindingStatusRequiresReview,
			Change: &reconcile.Change{FindingChange: change}})
		return err
	}))
	return billing.FindingID(finding.ID)
}
