package nmi

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/holds"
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

// nmiDenialMaxAttempts bounds refusals for card removals without a PSP.
const nmiDenialMaxAttempts = 3

func nmiAuthDenialOutcome(in gen.BillingAction, action string, err error) intents.Outcome {
	reason := fmt.Sprintf("%s refused credentials: %v", action, err)
	return intents.BeforeEffect(intents.Blocked(holds.PSPCredentialsRefused(in.MerchantID, *in.PspID, reason)))
}

func nmiOptionalPSPAuthDenialOutcome(in gen.BillingAction, reason string, boundedNoPSP bool) intents.Outcome {
	if in.PspID != nil && *in.PspID != uuid.Nil {
		return intents.Blocked(holds.PSPCredentialsRefused(in.MerchantID, *in.PspID, reason))
	}
	if boundedNoPSP && in.Attempts >= nmiDenialMaxAttempts {
		return intents.Terminal(reason)
	}
	return intents.Retryable(reason)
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

// armNMIIntentClient resolves and validates a writable NMI client for Execute.
// Returning a non-nil *intents.Outcome short-circuits Execute before any effect.
func armNMIIntentClient(ctx context.Context, r NMIClientResolver, intent gen.BillingAction) (*nmiint.NMIClient, *intents.Outcome) {
	client, ok, err := resolveIntentClient(ctx, r, intent)
	if err != nil {
		out := intents.BeforeEffect(intents.ParkedOn("nmi rail not armable (fail closed): "+err.Error(), err))
		return nil, &out
	}
	if !ok || client == nil {
		out := intents.ParkedBeforeEffect(fmt.Sprintf("nmi rail is not armed for provider %q", intent.Rail))
		return nil, &out
	}
	if client.ReadOnly {
		out := intents.ParkedBeforeEffect("nmi client is read-only (readonly write posture)")
		return nil, &out
	}
	return client, nil
}

// armNMIIntentClientForVerify resolves an NMI client for Verify readback.
func armNMIIntentClientForVerify(ctx context.Context, r NMIClientResolver, intent gen.BillingAction, suffix string) (*nmiint.NMIClient, *intents.Outcome) {
	client, ok, err := resolveIntentClient(ctx, r, intent)
	if err != nil || !ok || client == nil {
		if suffix == "" {
			suffix = "; cannot verify"
		}
		out := intents.Ambiguous(fmt.Sprintf("nmi rail not armed for provider %q%s", intent.Rail, suffix))
		return nil, &out
	}
	return client, nil
}

// classifyNMIReadError maps a pre-write NMI read failure to a structured Outcome.
func classifyNMIReadError(intent gen.BillingAction, op string, err error) intents.Outcome {
	if errors.Is(err, nmiint.ErrCredentialsRejected) {
		return nmiAuthDenialOutcome(intent, op, err)
	}
	if isPermanentNMIV5Refusal(err) {
		return intents.Terminal(op + " refused permanently: " + err.Error())
	}
	return intents.Retryable(op + " failed: " + err.Error())
}

// nmiWriteOutcomeConfig parameterizes ClassifyWriteOutcome across NMI intent adapters.
type nmiWriteOutcomeConfig struct {
	Policy         nmiWriteError
	Action         string
	DisarmedPrefix string
	// PlainParked uses intents.Parked rather than intents.ParkedBeforeEffect for ReadOnly.
	PlainParked bool
	// OnReadOnly overrides the default Parked outcome on nmiWriteReadOnly.
	OnReadOnly func(err error) intents.Outcome
	// OnDisarmed overrides the default UnprovenBeforeEffect outcome on nmiWriteDisarmed.
	OnDisarmed func(err error) intents.Outcome
	// OnCredentialsRejected overrides the default nmiAuthDenialOutcome.
	OnCredentialsRejected func(err error) intents.Outcome
	// OnNotDispatched overrides the default Retryable outcome on nmiWriteNotDispatched.
	OnNotDispatched func(err error) intents.Outcome
	// OnRefused overrides the default Terminal outcome on nmiWriteRefused / nmiWriteDirectPostRefused.
	OnRefused func(err error) intents.Outcome
	// OnNotFound overrides handling for nmiWriteNotFound.
	OnNotFound func(err error) intents.Outcome
	// OnTransportAmbiguous overrides handling for nmiWriteTransportAmbiguous.
	OnTransportAmbiguous func(err error) intents.Outcome
	// OnDefault overrides the default Ambiguous outcome for unclassified errors.
	OnDefault func(err error) intents.Outcome
}

// ClassifyWriteOutcome maps an NMI provider write error into an intents.Outcome
// using the shared precedence rules in classifyNMIWriteError.
func ClassifyWriteOutcome(intent gen.BillingAction, err error, cfg nmiWriteOutcomeConfig) intents.Outcome {
	switch classifyNMIWriteError(err, cfg.Policy) {
	case nmiWriteReadOnly:
		if cfg.OnReadOnly != nil {
			return cfg.OnReadOnly(err)
		}
		if cfg.PlainParked {
			return intents.Parked("nmi provider writes blocked (readonly write posture)")
		}
		return intents.ParkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
	case nmiWriteDisarmed:
		if cfg.OnDisarmed != nil {
			return cfg.OnDisarmed(err)
		}
		prefix := cfg.DisarmedPrefix
		if prefix == "" {
			prefix = cfg.Action + " held by posture gate: "
		}
		return intents.UnprovenBeforeEffect(intent, prefix+err.Error())
	case nmiWriteCredentialsRejected:
		if cfg.OnCredentialsRejected != nil {
			return cfg.OnCredentialsRejected(err)
		}
		return nmiAuthDenialOutcome(intent, cfg.Action, err)
	case nmiWriteNotDispatched:
		if cfg.OnNotDispatched != nil {
			return cfg.OnNotDispatched(err)
		}
		return intents.Retryable(cfg.Action + " not dispatched: " + err.Error())
	case nmiWriteNotFound:
		if cfg.OnNotFound != nil {
			return cfg.OnNotFound(err)
		}
		return intents.Ambiguous(cfg.Action + " outcome unknown: " + err.Error())
	case nmiWriteTransportAmbiguous:
		if cfg.OnTransportAmbiguous != nil {
			return cfg.OnTransportAmbiguous(err)
		}
		return intents.Ambiguous(cfg.Action + " outcome unknown: " + err.Error())
	case nmiWriteRefused, nmiWriteDirectPostRefused:
		if cfg.OnRefused != nil {
			return cfg.OnRefused(err)
		}
		return intents.Terminal(cfg.Action + " refused permanently by NMI: " + err.Error())
	default:
		if cfg.OnDefault != nil {
			return cfg.OnDefault(err)
		}
		return intents.Ambiguous(cfg.Action + " failed: " + err.Error())
	}
}
