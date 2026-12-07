// Package shippingproviders defines the vendor-neutral external shipping
// provider descriptor/driver registry and MerchantShippingRouter that routes
// per-merchant Vault-backed shipping_providers/<key> configurations to
// registered drivers while falling back cleanly to embedded host-supplied
// billing.ShippingCalculator or ShippingSettings.Webhook.
package shippingproviders

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

// ValueKind types a declared non-secret shipping provider setting.
type ValueKind string

const (
	ValueString ValueKind = "string"
	ValueBool   ValueKind = "bool"
	ValueInt    ValueKind = "int"
	ValueObject ValueKind = "object"
)

// SecretKey is one write-only credential slot stored in Vault under
// <prefix>/merchants/<merchant_id>/shipping_providers/<key>.
type SecretKey struct {
	Name             string
	Required         bool
	MerchantWritable bool
}

// SettingKey is one declared non-secret setting on a shipping provider document.
type SettingKey struct {
	Name     string
	Kind     ValueKind
	Required bool
}

// Descriptor declares one external shipping provider kind's configuration schema.
type Descriptor struct {
	Kind         string
	DisplayName  string
	Environments []string
	Settings     []SettingKey
	Secrets      []SecretKey
	// ValidateSettings optionally runs driver-specific setting validation
	// beyond basic type/presence checks.
	ValidateSettings func(settings map[string]any) error
	// ValidateSecrets optionally validates secret values against the configured
	// environment (such as enforcing API key prefixes without echoing secrets).
	ValidateSecrets func(environment string, secrets map[string]string) error
}

// SettingNames returns the sorted list of declared setting keys.
func (d Descriptor) SettingNames() []string {
	out := make([]string, 0, len(d.Settings))
	for _, s := range d.Settings {
		out = append(out, s.Name)
	}
	slices.Sort(out)
	return out
}

// Setting looks up a declared setting by name.
func (d Descriptor) Setting(name string) (SettingKey, bool) {
	for _, s := range d.Settings {
		if s.Name == name {
			return s, true
		}
	}
	return SettingKey{}, false
}

// Secret looks up a declared secret slot by name.
func (d Descriptor) Secret(name string) (SecretKey, bool) {
	for _, s := range d.Secrets {
		if s.Name == name {
			return s, true
		}
	}
	return SecretKey{}, false
}

// SupportsEnvironment reports whether env is valid for this driver.
func (d Descriptor) SupportsEnvironment(env string) bool {
	if len(d.Environments) == 0 {
		return env == "live" || env == "test"
	}
	return slices.Contains(d.Environments, env)
}

// BuildOptions carries the decrypted configuration of one merchant's shipping
// provider document when constructing a billing.ShippingCalculator.
type BuildOptions struct {
	Key                   string
	Kind                  string
	Environment           string
	Settings              map[string]any
	Secrets               map[string]string
	EndpointOverride      string
	Transport             http.RoundTripper
	Policy                httpx.Policy
	AllowInsecureLoopback bool
}

// Driver constructs a billing.ShippingCalculator for one external shipping provider kind.
type Driver interface {
	Descriptor() Descriptor
	New(ctx context.Context, opts BuildOptions) (billing.ShippingCalculator, error)
}

// Entry is one merchant shipping provider entry validated against its Descriptor.
type Entry struct {
	Key         string
	Kind        string
	Environment string
	Settings    map[string]any
	SecretKeys  []string
	Active      bool
	Archived    bool
}

// Normalize canonicalizes a shipping provider kind name.
func Normalize(kind string) string {
	return strings.ToLower(strings.TrimSpace(kind))
}

var (
	descriptorsMu sync.RWMutex
	descriptors   = map[string]Descriptor{}
)

// RegisterDescriptor registers a descriptor in the package-level schema table
// used by config/merchantdocs decoders.
func RegisterDescriptor(desc Descriptor) {
	desc.Kind = Normalize(desc.Kind)
	if desc.Kind == "" {
		panic("shippingproviders: descriptor kind is required")
	}
	descriptorsMu.Lock()
	defer descriptorsMu.Unlock()
	descriptors[desc.Kind] = desc
}

// GetDescriptor looks up a registered shipping provider descriptor by kind.
func GetDescriptor(kind string) (Descriptor, bool) {
	descriptorsMu.RLock()
	defer descriptorsMu.RUnlock()
	d, ok := descriptors[Normalize(kind)]
	return d, ok
}

// RequireDescriptor returns the descriptor for kind or an actionable error.
func RequireDescriptor(kind string) (Descriptor, error) {
	if d, ok := GetDescriptor(kind); ok {
		return d, nil
	}
	all := AllDescriptors()
	names := make([]string, 0, len(all))
	for _, d := range all {
		names = append(names, d.Kind)
	}
	if strings.TrimSpace(kind) == "" {
		if len(names) == 0 {
			return Descriptor{}, fmt.Errorf("kind is required")
		}
		return Descriptor{}, fmt.Errorf("kind is required (%s)", strings.Join(names, ", "))
	}
	if len(names) == 0 {
		return Descriptor{}, fmt.Errorf("unknown shipping provider kind %q", kind)
	}
	return Descriptor{}, fmt.Errorf("unknown shipping provider kind %q (%s)", kind, strings.Join(names, ", "))
}

// AllDescriptors returns all registered descriptors sorted by kind.
func AllDescriptors() []Descriptor {
	descriptorsMu.RLock()
	defer descriptorsMu.RUnlock()
	out := make([]Descriptor, 0, len(descriptors))
	for _, d := range descriptors {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b Descriptor) int { return strings.Compare(a.Kind, b.Kind) })
	return out
}

// ValidateEntry validates a merchant shipping provider entry against its Descriptor.
func ValidateEntry(e Entry) error {
	desc, err := RequireDescriptor(e.Kind)
	if err != nil {
		return err
	}
	env := strings.ToLower(strings.TrimSpace(e.Environment))
	if env == "" {
		env = "live"
	}
	if !desc.SupportsEnvironment(env) {
		allowed := desc.Environments
		if len(allowed) == 0 {
			allowed = []string{"live", "test"}
		}
		return fmt.Errorf("environment must be one of %s", strings.Join(allowed, ", "))
	}
	if e.Archived && e.Active {
		return fmt.Errorf("an archived shipping provider cannot be active")
	}
	for k, v := range e.Settings {
		spec, ok := desc.Setting(k)
		if !ok {
			return fmt.Errorf("shipping provider %s does not accept setting %q", desc.Kind, k)
		}
		if err := validateSettingValue(spec, v); err != nil {
			return err
		}
	}
	for _, spec := range desc.Settings {
		if !spec.Required {
			continue
		}
		v, ok := e.Settings[spec.Name]
		if !ok || v == nil {
			return fmt.Errorf("setting %q is required for %s shipping provider", spec.Name, desc.Kind)
		}
		if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
			return fmt.Errorf("setting %q is required for %s shipping provider", spec.Name, desc.Kind)
		}
	}
	if desc.ValidateSettings != nil {
		if err := desc.ValidateSettings(e.Settings); err != nil {
			return err
		}
	}
	// Validate secrets (unknown secret names refused; required secrets must exist).
	present := make(map[string]bool, len(e.SecretKeys))
	for _, name := range e.SecretKeys {
		norm := strings.ToLower(strings.TrimSpace(name))
		if _, ok := desc.Secret(norm); !ok {
			return fmt.Errorf("shipping provider %s does not accept secret %q", desc.Kind, name)
		}
		present[norm] = true
	}
	for _, slot := range desc.Secrets {
		if slot.Required && !present[slot.Name] {
			return fmt.Errorf("secret %q is required for %s shipping provider", slot.Name, desc.Kind)
		}
	}
	return nil
}

func validateSettingValue(spec SettingKey, v any) error {
	if v == nil {
		if spec.Required {
			return fmt.Errorf("setting %q is required", spec.Name)
		}
		return nil
	}
	switch spec.Kind {
	case ValueString:
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("setting %q must be a string", spec.Name)
		}
		if spec.Required && strings.TrimSpace(s) == "" {
			return fmt.Errorf("setting %q must not be empty", spec.Name)
		}
	case ValueBool:
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("setting %q must be true or false", spec.Name)
		}
	case ValueInt:
		switch n := v.(type) {
		case int, int64, uint64:
			_ = n
		case float64:
			if n != float64(int64(n)) {
				return fmt.Errorf("setting %q must be an integer", spec.Name)
			}
		case json.Number:
			if _, err := n.Int64(); err != nil {
				return fmt.Errorf("setting %q must be an integer", spec.Name)
			}
		default:
			return fmt.Errorf("setting %q must be an integer", spec.Name)
		}
	case ValueObject:
		if _, ok := v.(map[string]any); !ok {
			return fmt.Errorf("setting %q must be an object", spec.Name)
		}
	}
	return nil
}
