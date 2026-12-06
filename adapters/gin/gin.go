// Package openrailsgin registers an OpenRails Engine's routes natively in Gin.
package openrailsgin

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/open-rails/openrails/embedded"
)

// Mount registers one native route per method and path of the routes
// selection selects (Engine.Routes) on the root engine: the API under
// selection.Prefix, e.g. Mount(r, engine, embedded.Routes{Auth: auth,
// Prefix: "/billing"}) serves /billing/v1/*. Gin keeps its own 404, 405 and
// redirect policy.
func Mount(router *gin.Engine, engine *embedded.Engine, selection embedded.Routes) error {
	if engine == nil || router == nil {
		return fmt.Errorf("openrailsgin: Mount requires a Gin engine and an OpenRails engine")
	}
	routes, err := engine.Routes(selection)
	if err != nil {
		return err
	}
	return MountRoutes(router, routes)
}

// MountRoutes registers a host-selected subset of Engine.Routes on the root
// engine. Hosts can own an individual route without duplicating path or HEAD
// handling.
func MountRoutes(router *gin.Engine, routes []embedded.Route) error {
	if router == nil {
		return fmt.Errorf("openrailsgin: MountRoutes requires a Gin engine")
	}
	heads := map[string]bool{}
	for _, route := range routes {
		if route.Method == http.MethodHead {
			heads[route.Path] = true
		}
	}
	for _, route := range routes {
		router.Handle(route.Method, nativePath(route.Path), gin.WrapH(route.Handler))
		if route.Method == http.MethodGet && !heads[route.Path] {
			router.Handle(http.MethodHead, nativePath(route.Path), gin.WrapH(route.Handler))
		}
	}
	return nil
}

func nativePath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			name := part[1 : len(part)-1]
			if strings.HasSuffix(name, "...") {
				parts[i] = "*" + strings.TrimSuffix(name, "...")
			} else {
				parts[i] = ":" + name
			}
		} else {
			parts[i] = strings.ReplaceAll(part, ":", `\:`)
		}
	}
	return strings.Join(parts, "/")
}
