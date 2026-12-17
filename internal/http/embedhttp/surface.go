package embedhttp

import (
	"log/slog"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/captcha"
	"github.com/open-rails/openrails/internal/http/middleware"
	"github.com/open-rails/openrails/internal/http/router"
	"github.com/open-rails/openrails/internal/shared/iputil"
)

// SurfaceStack configures the net/http security middleware stack shared by the
// embedded and standalone HTTP surfaces.
type SurfaceStack struct {
	Log     *slog.Logger
	Runtime *app.Runtime
	// Auth supplies optional Authenticator-advertised CORS headers (auth.Headers).
	Auth any
	// RequestLog enables access logging; SkipLogPaths omits health probes.
	RequestLog   bool
	SkipLogPaths []string
	// Credentials enforces explicit billing credentials; nil defaults to
	// billingauth.ExplicitCredentials.
	Credentials middleware.HTTPMiddleware
	// RateLimit reuses an already-built rate limiter; nil builds a dynamic
	// limiter from Runtime.
	RateLimit middleware.HTTPMiddleware
}

// RateLimiter returns s.RateLimit when set, otherwise builds a runtime-backed
// dynamic rate limiter (nil-safe when Runtime is nil).
func (s SurfaceStack) RateLimiter() middleware.HTTPMiddleware {
	if s.RateLimit != nil {
		return s.RateLimit
	}
	var (
		cfgFn    func() *billing.Config
		state    *abusestate.Store
		store    *captcha.ChallengeStore
		resolver *iputil.TrustedProxies
	)
	if s.Runtime != nil {
		cfgFn = s.Runtime.EffectiveConfig
		state = s.Runtime.AbuseState
		store = s.Runtime.CaptchaStore
		resolver = s.Runtime.TrustedProxies
	}
	return middleware.RateLimitHTTPDynamic(s.Log, cfgFn, state, store, resolver)
}

func (s SurfaceStack) trustedProxies() *iputil.TrustedProxies {
	if s.Runtime == nil {
		return nil
	}
	return s.Runtime.TrustedProxies
}

// WrapHandler wraps next with the shared HTTP security middleware chain.
func (s SurfaceStack) WrapHandler(next http.Handler, browser func(*http.Request) bool) http.Handler {
	credentials := s.Credentials
	if credentials == nil {
		credentials = middleware.HTTPMiddleware(billingauth.ExplicitCredentials)
	}
	mw := make([]middleware.HTTPMiddleware, 0, 7)
	mw = append(mw, middleware.RecoverHTTP(s.Log))
	if s.RequestLog {
		mw = append(mw, middleware.RequestLogHTTP(s.Log, s.trustedProxies(), s.SkipLogPaths...))
	}
	mw = append(mw,
		middleware.SecurityHeadersHTTP(),
		middleware.PermissiveCORSHTTP(browser, s.Auth),
		credentials,
		s.RateLimiter(),
		middleware.RequestLimitsHTTP(middleware.DefaultMaxBodyBytes),
	)
	return middleware.ChainHTTP(next, mw...)
}

// WrapEntry wraps a single route-table entry, pinning its canonical route
// policy ahead of the shared security chain.
func (s SurfaceStack) WrapEntry(entry router.Entry) http.Handler {
	policy := middleware.RoutePolicy{
		Path:          entry.Path,
		Bucket:        entry.Meta.Bucket,
		MaxBodyBytes:  entry.Meta.MaxBodyBytes,
		StreamingBody: entry.Meta.StreamingBody,
	}
	return middleware.WithRoutePolicy(policy)(s.WrapHandler(entry.Handler, func(*http.Request) bool { return entry.Browser }))
}

// WrapTable wraps every entry in table with one shared rate limiter and adds
// explicit browser-tier OPTIONS entries via router.Table.Wrap.
func (s SurfaceStack) WrapTable(table *router.Table) {
	if s.RateLimit == nil {
		s.RateLimit = s.RateLimiter()
	}
	table.Wrap(s.WrapEntry)
}

// RouteRecorder tracks registered route patterns and which ones belong to the
// permissive-CORS browser tier, feeding both whole-mux preflight matching
// (MatchBrowser) and per-entry router.Table wrapping (MarkBrowser / NativeTable).
type RouteRecorder struct {
	patterns        []string
	browserPatterns map[string]bool
	browserPaths    *middleware.BrowserTierRoutes
}

// Record records pattern as a non-browser route.
func (r *RouteRecorder) Record(pattern string) {
	r.patterns = append(r.patterns, pattern)
}

// RecordBrowser records pattern as a browser-tier permissive-CORS route.
func (r *RouteRecorder) RecordBrowser(pattern string) {
	r.Record(pattern)
	if r.browserPatterns == nil {
		r.browserPatterns = make(map[string]bool)
	}
	r.browserPatterns[pattern] = true
	if r.browserPaths == nil {
		r.browserPaths = middleware.NewBrowserTierRoutes()
	}
	r.browserPaths.Add(pattern)
}

// Patterns returns a copy of all recorded patterns in registration order.
func (r *RouteRecorder) Patterns() []string {
	out := make([]string, len(r.patterns))
	copy(out, r.patterns)
	return out
}

// MatchBrowser reports whether req's path belongs to a recorded browser-tier
// route, independent of HTTP method (so OPTIONS preflights match).
func (r *RouteRecorder) MatchBrowser(req *http.Request) bool {
	if r == nil {
		return false
	}
	return r.browserPaths.Match(req)
}

// MarkBrowser stamps Entry.Browser on every entry in table from the recorded
// browser-tier patterns.
func (r *RouteRecorder) MarkBrowser(table *router.Table) {
	for i := range table.Entries {
		entry := &table.Entries[i]
		entry.Browser = r.browserPatterns[entry.Method+" "+entry.Path]
	}
}

// NativeTable copies table's entries excluding omitPaths, stamping Entry.Browser
// on each retained entry from the recorded browser-tier patterns.
func (r *RouteRecorder) NativeTable(table *router.Table, omitPaths ...string) *router.Table {
	omit := make(map[string]bool, len(omitPaths))
	for _, p := range omitPaths {
		omit[p] = true
	}
	out := &router.Table{Log: table.Log, Entries: make([]router.Entry, 0, len(table.Entries))}
	for _, entry := range table.Entries {
		if omit[entry.Path] {
			continue
		}
		entry.Browser = r.browserPatterns[entry.Method+" "+entry.Path]
		out.Entries = append(out.Entries, entry)
	}
	return out
}
