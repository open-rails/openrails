// Package providerkit provides shared descriptor schemas, driver registries,
// validation, and per-merchant routing/caching plumbing used by external
// provider subsystems such as internal/taxproviders and
// internal/shippingproviders.
package providerkit

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/open-rails/openrails/internal/shared/httpx"
)

// ValueKind types a declared non-secret external provider setting.
type ValueKind string

const (
	ValueString ValueKind = "string"
	ValueBool   ValueKind = "bool"
	ValueInt    ValueKind = "int"
	ValueObject ValueKind = "object"
)

// SecretKey is one write-only credential slot stored in Vault under a
// merchant's provider document.
type SecretKey struct {
	Name             string
	Required         bool
	MerchantWritable bool
}

// SettingKey is one declared non-secret setting on a provider document.
type SettingKey struct {
	Name     string
	Kind     ValueKind
	Required bool
}

// Descriptor declares one external provider kind's configuration schema.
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

// AllowedEnvironments returns d.Environments, defaulting to ["live", "test"].
func (d Descriptor) AllowedEnvironments() []string {
	if len(d.Environments) == 0 {
		return []string{"live", "test"}
	}
	return d.Environments
}

// SupportsEnvironment reports whether env is valid for this driver.
func (d Descriptor) SupportsEnvironment(env string) bool {
	return slices.Contains(d.AllowedEnvironments(), env)
}

// BuildParams carries the decrypted configuration of one merchant's provider
// document when constructing a provider client.
type BuildParams struct {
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

// Entry is one merchant provider entry validated against its Descriptor.
type Entry struct {
	Key         string
	Kind        string
	Environment string
	Settings    map[string]any
	SecretKeys  []string
	Active      bool
	Archived    bool
}

// Normalize canonicalizes a provider kind or environment name.
func Normalize(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// SchemaTable stores registered provider descriptors for one provider domain
// (for example "tax provider" or "shipping provider").
type SchemaTable struct {
	pkgName string
	domain  string

	mu          sync.RWMutex
	descriptors map[string]Descriptor
}

// NewSchemaTable returns an empty SchemaTable for pkgName/domain.
func NewSchemaTable(pkgName, domain string) *SchemaTable {
	return &SchemaTable{
		pkgName:     pkgName,
		domain:      domain,
		descriptors: map[string]Descriptor{},
	}
}

// Register adds desc to the schema table.
func (t *SchemaTable) Register(desc Descriptor) {
	desc.Kind = Normalize(desc.Kind)
	if desc.Kind == "" {
		panic(t.pkgName + ": descriptor kind is required")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.descriptors[desc.Kind] = desc
}

// Get looks up a registered descriptor by kind.
func (t *SchemaTable) Get(kind string) (Descriptor, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	d, ok := t.descriptors[Normalize(kind)]
	return d, ok
}

// All returns all registered descriptors sorted by kind.
func (t *SchemaTable) All() []Descriptor {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]Descriptor, 0, len(t.descriptors))
	for _, d := range t.descriptors {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b Descriptor) int { return strings.Compare(a.Kind, b.Kind) })
	return out
}

// Require returns the descriptor for kind or an actionable error listing known kinds.
func (t *SchemaTable) Require(kind string) (Descriptor, error) {
	if d, ok := t.Get(kind); ok {
		return d, nil
	}
	all := t.All()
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
		return Descriptor{}, fmt.Errorf("unknown %s kind %q", t.domain, kind)
	}
	return Descriptor{}, fmt.Errorf("unknown %s kind %q (%s)", t.domain, kind, strings.Join(names, ", "))
}

// ValidateEntry validates a merchant provider entry against its Descriptor.
func (t *SchemaTable) ValidateEntry(e Entry) error {
	desc, err := t.Require(e.Kind)
	if err != nil {
		return err
	}
	env := cmp.Or(Normalize(e.Environment), "live")
	if !desc.SupportsEnvironment(env) {
		return fmt.Errorf("environment must be one of %s", strings.Join(desc.AllowedEnvironments(), ", "))
	}
	if e.Archived && e.Active {
		return fmt.Errorf("an archived %s cannot be active", t.domain)
	}
	for k, v := range e.Settings {
		spec, ok := desc.Setting(k)
		if !ok {
			return fmt.Errorf("%s %s does not accept setting %q", t.domain, desc.Kind, k)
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
			return fmt.Errorf("setting %q is required for %s %s", spec.Name, desc.Kind, t.domain)
		}
		if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
			return fmt.Errorf("setting %q is required for %s %s", spec.Name, desc.Kind, t.domain)
		}
	}
	if desc.ValidateSettings != nil {
		if err := desc.ValidateSettings(e.Settings); err != nil {
			return err
		}
	}
	present := make(map[string]bool, len(e.SecretKeys))
	for _, name := range e.SecretKeys {
		norm := Normalize(name)
		if _, ok := desc.Secret(norm); !ok {
			return fmt.Errorf("%s %s does not accept secret %q", t.domain, desc.Kind, name)
		}
		present[norm] = true
	}
	for _, slot := range desc.Secrets {
		if slot.Required && !present[slot.Name] {
			return fmt.Errorf("secret %q is required for %s %s", slot.Name, desc.Kind, t.domain)
		}
	}
	return nil
}

// ValidateDocument validates a merchant provider document and its secrets
// against its registered Descriptor.
func (t *SchemaTable) ValidateDocument(key string, d ProviderDocument) error {
	kind := Normalize(d.Kind)
	if err := t.ValidateEntry(Entry{
		Key:         key,
		Kind:        kind,
		Environment: d.Environment,
		Settings:    d.Settings,
		SecretKeys:  slices.Sorted(maps.Keys(d.Secrets)),
		Active:      d.Active,
		Archived:    d.Archived,
	}); err != nil {
		return err
	}
	if desc, ok := t.Get(kind); ok && desc.ValidateSecrets != nil {
		if err := desc.ValidateSecrets(d.Environment, d.Secrets); err != nil {
			return err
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
