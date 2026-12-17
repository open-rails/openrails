package routes

import (
	"strings"
	"testing"

	"github.com/open-rails/openrails/internal/http/handlers"
	"github.com/open-rails/openrails/internal/http/middleware"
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
	application := declared(t, "POST /v1/invoices")
	application.Permission = Pair{}
	merchant := declared(t, "GET /v1/invoices")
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
	unknown := declared(t, "GET /v1/invoices")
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
		if r.Auth == AuthRoot {
			if p := r.Needs(); p.Merchant != "" || p.Root == "" {
				t.Errorf("%s: checks %v, want a root: permission alone", r.Key(), p.Names())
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
	unlisted := declared(t, "POST /v1/psps/routing-preview")
	unlisted.Path = "/v1/psps/routing-dry-run"
	readWrite := declared(t, "POST /v1/psps")
	readWrite.Level = LevelRead
	sensitive := declared(t, "GET /v1/me/invoices/{id}")
	sensitive.Sensitive = true
	callback := declared(t, "POST /v1/webhooks/{rail}/{account_id}")
	callback.Group = Payment
	staffUnderMe := declared(t, "GET /v1/invoices")
	staffUnderMe.Path = "/v1/me/all-invoices"
	appUnderWebhooks := declared(t, "POST /v1/invoices")
	appUnderWebhooks.Path = "/v1/webhooks/invoices"
	customerOutside := declared(t, "GET /v1/me/invoices")
	customerOutside.Path = "/v1/my-invoices"
	callbackOutside := declared(t, "POST /v1/webhooks/{rail}/{account_id}")
	callbackOutside.Path = "/v1/callbacks/{rail}/{account_id}"
	for name, c := range map[string]struct {
		route Route
		want  string
	}{
		"unlisted read":        {unlisted, "queryRoutes"},
		"write read level":     {readWrite, "queryRoutes"},
		"sensitive pay URL":    {sensitive, "pay URL"},
		"callback group":       {callback, "signature"},
		"staff under /v1/me":   {staffUnderMe, "under /v1/me"},
		"app under webhooks":   {appUnderWebhooks, "under /v1/webhooks"},
		"customer outside me":  {customerOutside, "under /v1/me"},
		"callback outside one": {callbackOutside, "under /v1/webhooks"},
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

// Every customer-support route  takes customer support's pair.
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

func TestCatalogBucketsMatchLegacyClassification(t *testing.T) {
	for _, r := range Catalog() {
		want := middleware.ClassifyBucket(strings.ToLower(r.Path), r.Method)
		if r.Bucket != want {
			t.Errorf("%s: Route.Bucket = %q, want %q", r.Key(), r.Bucket, want)
		}
		if wantMax, ok := middleware.BucketMaxContentLength[want]; ok && r.MaxBodyBytes != wantMax {
			t.Errorf("%s: Route.MaxBodyBytes = %d, want %d", r.Key(), r.MaxBodyBytes, wantMax)
		}
	}
}
