package billing

// NamingConfig is the standalone server's rename policy for merchant names.
// A renamed merchant answers only at its new name. Unset, renames are on.
type NamingConfig struct {
	// Enabled lets a merchant rename itself.
	Enabled *bool `yaml:"enabled"`
}
