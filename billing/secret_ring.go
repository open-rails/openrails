package billing

import "time"

// SecretEntry is secret-free metadata for one entry in a rotating secret ring.
// Raw secret values are never returned over the API.
type SecretEntry struct {
	ID        string     `json:"id"`
	Hint      string     `json:"hint"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// SecretRing is secret-free metadata for a rotating secret: the active current
// secret and any unexpired retiring secrets still accepted during overlap.
type SecretRing struct {
	Current  *SecretEntry  `json:"current,omitempty"`
	Retiring []SecretEntry `json:"retiring,omitempty"`
}

// RetiringSecret declares one rotated-out webhook secret or token in a
// file-based merchant configuration. It verifies only until ExpiresAt.
type RetiringSecret struct {
	// Value is the rotated-out webhook signing secret or token.
	Value string `yaml:"value" json:"value"`
	// ExpiresAt ends the retiring secret's verification, RFC 3339.
	ExpiresAt time.Time `yaml:"expires_at" json:"expires_at"`
}
