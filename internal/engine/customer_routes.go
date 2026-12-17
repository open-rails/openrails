package engine

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/http/embedhttp"
	"github.com/open-rails/openrails/internal/http/router"
)

func (e *Engine) CustomerRoutes(prefix string, authenticator billingauth.Authenticator, resolve func(*http.Request, billingauth.Verified) (billing.CustomerBinding, error)) ([]router.Route, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, fmt.Errorf("openrails: engine is closed")
	}
	if prefix == "" {
		prefix = "/v1/me"
	}
	// Literal segments retain the ordinary mount policy. Native whole-segment
	// parameters are validated with the complete route table by ServeMux below.
	parts := strings.Split(prefix, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			name := strings.TrimSuffix(strings.TrimPrefix(part, "{"), "}")
			if name == "" || strings.ContainsAny(name, "{}./") {
				return nil, fmt.Errorf("openrails: invalid CustomerRoutes.Prefix parameter")
			}
			parts[i] = "parameter"
		}
	}
	if err := config.ValidateMountPath("CustomerRoutes.Prefix", strings.Join(parts, "/")); err != nil {
		return nil, err
	}
	table, err := embedhttp.BuildMappedCustomerRoutes(e.Log, e.App.Runtime, authenticator, resolve)
	if err != nil {
		return nil, err
	}
	for i := range table.Entries {
		table.Entries[i].Path = prefix + strings.TrimPrefix(table.Entries[i].Path, "/v1/me")
	}
	if err := embedhttp.ValidateRouteTable(table); err != nil {
		return nil, err
	}
	return e.guardRouteLifetimes(router.FromTable(table), nil), nil
}
