package providerkit

import (
	"slices"
	"strings"
	"sync"
)

// Describable is implemented by provider drivers that declare a Descriptor.
type Describable interface {
	Descriptor() Descriptor
}

// Registry holds registered external provider drivers by normalized kind.
type Registry[D Describable] struct {
	pkgName string
	schemas *SchemaTable

	mu      sync.RWMutex
	drivers map[string]D
}

// NewRegistry constructs a Registry bound to schemas and populated with drivers.
func NewRegistry[D Describable](pkgName string, schemas *SchemaTable, drivers ...D) *Registry[D] {
	r := &Registry[D]{
		pkgName: pkgName,
		schemas: schemas,
		drivers: make(map[string]D, len(drivers)),
	}
	for _, d := range drivers {
		if any(d) != nil {
			r.Register(d)
		}
	}
	return r
}

// Register adds driver to r and registers its descriptor in the backing schema table.
func (r *Registry[D]) Register(driver D) {
	if r == nil || any(driver) == nil {
		return
	}
	desc := driver.Descriptor()
	kind := Normalize(desc.Kind)
	if kind == "" {
		panic(r.pkgName + ": driver descriptor kind is required")
	}
	desc.Kind = kind
	if r.schemas != nil {
		r.schemas.Register(desc)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drivers == nil {
		r.drivers = map[string]D{}
	}
	r.drivers[kind] = driver
}

// Lookup returns the registered driver for kind.
func (r *Registry[D]) Lookup(kind string) (D, bool) {
	var zero D
	if r == nil {
		return zero, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.drivers[Normalize(kind)]
	return d, ok
}

// Descriptor returns the descriptor for kind if registered in r.
func (r *Registry[D]) Descriptor(kind string) (Descriptor, bool) {
	d, ok := r.Lookup(kind)
	if !ok {
		return Descriptor{}, false
	}
	return d.Descriptor(), true
}

// All returns descriptors for every registered driver, sorted by kind.
func (r *Registry[D]) All() []Descriptor {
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
