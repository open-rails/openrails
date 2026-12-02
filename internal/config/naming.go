package config

import "github.com/open-rails/openrails/billing"

// NamingPolicy is a billing.NamingConfig with server.Config.WithDefaults'
// defaults filled.
type NamingPolicy struct {
	Enabled bool
}

// NormalizeNaming is c's policy.
func NormalizeNaming(c billing.NamingConfig) NamingPolicy {
	return NamingPolicy{Enabled: c.Enabled != nil && *c.Enabled}
}
