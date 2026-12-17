package engine

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/http/embedhttp"
	"github.com/open-rails/openrails/internal/http/inprocess"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/http/router"
	httproutes "github.com/open-rails/openrails/internal/http/routes"
)

type routeCacheKey struct {
	auth                              billingauth.Authenticator
	prefix                            string
	groups                            billing.RouteGroups
	requireRecentSignInForStaffWrites bool
	brand                             uintptr
}

// Routes materializes the HTTP surface selected for the host's root router,
// and fails before anything mounts without the Auth it needs: nothing is ever
// mounted open. It is the public, customer and webhook routes and the route
// groups turned on, under prefix. A standalone server's engine refuses: its
// surface is the server's.
func (e *Engine) Routes(authenticator billingauth.Authenticator, prefix string, groups billing.RouteGroups, requireRecentSignInForStaffWrites bool, brand func(*http.Request) string) (routes []router.Route, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, fmt.Errorf("openrails: engine is closed")
	}
	if e.App.Standalone {
		return nil, fmt.Errorf("openrails: this engine is a standalone server's; mount server.Routes")
	}
	// Mounting one selection again reuses its handlers, so in-memory rate
	// limits are shared rather than reset per mount.
	var brandPtr uintptr
	if brand != nil {
		brandPtr = reflect.ValueOf(brand).Pointer()
	}
	key := fmt.Sprintf("%#v", routeCacheKey{auth: authenticator, prefix: prefix, groups: groups, requireRecentSignInForStaffWrites: requireRecentSignInForStaffWrites, brand: brandPtr})
	if routes, ok := e.routes[key]; ok {
		return append([]router.Route(nil), routes...), nil
	}
	routes, err = e.buildRoutes(authenticator, prefix, groups, requireRecentSignInForStaffWrites, brand)
	if err != nil {
		return nil, err
	}
	if e.routes == nil {
		e.routes = map[string][]router.Route{}
	}
	e.routes[key] = routes
	return append([]router.Route(nil), routes...), nil
}

// PublicConfig is the document GET /v1/config serves on the mount groups
// selects, read without a request.
func (e *Engine) PublicConfig(groups billing.RouteGroups) (billing.PublicConfig, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return billing.PublicConfig{}, fmt.Errorf("openrails: engine is closed")
	}
	if e.App.Standalone {
		return billing.PublicConfig{}, fmt.Errorf("openrails: this engine is a standalone server's; read the server's GET /v1/config")
	}
	return embedhttp.ConfiguredPublicConfig(e.App.Runtime, groups)
}

// CustomerConfig serves GET /v1/me/config on the selected mount to the
// customer r, the host's own request, is signed in as: its status and body.
func (e *Engine) CustomerConfig(authenticator billingauth.Authenticator, prefix string, groups billing.RouteGroups, requireRecentSignInForStaffWrites bool, brand func(*http.Request) string, r *http.Request) (int, []byte, error) {
	routes, err := e.Routes(authenticator, prefix, groups, requireRecentSignInForStaffWrites, brand)
	if err != nil {
		return 0, nil, err
	}
	path := prefix + "/v1/me/config"
	for _, route := range routes {
		if route.Method != http.MethodGet || route.Path != path {
			continue
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, path, nil)
		if err != nil {
			return 0, nil, err
		}
		// The host's credentials and peer, without its body.
		req.Header = r.Header.Clone()
		for _, h := range []string{"Content-Length", "Content-Type", "Transfer-Encoding"} {
			req.Header.Del(h)
		}
		req.Host, req.RemoteAddr, req.TLS = r.Host, r.RemoteAddr, r.TLS
		status, body := inprocess.Record(route.Handler, req)
		return status, body, nil
	}
	return 0, nil, fmt.Errorf("openrails: the mount serves no GET %s", path)
}

func (e *Engine) buildRoutes(authenticator billingauth.Authenticator, prefix string, groups billing.RouteGroups, requireRecentSignInForStaffWrites bool, brand func(*http.Request) string) (routes []router.Route, err error) {
	defer func() {
		if v := recover(); v != nil {
			mount, ok := v.(httproutes.MountError)
			if !ok {
				panic(v)
			}
			routes, err = nil, mount
		}
	}()
	if prefix != "" {
		if err := config.ValidateMountPath("Routes.Prefix", prefix); err != nil {
			return nil, fmt.Errorf("openrails: %w", err)
		}
	}
	table, err := embedhttp.ConfiguredRoutes(e.Log, e.App.Runtime, authenticator, groups, requireRecentSignInForStaffWrites)
	if err != nil {
		return nil, err
	}
	for i := range table.Entries {
		table.Entries[i].Path = prefix + table.Entries[i].Path
	}
	if err := embedhttp.ValidateRouteTable(table); err != nil {
		return nil, err
	}
	logMount(e.Log, authenticator, prefix, groups, len(table.Entries))
	routes = router.FromTable(table)
	return e.guardRouteLifetimes(routes, brand), nil
}

func (e *Engine) guardRouteLifetimes(routes []router.Route, brand func(*http.Request) string) []router.Route {
	for i := range routes {
		handler := routes[i].Handler
		routes[i].Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The host owns its HTTP server, but a retained mounted route must
			// obey the same engine lifetime as an embedded Client.
			if err := e.CheckOpen(); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(api.Coded(billing.CodeServiceUnavailable, "OpenRails engine is closed").ToResponse())
				return
			}
			if brand != nil {
				if resolved := brand(r); resolved != "" {
					r = r.WithContext(httprequest.WithClientBrand(r.Context(), resolved))
				}
			}
			handler.ServeHTTP(w, r)
		})
	}
	return routes
}

// logMount names the Auth the mounted route groups answer to: the admin API
// at WARN, since it moves money.
func logMount(logger *slog.Logger, authenticator billingauth.Authenticator, prefix string, g billing.RouteGroups, routes int) {
	fields := []any{"prefix", prefix + "/v1", "routes", routes, "auth", fmt.Sprintf("%T", authenticator), "admin", g.Admin, "catalog", g.Catalog, "merchant_config", g.MerchantConfig, "metrics", g.Metrics, "programmatic", g.Programmatic}
	if httproutes.StaffGroups(g) {
		logger.With(fields...).Warn("openrails: staff routes mounted; each asks the caller's Can for its permission at the merchant or in the root scope")
		return
	}
	logger.With(fields...).Info("openrails: routes mounted")
}
