package routes

import (
	"strings"
	"testing"

	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/incidents"
)

func declared(t *testing.T, key string) Route {
	t.Helper()
	r, ok := routeByKey(key)
	if !ok {
		t.Fatalf("%s is not in the catalog", key)
	}
	return r
}

// The catalog refuses a route on a tier that checks a permission but names
// none, and a route naming one its tier never checks.
func TestCatalogRefusesRouteWithoutPermission(t *testing.T) {
	application := declared(t, "POST /v1/app/invoices")
	application.Permission = Pair{}
	merchant := declared(t, "GET /v1/admin/invoices")
	merchant.Group, merchant.Level, merchant.Name, merchant.Doc = Customer, "", "", ""
	customer := declared(t, "GET /v1/me/invoices")
	customer.Permission = needInvoices
	for name, c := range map[string]struct {
		route Route
		want  string
	}{
		"application": {application, "checks a permission"},
		"merchant":    {merchant, "checks a permission"},
		"customer":    {customer, "checks no permission"},
	} {
		err := c.route.validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %s: validate() = %v, want a refusal that %s", name, c.route.Key(), err, c.want)
		}
	}
	unknown := declared(t, "GET /v1/admin/invoices")
	unknown.Auth = "optional"
	if err := unknown.authority(); err == nil || !strings.Contains(err.Error(), "unknown auth tier") {
		t.Errorf("an unknown tier: authority() = %v", err)
	}
}

// Every catalog route keeps the rules, and every route on a tier that checks
// a permission names its pair.
func TestCatalogRoutesNameTheirPermission(t *testing.T) {
	for _, r := range Catalog() {
		if err := r.validate(); err != nil {
			t.Errorf("%s: %v", r.Key(), err)
		}
		if r.Auth == AuthMerchant || r.Auth == AuthApplication {
			if names := r.Needs().Names(); len(names) != 2 {
				t.Errorf("%s: checks %v, want its merchant: and root: names", r.Key(), names)
			}
		}
	}
}

// An incident action that runs another route's effect spends that route's
// operation limit: the route is declared and needs the action's own
// permission pair.
func TestIncidentActionsNeedTheirRoutes(t *testing.T) {
	for action, key := range handlers.IncidentActionRoutes {
		spec, ok := incidents.Spec(action)
		if !ok {
			t.Errorf("IncidentActionRoutes lists %s, which is no action", action)
			continue
		}
		if r := declared(t, key); r.Needs() != (Pair{spec.Merchant, spec.Root}) {
			t.Errorf("%s spends %s, which checks %v, want %v", action, key, r.Needs().Names(), Pair{spec.Merchant, spec.Root}.Names())
		}
	}
}

// The catalog refuses a route other than a GET at a read level unless
// queryRoutes lists it, a sensitive route under a pay URL, and a provider
// callback outside the webhooks group or a webhook checked otherwise.
func TestCatalogRefusesMisdeclaredTiers(t *testing.T) {
	unlisted := declared(t, "POST /v1/merchant/psps/routing-preview")
	unlisted.Path = "/v1/merchant/psps/routing-dry-run"
	readWrite := declared(t, "POST /v1/merchant/psps")
	readWrite.Level = LevelRead
	sensitive := declared(t, "GET /v1/me/invoices/{id}")
	sensitive.Sensitive = true
	callback := declared(t, "POST /v1/webhooks/{rail}/{account_id}")
	callback.Group = Payment
	for name, c := range map[string]struct {
		route Route
		want  string
	}{
		"unlisted read":     {unlisted, "queryRoutes"},
		"write read level":  {readWrite, "queryRoutes"},
		"sensitive pay URL": {sensitive, "pay URL"},
		"callback group":    {callback, "signature"},
	} {
		if c.route.PayURL == "" && name == "sensitive pay URL" {
			t.Fatalf("%s is no longer served under a pay URL", c.route.Key())
		}
		err := c.route.validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %s: validate() = %v, want a refusal naming %q", name, c.route.Key(), err, c.want)
		}
	}
}

// Every customer-support route (/v1/admin) takes customer support's pair.
func TestAdminRoutesNeedTheCustomerPair(t *testing.T) {
	for _, r := range Catalog() {
		if r.Group != Admin {
			continue
		}
		if got := r.Needs(); got != needAdminRead && got != needAdminUpdate {
			t.Errorf("%s checks %v, want customer support's pair", r.Key(), got.Names())
		}
	}
}
