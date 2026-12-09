// Token minting, hashing, and route scope rules for short-lived opaque browser customer
// session tokens (csess_), their constant-shape SHA-256 hashing, and their
// /v1/me/* route scope rules.
package customersessions

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"strings"
)

// SecretPrefix marks a short-lived browser customer session secret for secret
// scanners and route-gate detection.
const SecretPrefix = "csess_"

// Issuer vouches for the customer identity authenticated by a customer session
// secret on CustomerMount (/v1/me/*).
const Issuer = "openrails:customer_session"

const (
	secretBytes = 32
	secretLen   = len(SecretPrefix) + 43 // base64url of 32 bytes, unpadded (49 chars total)
)

// IsToken reports whether raw carries the csess_ token prefix.
func IsToken(raw string) bool {
	return strings.HasPrefix(raw, SecretPrefix)
}

// NewSecret mints a new csess_ bearer secret and its 32-byte SHA-256 digest.
// Only the digest is persisted in PostgreSQL.
func NewSecret() (secret string, hash [32]byte, err error) {
	raw := make([]byte, secretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", [32]byte{}, err
	}
	secret = SecretPrefix + base64.RawURLEncoding.EncodeToString(raw)
	return secret, sha256.Sum256([]byte(secret)), nil
}

// Hash validates raw's prefix, fixed length, and base64url encoding before
// computing its SHA-256 digest. Malformed tokens return false without reaching
// the database.
func Hash(raw string) ([32]byte, bool) {
	if len(raw) != secretLen || !strings.HasPrefix(raw, SecretPrefix) {
		return [32]byte{}, false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw[len(SecretPrefix):])
	if err != nil || len(decoded) != secretBytes {
		return [32]byte{}, false
	}
	return sha256.Sum256([]byte(raw)), true
}
