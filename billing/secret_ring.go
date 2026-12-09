package billing

import "time"

// SecretEntry is one entry in a rotating secret ring. Value is omitted for
// write-only provider signing secrets (e.g. NMI, Stripe) and populated only for
// inbound URL tokens that merchants must view and paste into their provider
// dashboard (CCBill webhook_token).
type SecretEntry struct {
	ID        string     `json:"id"`
	Value     string     `json:"value,omitempty"`
	Hint      string     `json:"hint"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// SecretRing represents a rotating secret: the active current entry and any
// unexpired retiring entries still accepted during overlap.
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
