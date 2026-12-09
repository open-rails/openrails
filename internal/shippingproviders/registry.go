package shippingproviders

import (
	"context"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/providerkit"
)

// Registry holds registered external shipping provider drivers by normalized kind.
type Registry struct {
	inner *providerkit.Registry[Driver]
}

// NewRegistry builds a registry populated with drivers.
func NewRegistry(drivers ...Driver) *Registry {
	return &Registry{
		inner: providerkit.NewRegistry("shippingproviders", schemas, drivers...),
	}
}

// DefaultRegistry returns a registry containing all built-in external shipping
// provider drivers.
func DefaultRegistry() *Registry {
	return NewRegistry(EasyPostDriver{}, ShippoDriver{}, ShipEngineDriver{})
}

// Register adds driver to r and registers its descriptor in the schema table.
func (r *Registry) Register(driver Driver) {
	if r == nil {
		return
	}
	if r.inner == nil {
		r.inner = providerkit.NewRegistry[Driver]("shippingproviders", schemas)
	}
	r.inner.Register(driver)
}

// Lookup returns the registered driver for kind.
func (r *Registry) Lookup(kind string) (Driver, bool) {
	if r == nil {
		return nil, false
	}
	return r.inner.Lookup(kind)
}

// Descriptor returns the descriptor for kind if registered in r.
func (r *Registry) Descriptor(kind string) (Descriptor, bool) {
	if r == nil {
		return Descriptor{}, false
	}
	return r.inner.Descriptor(kind)
}

// List returns descriptors for every registered driver, sorted by kind.
func (r *Registry) List() []Descriptor {
	if r == nil {
		return nil
	}
	return r.inner.All()
}

// Build constructs a billing.ShippingCalculator for opts using the matching driver.
func (r *Registry) Build(ctx context.Context, opts BuildOptions) (billing.ShippingCalculator, error) {
	d, ok := r.Lookup(opts.Kind)
	if !ok {
		return nil, fmt.Errorf("shippingproviders: no driver registered for kind %q", opts.Kind)
	}
	return d.New(ctx, opts)
}
