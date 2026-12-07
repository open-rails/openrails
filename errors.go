package openrails

import (
	"errors"

	"github.com/open-rails/openrails/billing"
)

// IsNotFound reports whether err represents a missing resource (HTTP 404 or
// equivalent in-process refusal).
func IsNotFound(err error) bool {
	return errors.Is(err, billing.ErrNotFound)
}

// IsInsufficientCredits reports whether err represents a customer balance
// refusal (HTTP 402 insufficient_credits).
func IsInsufficientCredits(err error) bool {
	return errors.Is(err, billing.ErrInsufficientCredits)
}

// ErrorCode returns the wire error code of an OpenRails refusal, if err carries
// one.
func ErrorCode(err error) (billing.ErrorCode, bool) {
	return billing.ErrorCodeFrom(err)
}

// IsCode reports whether err carries the exact OpenRails wire error code.
func IsCode(err error, code billing.ErrorCode) bool {
	got, ok := billing.ErrorCodeFrom(err)
	return ok && got == code
}
