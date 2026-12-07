package billing

// CustomerAccountMode controls whether a merchant's customers are strictly
// isolated to the merchant (the default) or may opt into deployment-global
// network customer profiles ("Shop Pay" model) when Config.Network.Enabled is
// true.
type CustomerAccountMode string

const (
	// CustomerAccountModeIsolated strictly firewalls every customer inside the
	// merchant (the default for all merchants).
	CustomerAccountModeIsolated CustomerAccountMode = "isolated"
	// CustomerAccountModeShared allows verified shoppers with a deployment-global
	// network profile to use 1-click Shop Pay checkout and link a distinct
	// random merchant customer_id on this merchant. Requires Config.Network.Enabled.
	CustomerAccountModeShared CustomerAccountMode = "shared"
)

// Valid reports whether m is a defined CustomerAccountMode.
func (m CustomerAccountMode) Valid() bool {
	switch m {
	case CustomerAccountModeIsolated, CustomerAccountModeShared:
		return true
	default:
		return false
	}
}

// NetworkConfig configures the opt-in deployment-global customer profile layer
// ("Shop Pay" model) stored in a physically separate sibling PostgreSQL schema
// (<database.schema>_network). Disabled by default so standalone merchants
// remain strictly merchant-firewalled with zero network tables or routes.
type NetworkConfig struct {
	// Enabled turns on the deployment-global network schema, /v1/network/*
	// HTTP routes, native 1-click Shop Pay checkout, and lifecycle hooks.
	Enabled bool `yaml:"enabled"`
	// Schema names the sibling PostgreSQL schema holding network tables; empty
	// defaults to <database.schema>_network (for example billing_network).
	Schema string `yaml:"schema"`
}
