package nmi

import (
	"errors"
	"fmt"
	"net/http"

	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/providerposture"
)

type nmiWriteError uint16

const (
	nmiWriteReadOnly nmiWriteError = 1 << iota
	nmiWriteDisarmed
	nmiWriteCredentialsRejected
	nmiWriteNotDispatched
	nmiWriteDirectPostRefused
	nmiWriteNotFound
	nmiWriteTransportAmbiguous
	nmiWriteRefused

	nmiWriteOther             nmiWriteError = 0
	nmiDestructiveWriteErrors               = nmiWriteReadOnly | nmiWriteDisarmed | nmiWriteCredentialsRejected | nmiWriteNotDispatched
)

var nmiWriteErrorOrder = [...]struct {
	class nmiWriteError
	match func(error) bool
}{
	{nmiWriteReadOnly, func(err error) bool { return errors.Is(err, nmiint.ErrProviderReadOnly) }},
	{nmiWriteDisarmed, func(err error) bool { return errors.Is(err, providerposture.ErrDisarmed) }},
	{nmiWriteCredentialsRejected, func(err error) bool { return errors.Is(err, nmiint.ErrCredentialsRejected) }},
	{nmiWriteNotDispatched, func(err error) bool { return errors.Is(err, nmiint.ErrNotDispatched) }},
	{nmiWriteDirectPostRefused, func(err error) bool { return errors.Is(err, nmiint.ErrDirectPostRefused) }},
	{nmiWriteNotFound, func(err error) bool { return errors.Is(err, nmiint.ErrV5NotFound) }},
	{nmiWriteTransportAmbiguous, nmiint.IsTransportAmbiguous},
	{nmiWriteRefused, isPermanentNMIV5Refusal},
}

// Check only the errors the caller handles explicitly. Precedence matters:
// an error can match both ErrNotDispatched and a posture or credential refusal.
func classifyNMIWriteError(err error, policy nmiWriteError) nmiWriteError {
	for _, entry := range nmiWriteErrorOrder {
		if policy&entry.class != 0 && entry.match(err) {
			return entry.class
		}
	}
	return nmiWriteOther
}

// nmiDenialMaxAttempts bounds retries of explicit NMI auth refusals before an
// intent fails terminally instead of retrying unboundedly.
const nmiDenialMaxAttempts = 3

func nmiAuthDenialOutcome(attempts int32, action string, err error) intents.Outcome {
	if attempts >= nmiDenialMaxAttempts {
		return intents.Terminal(fmt.Sprintf("%s refused credentials after bounded retries: %v", action, err))
	}
	return intents.Retryable(fmt.Sprintf("%s refused credentials: %v", action, err))
}

func isPermanentNMIV5Refusal(err error) bool {
	var v5Err *nmiint.V5Error
	if !errors.As(err, &v5Err) {
		return false
	}
	if v5Err.Status < 400 || v5Err.Status >= 500 {
		return false
	}
	switch v5Err.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return !errors.Is(err, nmiint.ErrCredentialsRejected)
}
