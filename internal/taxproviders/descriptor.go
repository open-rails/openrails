// Package taxproviders defines the vendor-neutral external tax provider
// descriptor/driver registry and MerchantTaxRouter that routes per-merchant
// Vault-backed tax_providers/<key> configurations to registered drivers while
// falling back cleanly to embedded host-supplied billing.TaxCalculator.
package taxproviders

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/providerkit"
)

// Type aliases over internal/providerkit keep taxproviders' public surface
// compact without duplicating schema, validation, or credential plumbing.
type (
	ValueKind   = providerkit.ValueKind
	SecretKey   = providerkit.SecretKey
	SettingKey  = providerkit.SettingKey
	Descriptor  = providerkit.Descriptor
	Credentials = providerkit.BuildParams
	Entry       = providerkit.Entry
	ProviderDoc = providerkit.ProviderDoc
)

const (
	ValueString = providerkit.ValueString
	ValueBool   = providerkit.ValueBool
	ValueInt    = providerkit.ValueInt
	ValueObject = providerkit.ValueObject
)

// Driver constructs a billing.TaxCalculator for one external tax provider kind.
type Driver interface {
	Descriptor() Descriptor
	New(creds Credentials) (billing.TaxCalculator, error)
}

var schemas = providerkit.NewSchemaTable("taxproviders", "tax provider")

// Normalize canonicalizes a tax provider kind name.
func Normalize(kind string) string { return providerkit.Normalize(kind) }

// RegisterDescriptor registers a descriptor in the package-level schema table
// used by config/merchantdocs decoders.
func RegisterDescriptor(desc Descriptor) { schemas.Register(desc) }

// GetDescriptor looks up a registered tax provider descriptor by kind.
func GetDescriptor(kind string) (Descriptor, bool) { return schemas.Get(kind) }

// RequireDescriptor returns the descriptor for kind or an actionable error.
func RequireDescriptor(kind string) (Descriptor, error) { return schemas.Require(kind) }

// AllDescriptors returns all registered descriptors sorted by kind.
func AllDescriptors() []Descriptor { return schemas.All() }

// ValidateEntry validates a merchant tax provider entry against its Descriptor.
func ValidateEntry(e Entry) error { return schemas.ValidateEntry(e) }

// ValidateDocument validates a merchant tax provider document and its secrets
// against its Descriptor.
func ValidateDocument(key string, d providerkit.ProviderDocument) error {
	return schemas.ValidateDocument(key, d)
}
