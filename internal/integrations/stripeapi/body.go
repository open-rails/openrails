package stripeapi

import (
	"errors"
	"fmt"
	"io"
)

// MaxResponseBytes is the default byte cap for a single-object Stripe API
// response body (8 MiB).
const MaxResponseBytes int64 = 8 << 20

// MaxListResponseBytes is the byte cap for paginated Stripe list responses
// (32 MiB), accommodating 100-item expanded invoice or subscription pages on
// metadata-heavy accounts while still bounding memory.
const MaxListResponseBytes int64 = 32 << 20

// ErrResponseTooLarge is returned when a Stripe response exceeds its byte cap.
var ErrResponseTooLarge = errors.New("stripe: response body exceeds size limit")

// ReadBody reads up to limit bytes from r (defaulting to MaxResponseBytes when
// limit <= 0) and fails with ErrResponseTooLarge if more bytes remain.
func ReadBody(r io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = MaxResponseBytes
	}
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%w (%d bytes)", ErrResponseTooLarge, limit)
	}
	return body, nil
}
