package router

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/request"
)

// RouteMeta carries static per-route HTTP edge policy from the route catalog.
type RouteMeta struct {
	Bucket        string
	MaxBodyBytes  int64
	StreamingBody bool
}

// Entry is an actual registration emitted by the neutral route functions.
type Entry struct {
	Method  string
	Path    string
	Handler http.Handler
	Browser bool
	Meta    RouteMeta
}

// Table records the same registrations that a ServeMux accepts.
type Table struct {
	Entries []Entry
	Log     *slog.Logger
}

func (t *Table) Handle(pattern string, h http.Handler) {
	t.HandleWithMeta(pattern, RouteMeta{}, h)
}

func (t *Table) HandleWithMeta(pattern string, meta RouteMeta, h http.Handler) {
	method, path, ok := strings.Cut(pattern, " ")
	if !ok {
		panic("route table requires a method and path")
	}
	t.Entries = append(t.Entries, Entry{Method: method, Path: path, Handler: h, Meta: meta})
}

func (t *Table) HandleFunc(pattern string, h http.HandlerFunc) { t.Handle(pattern, h) }

// Handler serves the table in a single ServeMux match. A path no route serves
// answers JSON route_not_found; a path served for other methods answers
// method_not_allowed with its Allow header.
func (t *Table) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, entry := range t.Entries {
		h := entry.Handler
		mux.Handle(entry.Method+" "+entry.Path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p, ok := w.(*matchWriter); ok {
				p.matched = true
				w = p.ResponseWriter
			}
			h.ServeHTTP(w, r)
		}))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := &matchWriter{ResponseWriter: w}
		mux.ServeHTTP(p, r)
		if p.matched {
			return
		}
		if p.status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", p.header.Get("Allow"))
			request.New(t.Log, w, r, nil).AbortCode(billing.CodeMethodNotAllowed, "")
			return
		}
		request.New(t.Log, w, r, nil).AbortCode(billing.CodeRouteNotFound, "")
	})
}

// matchWriter intercepts ServeMux's built-in 404/405/redirect writes when no
// registered handler matched. When a route matches, the wrapper flips matched
// and unwraps ResponseWriter before invoking the real handler, so matched
// requests see the original ResponseWriter untouched and allocate no header map.
type matchWriter struct {
	http.ResponseWriter
	header  http.Header
	status  int
	matched bool
}

func (p *matchWriter) Header() http.Header {
	if p.header == nil {
		p.header = http.Header{}
	}
	return p.header
}
func (p *matchWriter) Write(b []byte) (int, error) { return len(b), nil }
func (p *matchWriter) WriteHeader(status int)      { p.status = status }

// Wrap retains the global security chain on each native registration. Explicit
// browser OPTIONS make the HTTP contract independent of framework.
func (t *Table) Wrap(wrap func(Entry) http.Handler) {
	originals := append([]Entry(nil), t.Entries...)
	seen := make(map[string]bool)
	for _, r := range originals {
		seen[r.Method+" "+r.Path] = true
	}
	for i, r := range originals {
		t.Entries[i].Handler = wrap(r)
	}
	for i, r := range originals {
		if r.Browser && !seen[http.MethodOptions+" "+r.Path] {
			options := t.Entries[i]
			options.Method = http.MethodOptions
			t.Entries = append(t.Entries, options)
			seen[http.MethodOptions+" "+r.Path] = true
		}
	}
}
