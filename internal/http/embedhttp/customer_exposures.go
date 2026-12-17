package embedhttp

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/http/router"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
)

// BuildCustomerRoutes mounts the customer surface, /v1/me, whose customers
// auth says who they are, each at the merchant its credential is bound to.
func BuildCustomerRoutes(rt *app.Runtime, auth billingauth.Authenticator) (*router.Table, error) {
	if rt == nil {
		return nil, fmt.Errorf("openrails HTTP: runtime is not initialized")
	}
	if rt.Config == nil {
		return nil, fmt.Errorf("openrails HTTP: runtime configuration is missing")
	}
	if httproutes.IsNilAuth(auth) {
		return nil, fmt.Errorf("openrails: the customer routes need Routes.Auth")
	}
	table := &router.Table{Log: rt.Log}
	httproutes.RegisterCustomerRoutes(router.NewMux(table, CustomerPrefix, rt), rt,
		httproutes.CustomerMount{Auth: auth, Providers: httproutes.AllProviderRoutes()})
	return wrapCustomerRoutes(rt.Log, rt, table, auth), nil
}

// BuildMappedCustomerRoutes uses a host-authorized binding without entering
// the ordinary customer issuer/native-network enrollment path.
func BuildMappedCustomerRoutes(logger *slog.Logger, rt *app.Runtime, auth billingauth.Authenticator, resolve func(*http.Request, billingauth.Verified) (billing.CustomerBinding, error)) (*router.Table, error) {
	if rt == nil || httproutes.IsNilAuth(auth) || resolve == nil {
		return nil, fmt.Errorf("openrails: CustomerRoutes requires an initialized engine, Auth and Resolve")
	}
	if rt.Config == nil {
		return nil, fmt.Errorf("openrails HTTP: runtime configuration is missing")
	}
	table := &router.Table{Log: logger}
	httproutes.RegisterMappedCustomerRoutes(router.NewMux(table, CustomerPrefix, rt), rt,
		httproutes.CustomerMount{Auth: auth, Providers: httproutes.AllProviderRoutes()}, resolve)
	return wrapCustomerRoutes(logger, rt, table, auth), nil
}

// CustomerPrefix is the customer surface's path beneath the mount.
const CustomerPrefix = "/v1/me"

// ValidateRouteTable rejects duplicate and ambiguous native registrations before
// an adapter mutates its host router. ServeMux validates wildcard syntax too.
func ValidateRouteTable(table *router.Table) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("openrails HTTP: conflicting configured routes: %v", recovered)
		}
	}()
	mux := http.NewServeMux()
	wildcards := make(map[string]string)
	subtrees := make(map[string]string)
	descendants := make(map[string]string)
	for _, entry := range table.Entries {
		// Gin shares one wildcard name at each method/path-tree position, even
		// when the routes diverge later. Validate this before any host mutation;
		// ServeMux alone permits names that Gin cannot register together.
		prefix := entry.Method
		for _, part := range strings.Split(entry.Path, "/") {
			// Native catch-all routes own every descendant for their method.
			// ServeMux instead allows more-specific routes below that subtree.
			if previous, ok := subtrees[prefix]; ok {
				return fmt.Errorf("openrails HTTP: conflicting native subtree routes %q and %q", previous, entry.Path)
			}
			if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "...}") {
				if previous, ok := descendants[prefix]; ok {
					return fmt.Errorf("openrails HTTP: conflicting native subtree routes %q and %q", previous, entry.Path)
				}
				subtrees[prefix] = entry.Path
			} else {
				descendants[prefix] = entry.Path
			}
			if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
				prefix += "/{}"
				if previous, ok := wildcards[prefix]; ok && previous != part {
					return fmt.Errorf("openrails HTTP: conflicting native wildcard names %q and %q at %s", previous, part, prefix)
				}
				wildcards[prefix] = part
			} else {
				prefix += "/" + part
			}
		}
		mux.Handle(entry.Method+" "+entry.Path, entry.Handler)
	}
	return nil
}
