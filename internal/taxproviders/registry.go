package taxproviders

import (
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/providerkit"
)

// Registry holds registered external tax provider drivers by normalized kind.
type Registry struct {
	inner *providerkit.Registry[Driver]
}

// NewRegistry builds a registry populated with drivers.
func NewRegistry(drivers ...Driver) *Registry {
	return &Registry{
		inner: providerkit.NewRegistry("taxproviders", schemas, drivers...),
	}
}

// DefaultRegistry returns a registry containing all built-in external tax
// provider drivers.
func DefaultRegistry() *Registry {
	return NewRegistry(HTTPDriver{}, SphereDriver{}, AnrokDriver{}, NumeralDriver{}, AvalaraDriver{})
}

// Register adds driver to r and registers its descriptor in the schema table.
func (r *Registry) Register(driver Driver) {
	if r == nil {
		return
	}
	if r.inner == nil {
		r.inner = providerkit.NewRegistry[Driver]("taxproviders", schemas)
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

// All returns descriptors for every registered driver, sorted by kind.
func (r *Registry) All() []Descriptor {
	if r == nil {
		return nil
	}
	return r.inner.All()
}

// Build constructs a billing.TaxCalculator for creds using the matching driver.
func (r *Registry) Build(creds Credentials) (billing.TaxCalculator, error) {
	d, ok := r.Lookup(creds.Kind)
	if !ok {
		return nil, fmt.Errorf("taxproviders: no driver registered for kind %q", creds.Kind)
	}
	return d.New(creds)
}
