package rails

import (
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

// Registry holds the process's registered Rails in stable declaration order and
// exposes typed capability lookup via As and WithCapability.
type Registry struct {
	order []Rail
	byID  map[models.Rail]Rail
}

// NewRegistry builds a Registry from list. Duplicate rail IDs or nil entries
// panic at construction time.
func NewRegistry(list ...Rail) *Registry {
	byID := make(map[models.Rail]Rail, len(list))
	order := make([]Rail, 0, len(list))
	for _, r := range list {
		if r == nil {
			panic("rails: nil rail passed to NewRegistry")
		}
		id := models.Rail(normalize.Lower(string(r.ID())))
		if id == "" {
			panic("rails: empty rail ID passed to NewRegistry")
		}
		if _, dup := byID[id]; dup {
			panic(fmt.Sprintf("rails: duplicate rail %q in NewRegistry", id))
		}
		byID[id] = r
		order = append(order, r)
	}
	return &Registry{order: order, byID: byID}
}

var defaultStaticRegistry = func() *Registry {
	list := make([]Rail, 0, len(descriptors))
	for _, d := range descriptors {
		list = append(list, NewStaticRail(d))
	}
	return NewRegistry(list...)
}()

// DefaultStatic returns the static Registry backed by Descriptor metadata only.
// Callers with no runtime-wired Registry (such as zero-value unit tests) fall
// back to this.
func DefaultStatic() *Registry {
	return defaultStaticRegistry
}

// Lookup returns the registered Rail for rail, normalizing case and whitespace.
func (r *Registry) Lookup(rail models.Rail) (Rail, bool) {
	if r == nil {
		return nil, false
	}
	found, ok := r.byID[models.Rail(normalize.Lower(string(rail)))]
	return found, ok
}

// All returns every registered Rail in declaration order.
func (r *Registry) All() []Rail {
	if r == nil {
		return nil
	}
	out := make([]Rail, len(r.order))
	copy(out, r.order)
	return out
}

// LookupWebhookIngestor returns the WebhookIngestor registered for source.
func (r *Registry) LookupWebhookIngestor(source models.EventSource) (WebhookIngestor, bool) {
	if r == nil {
		return nil, false
	}
	want := models.EventSource(strings.ToLower(strings.TrimSpace(string(source))))
	for _, rail := range r.order {
		if ing, ok := rail.(WebhookIngestor); ok && ing.WebhookSource() == want {
			return ing, true
		}
	}
	return nil, false
}

// As looks up rail in r and asserts it to capability T.
func As[T any](r *Registry, rail models.Rail) (T, bool) {
	var zero T
	found, ok := r.Lookup(rail)
	if !ok {
		return zero, false
	}
	capVal, ok := found.(T)
	return capVal, ok
}

// BrowserCSP merges the Content-Security-Policy origins of every registered
// rail in declaration order. The sandbox origin is needed when a page offers
// an NMI sandbox PSP alongside any other payment options.
func (r *Registry) BrowserCSP(nmiEnvironment billing.Environment) CSPSources {
	if r == nil {
		return CSPSources{}
	}
	var out CSPSources
	for _, rail := range r.order {
		csp := rail.Descriptor().BrowserCSP
		out.ScriptSrc = append(out.ScriptSrc, csp.ScriptSrc...)
		out.FrameSrc = append(out.FrameSrc, csp.FrameSrc...)
		out.ConnectSrc = append(out.ConnectSrc, csp.ConnectSrc...)
		out.StyleSrc = append(out.StyleSrc, csp.StyleSrc...)
		out.FontSrc = append(out.FontSrc, csp.FontSrc...)
		if rail.ID() == models.RailNMI && nmiEnvironment == billing.EnvironmentSandbox {
			out.ScriptSrc = append(out.ScriptSrc, nmiSandboxOrigin)
			out.FrameSrc = append(out.FrameSrc, nmiSandboxOrigin)
			out.ConnectSrc = append(out.ConnectSrc, nmiSandboxOrigin)
			out.StyleSrc = append(out.StyleSrc, nmiSandboxOrigin)
			out.FontSrc = append(out.FontSrc, nmiSandboxOrigin)
		}
	}
	return out
}

// WithCapability returns every registered Rail in r that implements T, in
// declaration order.
func WithCapability[T any](r *Registry) []T {
	if r == nil {
		return nil
	}
	var out []T
	for _, rail := range r.order {
		if capVal, ok := rail.(T); ok {
			out = append(out, capVal)
		}
	}
	return out
}
