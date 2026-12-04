package rails

import (
	"errors"
	"fmt"
	"time"
)

// ErrCredentialsRejected signals that the payment provider refused the PSP's
// credentials or reported that they do not belong to the declared account or
// environment.
var ErrCredentialsRejected = errors.New("the provider rejected the credentials")

// ErrProbeUnavailable signals that the provider could not be reached or
// returned an indeterminate answer during a credential probe.
var ErrProbeUnavailable = errors.New("the provider could not complete the credential check")

// ErrNoCatalog signals that a rail has no provider-side catalog to read.
var ErrNoCatalog = errors.New("the PSP's rail has no catalog to read")

// ProbeLimitedError signals that the provider's rate limit or lockout forbids
// probing the credentials until RetryAfter has elapsed.
type ProbeLimitedError struct {
	RetryAfter time.Duration
}

func (e *ProbeLimitedError) Error() string {
	return fmt.Sprintf("provider probe rate-limited; retry in %s", e.RetryAfter.Round(time.Second))
}
