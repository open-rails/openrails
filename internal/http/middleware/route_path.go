package middleware

import (
	"context"
	"net/http"
	"strings"

	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/logx"
)

type routePathKey struct{}

// RoutePolicy is the static edge policy pinned by the route catalog before
// rate-limiting and body-limit middleware run.
type RoutePolicy struct {
	Path          string
	Bucket        string
	MaxBodyBytes  int64
	StreamingBody bool
}

type routePolicyKey struct{}

// routeSlot is where WithRoutePath leaves the route template for the access
// log, which wraps the mux and so never sees the route's context.
type routeSlot struct{ path string }

type routeSlotKey struct{}

// WithRoutePath pins the route catalog's path, without the host's mount
// prefix, for rate-limit and captcha policy; the request URL is preserved for
// authentication, sender proofs, and host permission checks. canonicalPath is
// a path template, without its HTTP method. The route and the request's id
// label what it logs.
func WithRoutePath(canonicalPath string) HTTPMiddleware {
	return WithRoutePolicy(RoutePolicy{Path: canonicalPath})
}

// WithRoutePolicy pins the route catalog's path, rate-limit bucket, and body
// limit ahead of the shared HTTP middleware chain.
func WithRoutePolicy(policy RoutePolicy) HTTPMiddleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if slot, ok := r.Context().Value(routeSlotKey{}).(*routeSlot); ok {
				slot.path = policy.Path
			}
			ctx := logx.With(r.Context(), "route", policy.Path, "request_id", httprequest.EnsureRequestID(r))
			ctx = context.WithValue(ctx, routePathKey{}, policy.Path)
			ctx = context.WithValue(ctx, routePolicyKey{}, policy)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func routePolicyFromContext(r *http.Request) (RoutePolicy, bool) {
	if r == nil {
		return RoutePolicy{}, false
	}
	policy, ok := r.Context().Value(routePolicyKey{}).(RoutePolicy)
	return policy, ok
}

func policyRequestPath(r *http.Request) string {
	if path, ok := r.Context().Value(routePathKey{}).(string); ok && path != "" {
		return path
	}
	return r.URL.Path
}

// loggedPath is r's path as a log may hold it: a webhook URL's token segment,
// a CCBill PSP's secret, is replaced.
func loggedPath(r *http.Request) string {
	before, rest, found := strings.Cut(r.URL.Path, "/v1/webhooks/")
	if !found {
		return r.URL.Path
	}
	if segments := strings.SplitN(rest, "/", 3); len(segments) == 3 {
		return before + "/v1/webhooks/" + segments[0] + "/" + segments[1] + "/{token}"
	}
	return r.URL.Path
}
