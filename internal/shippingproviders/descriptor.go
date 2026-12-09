// Package shippingproviders defines the vendor-neutral external shipping
// provider descriptor/driver registry and MerchantShippingRouter that routes
// per-merchant Vault-backed shipping_providers/<key> configurations to
// registered drivers while falling back cleanly to embedded host-supplied
// billing.ShippingCalculator or ShippingSettings.Webhook.
package shippingproviders

import (
	"context"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/providerkit"
	"github.com/open-rails/openrails/internal/shared/exthttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

// Type aliases over internal/providerkit keep shippingproviders' public surface
// compact without duplicating schema, validation, or build plumbing.
type (
	ValueKind    = providerkit.ValueKind
	SecretKey    = providerkit.SecretKey
	SettingKey   = providerkit.SettingKey
	Descriptor   = providerkit.Descriptor
	BuildOptions = providerkit.BuildParams
	Entry        = providerkit.Entry
	ProviderDoc  = providerkit.ProviderDoc
)

const (
	ValueString = providerkit.ValueString
	ValueBool   = providerkit.ValueBool
	ValueInt    = providerkit.ValueInt
	ValueObject = providerkit.ValueObject
)

// Driver constructs a billing.ShippingCalculator for one external shipping provider kind.
type Driver interface {
	Descriptor() Descriptor
	New(ctx context.Context, opts BuildOptions) (billing.ShippingCalculator, error)
}

var schemas = providerkit.NewSchemaTable("shippingproviders", "shipping provider")

// Normalize canonicalizes a shipping provider kind name.
func Normalize(kind string) string { return providerkit.Normalize(kind) }

// RegisterDescriptor registers a descriptor in the package-level schema table
// used by config/merchantdocs decoders.
func RegisterDescriptor(desc Descriptor) { schemas.Register(desc) }

// GetDescriptor looks up a registered shipping provider descriptor by kind.
func GetDescriptor(kind string) (Descriptor, bool) { return schemas.Get(kind) }

// RequireDescriptor returns the descriptor for kind or an actionable error.
func RequireDescriptor(kind string) (Descriptor, error) { return schemas.Require(kind) }

// AllDescriptors returns all registered descriptors sorted by kind.
func AllDescriptors() []Descriptor { return schemas.All() }

// ValidateEntry validates a merchant shipping provider entry against its Descriptor.
func ValidateEntry(e Entry) error { return schemas.ValidateEntry(e) }

// ValidateDocument validates a merchant shipping provider document and its
// secrets against its Descriptor.
func ValidateDocument(key string, d providerkit.ProviderDocument) error {
	return schemas.ValidateDocument(key, d)
}

func validateOptionalBaseURL(settings map[string]any, key string, maxBytes int) error {
	raw, exists := settings[key]
	if !exists || raw == nil {
		return nil
	}
	s, ok := raw.(string)
	if !ok {
		return fmt.Errorf("%s must be a string", key)
	}
	if normalize.ContainsControlChar(s) {
		return fmt.Errorf("%s must not contain control characters", key)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	if maxBytes > 0 && len(trimmed) > maxBytes {
		return fmt.Errorf("%s must be at most %d bytes", key, maxBytes)
	}
	// Persisted settings require HTTPS and a public host under httpx.Policy;
	// loopback HTTP overrides are only supplied via ProviderEndpoints/RouterOptions.
	if _, err := exthttp.ValidateBaseURL(trimmed, httpx.Policy{}, false); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return nil
}

func resolveBaseURL(opts BuildOptions, key, prefix string) (string, error) {
	if override := strings.TrimSpace(opts.EndpointOverride); override != "" {
		return override, nil
	}
	raw, exists := opts.Settings[key]
	if !exists || raw == nil {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s: %s must be a string", prefix, key)
	}
	if normalize.ContainsControlChar(s) {
		return "", fmt.Errorf("%s: %s must not contain control characters", prefix, key)
	}
	return strings.TrimSpace(s), nil
}
