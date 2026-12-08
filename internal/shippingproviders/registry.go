package shippingproviders

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/open-rails/openrails/billing"
)

// Registry holds registered external shipping provider drivers by normalized kind.
type Registry struct {
	mu      sync.RWMutex
	drivers map[string]Driver
}

// NewRegistry builds a registry populated with drivers.
func NewRegistry(drivers ...Driver) *Registry {
	r := &Registry{drivers: make(map[string]Driver, len(drivers))}
	for _, d := range drivers {
		if d != nil {
			r.Register(d)
		}
	}
	return r
}

// DefaultRegistry returns a registry containing all built-in external shipping
// provider drivers.
func DefaultRegistry() *Registry {
	return NewRegistry(EasyPostDriver{}, ShippoDriver{}, ShipEngineDriver{})
}

// Register adds driver to r and registers its descriptor in the schema table.
func (r *Registry) Register(driver Driver) {
	if r == nil || driver == nil {
		return
	}
	desc := driver.Descriptor()
	kind := Normalize(desc.Kind)
	if kind == "" {
		panic("shippingproviders: driver descriptor kind is required")
	}
	desc.Kind = kind
	RegisterDescriptor(desc)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drivers == nil {
		r.drivers = map[string]Driver{}
	}
	r.drivers[kind] = driver
}

// Lookup returns the registered driver for kind.
func (r *Registry) Lookup(kind string) (Driver, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.drivers[Normalize(kind)]
	return d, ok
}

// Descriptor returns the descriptor for kind if registered in r.
func (r *Registry) Descriptor(kind string) (Descriptor, bool) {
	d, ok := r.Lookup(kind)
	if !ok {
		return Descriptor{}, false
	}
	return d.Descriptor(), true
}

// List returns descriptors for every registered driver, sorted by kind.
func (r *Registry) List() []Descriptor {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Descriptor, 0, len(r.drivers))
	for _, d := range r.drivers {
		out = append(out, d.Descriptor())
	}
	slices.SortFunc(out, func(a, b Descriptor) int { return strings.Compare(a.Kind, b.Kind) })
	return out
}

// Build constructs a billing.ShippingCalculator for opts using the matching driver.
func (r *Registry) Build(ctx context.Context, opts BuildOptions) (billing.ShippingCalculator, error) {
	d, ok := r.Lookup(opts.Kind)
	if !ok {
		return nil, fmt.Errorf("shippingproviders: no driver registered for kind %q", opts.Kind)
	}
	return d.New(ctx, opts)
}
