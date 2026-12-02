// Package paymentpage is the payment page: an invoice's pay URL on
// the checkout origin (a merchant invoice's, or a customer's own invoice's), the
// secret it carries, the page served there and what the secret opens. The secret
// acts as the invoice's customer, for that invoice alone, and only on the
// checkout origin (Stripe's client secret).
package paymentpage

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"strings"

	"github.com/open-rails/openrails/billing"
)

// SecretPrefix marks a pay URL's secret, for secret scanners.
const SecretPrefix = "pus_"

const (
	secretBytes = 32
	secretLen   = len(SecretPrefix) + 43 // base64url of 32 bytes, unpadded
)

// NewSecret mints a pay URL secret and its authentication hash. Attach stores
// the hash on the invoice and retains the secret in its bounded creation receipt.
func NewSecret() (secret string, hash []byte, err error) {
	raw := make([]byte, secretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	secret = SecretPrefix + base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(secret))
	return secret, sum[:], nil
}

// Hash is the stored form of a presented secret; false when it is not shaped
// like one, so a malformed bearer never reaches the database.
func Hash(secret string) ([]byte, bool) {
	if len(secret) != secretLen || !strings.HasPrefix(secret, SecretPrefix) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(secret[len(SecretPrefix):])
	if err != nil || len(raw) != secretBytes {
		return nil, false
	}
	sum := sha256.Sum256([]byte(secret))
	return sum[:], true
}

// PagePrefix starts every invoice page's path on the checkout origin.
const PagePrefix = "/pay/"

// PagePath is the page's path for an invoice on the checkout origin.
func PagePath(invoice billing.InvoiceID) string { return PagePrefix + invoice.String() }

// URL is the pay URL: the page for the invoice on the checkout origin,
// with the secret in the fragment, which browsers never send to a server.
func URL(origin string, invoice billing.InvoiceID, secret string) string {
	return documentURL(origin, invoice.String(), secret)
}

func documentURL(origin, id, secret string) string {
	return strings.TrimRight(origin, "/") + PagePrefix + id + "#" + secret
}
