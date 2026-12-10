package idempotency

import (
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// RequireKey validates a write's Idempotency-Key header: trimmed, 1 to 255
// bytes, never card data.
func RequireKey(key string) (string, error) {
	key, err := RequireRequestKey(key)
	if err == nil && cardguard.ContainsPAN(key) {
		err = apperr.Invalidf("Idempotency-Key must not contain card data").WithParam("Idempotency-Key")
	}
	return key, err
}

// RequireKeyQuery validates a GET collection read's idempotency_key query
// parameter: trimmed, 1 to 255 bytes, never card data.
func RequireKeyQuery(key string) (string, error) {
	key = strings.TrimSpace(key)
	switch {
	case key == "":
		return "", apperr.New(http.StatusBadRequest, billing.CodeIdempotencyKeyRequired, "The operation needs an idempotency_key query parameter.").WithParam("idempotency_key")
	case len(key) > 255:
		return "", apperr.Invalidf("idempotency_key is 1 to 255 bytes").WithParam("idempotency_key")
	case cardguard.ContainsPAN(key):
		return "", apperr.Invalidf("idempotency_key must not contain card data").WithParam("idempotency_key")
	}
	return key, nil
}

// RequireRequestKey checks an Idempotency-Key's presence and length alone.
func RequireRequestKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	switch {
	case key == "":
		return "", apperr.New(http.StatusBadRequest, billing.CodeIdempotencyKeyRequired, "The operation needs an Idempotency-Key header.")
	case len(key) > 255:
		return "", apperr.Invalidf("Idempotency-Key is 1 to 255 bytes").WithParam("Idempotency-Key")
	}
	return key, nil
}
