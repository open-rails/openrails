package rails

import (
	"errors"
	"fmt"
	"time"
)

// ErrNoCatalog signals that a rail has no provider-side catalog to read.
var ErrNoCatalog = errors.New("the PSP's rail has no catalog to read")

// ProbeError is a credential probe that did not pass: the provider rejected
// the credentials (Rejected), or could not complete the check. Err says why;
// the caller maps the verdict to its own refusal.
type ProbeError struct {
	Rejected bool
	Err      error
}

func (e *ProbeError) Error() string { return e.Err.Error() }
func (e *ProbeError) Unwrap() error { return e.Err }

// CredentialsRejected is the provider refusing the credentials, or proving
// they belong to another account or environment, for err's reason.
func CredentialsRejected(err error) error { return &ProbeError{Rejected: true, Err: err} }

// ProbeUnavailable is the provider not reached, or answering nothing
// determinate, for err's reason.
func ProbeUnavailable(err error) error { return &ProbeError{Err: err} }

// ProbeLimitedError signals that the provider's rate limit or lockout forbids
// probing the credentials until RetryAfter has elapsed.
type ProbeLimitedError struct {
	RetryAfter time.Duration
}

func (e *ProbeLimitedError) Error() string {
	return fmt.Sprintf("provider probe rate-limited; retry in %s", e.RetryAfter.Round(time.Second))
}
