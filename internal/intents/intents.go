package intents

import (
	"context"
	"encoding/json"
	"time"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/psphold"
)

// Intent statuses (billing.provider_intents.status).
const (
	StatusPending            = "pending"
	StatusInFlight           = "in_flight"
	StatusSucceeded          = "succeeded"
	StatusUnknownNeedsVerify = "unknown_needs_verify"
	StatusFailedRetryable    = "failed_retryable"
	StatusFailedTerminal     = "failed_terminal"
	StatusSuperseded         = "superseded"
	StatusExpired            = "expired"
)

// Origin identifies who wanted the mutation; it gates execution under the
// merchant's write posture: user/admin-origin intents are reactive
// completions and execute under limited, system-origin intents require full,
// and NOTHING executes under readonly.
type Origin string

const (
	OriginUser   Origin = "user"
	OriginAdmin  Origin = "admin"
	OriginSystem Origin = "system"
	// OriginProvider is a verified incoming provider fact and its required consequence.
	OriginProvider Origin = "provider"
)

// OutcomeClass classifies one execution (or verification) attempt.
type OutcomeClass int

const (
	// OutcomeSucceeded: the mutation is effectively done.
	OutcomeSucceeded OutcomeClass = iota
	// OutcomeRetryable: the attempt failed CLEANLY (the mutation definitely
	// did not happen), or the provider enforces this operation's idempotency
	// key; retry after the type's backoff. Empty search alone is neither.
	OutcomeRetryable
	// OutcomeAmbiguous: the attempt MAY have happened (transport error after
	// the write was sent, local finalize failure...). Never blind-retried —
	// the verifier resolves via provider reads.
	OutcomeAmbiguous
	// OutcomeTerminal: the handler classified the failure as unretryable.
	OutcomeTerminal
	// OutcomeParked: the attempt was deliberately NOT made (kill switch,
	// provider client unconfigured, read-only client). The intent stays
	// pending with the reason recorded and is re-checked periodically.
	OutcomeParked
)

func (c OutcomeClass) String() string {
	switch c {
	case OutcomeSucceeded:
		return "succeeded"
	case OutcomeRetryable:
		return "retryable"
	case OutcomeAmbiguous:
		return "ambiguous"
	case OutcomeTerminal:
		return "terminal"
	case OutcomeParked:
		return "parked"
	default:
		return "unknown"
	}
}

// Outcome is the classified result of one execution/verification attempt.
type Outcome struct {
	Class    OutcomeClass
	Reason   string
	Evidence map[string]any
	// Until is when a deferred intent is due; zero for a park.
	Until time.Time
	// Hold is what holds a parked intent: it waits on its incident, with no
	// next attempt of its own, until the incident closes. The zero Hold is a
	// park time fixes: tried again after ParkRetryInterval.
	Hold holds.Hold
	// pspHeld is the held PSP a PSP credentials hold came from.
	pspHeld *psphold.Held
}

func Succeeded(evidence map[string]any) Outcome {
	return Outcome{Class: OutcomeSucceeded, Evidence: evidence}
}
func Retryable(reason string) Outcome { return Outcome{Class: OutcomeRetryable, Reason: reason} }

func Ambiguous(reason string) Outcome { return Outcome{Class: OutcomeAmbiguous, Reason: reason} }

// AmbiguousWithEvidence retains an exact provider receipt while local effects
// remain incomplete. The verifier can resume it without depending on search lag.
func AmbiguousWithEvidence(reason string, evidence map[string]any) Outcome {
	return Outcome{Class: OutcomeAmbiguous, Reason: reason, Evidence: evidence}
}

func Terminal(reason string) Outcome { return Outcome{Class: OutcomeTerminal, Reason: reason} }

// TerminalWithEvidence is Terminal plus structured forensics persisted as
// result_evidence (e.g. a gateway decline's response code, which the dunning
// worker classifies hard/soft off the ledger).
func TerminalWithEvidence(reason string, evidence map[string]any) Outcome {
	return Outcome{Class: OutcomeTerminal, Reason: reason, Evidence: evidence}
}
func Parked(reason string) Outcome { return Outcome{Class: OutcomeParked, Reason: reason} }

// Blocked is an attempt not made because h holds it: it waits on h's
// incident, polling nothing, until the incident closes.
func Blocked(h holds.Hold) Outcome {
	return Outcome{Class: OutcomeParked, Reason: h.Reason, Hold: h}
}

// ParkedOn is the park of an attempt err stopped before any effect: a PSP
// held for its credentials (psphold) blocks on them; anything else is tried
// again soon.
func ParkedOn(reason string, err error) Outcome {
	if h, ok := psphold.As(err); ok {
		out := Blocked(holds.PSPCredentials(h.MerchantID, h.PSPID, reason))
		out.pspHeld = h
		return out
	}
	return Parked(reason)
}

// Deferred is an attempt not made yet because it is not due: the intent stays
// pending until until, and the wait is neither an attempt nor a failure.
func Deferred(reason string, until time.Time) Outcome {
	return Outcome{Class: OutcomeParked, Reason: reason, Until: until}
}

// Relevance is the result of a type's relevance check: is this intent still
// applicable, or has the world moved on (e.g. the subscription whose delete
// was deferred has been resumed)?
type Relevance struct {
	Applicable bool
	// Reason explains why the intent is superseded when Applicable is false,
	// or why it waits.
	Reason string
	// Until, when set, is when an applicable intent may be attempted: it waits
	// without an attempt or an operation entry.
	Until time.Time
}

func StillRelevant() Relevance             { return Relevance{Applicable: true} }
func SupersededBy(reason string) Relevance { return Relevance{Applicable: false, Reason: reason} }

// WaitUntil keeps an applicable intent unattempted until until.
func WaitUntil(reason string, until time.Time) Relevance {
	return Relevance{Applicable: true, Reason: reason, Until: until}
}

// Handler implements one intent type's semantics. Implementations must be
// safe for concurrent use.
type Handler interface {
	// Type is the registry key (billing.provider_intents.intent_type).
	Type() string
	// CheckRelevance reports whether the intent is still applicable. A
	// returned error keeps the intent pending (re-checked on the next run);
	// Applicable=false marks it superseded.
	CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error)
	// Execute performs the provider mutation, honoring per-type
	// effectively-once semantics (deletes verify-then-execute, money movers
	// never blind-retry, ...). Kill switches are checked here, at execution
	// time, and reported as OutcomeParked.
	Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome
	// Verify resolves an unknown_needs_verify intent using provider READS
	// only. OutcomeRetryable means "verified NOT executed" (the executor may
	// retry); OutcomeAmbiguous means still inconclusive.
	Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome
	// Backoff returns the delay before the next attempt after the given
	// number of attempts (>= 1).
	Backoff(attempts int32) time.Duration
}

// Registry maps intent_type -> Handler.
type Registry struct {
	handlers map[string]Handler
}

func NewRegistry(handlers ...Handler) *Registry {
	r := &Registry{handlers: make(map[string]Handler, len(handlers))}
	for _, h := range handlers {
		r.Register(h)
	}
	return r
}

// Register adds a handler. Registering two handlers for one type panics.
func (r *Registry) Register(h Handler) {
	if h == nil {
		panic("intents: Register(nil handler)")
	}
	if _, dup := r.handlers[h.Type()]; dup {
		panic("intents: duplicate handler for intent type " + h.Type())
	}
	r.handlers[h.Type()] = h
}

// RegisterAlias maps an alternate (e.g. 1-release legacy) intent type directly
// to an existing handler so optional handler interfaces remain intact on Lookup.
func (r *Registry) RegisterAlias(intentType string, h Handler) {
	if h == nil {
		panic("intents: RegisterAlias(nil handler)")
	}
	if _, dup := r.handlers[intentType]; dup {
		panic("intents: duplicate handler for intent type " + intentType)
	}
	r.handlers[intentType] = h
}

// Lookup returns the handler for the type, or nil.
func (r *Registry) Lookup(intentType string) Handler {
	if r == nil {
		return nil
	}
	return r.handlers[intentType]
}

// Types returns the registered intent types (unordered).
func (r *Registry) Types() []string {
	out := make([]string, 0, len(r.handlers))
	for t := range r.handlers {
		out = append(out, t)
	}
	return out
}

// EvidenceString reads a captured operation receipt from durable intent state.
func EvidenceString(intent gen.BillingProviderIntent, key string) string {
	var evidence map[string]json.RawMessage
	if json.Unmarshal(intent.ResultEvidence, &evidence) != nil {
		return ""
	}
	var value string
	_ = json.Unmarshal(evidence[key], &value)
	return value
}

// hasSubmissionEvidence is shared by parking and recovery redispatch. A
// durable marker is evidence of possible provider acceptance, never permission
// to infer non-execution from an empty read or to issue another POST.
func hasSubmissionEvidence(in gen.BillingProviderIntent) (bool, error) {
	var evidence map[string]json.RawMessage
	if len(in.ResultEvidence) > 0 {
		if err := json.Unmarshal(in.ResultEvidence, &evidence); err != nil {
			return false, err
		}
	}
	key := "submitted_at"
	switch in.IntentType {
	case "initial_membership":
		key = "initial_submitted"
	case payments.TypeCardSale, payments.TypeNMISale:
		key = "sale_submitted"
	case TypeRefund:
		key = refundSentKey
	case TypeTierChange:
		if in.Rail == string(models.RailNMI) {
			// Tier changes fence their one-time proration inside the step. The
			// remaining schedule update must not strand its charge behind a gate.
			if raw := evidence["proration"]; len(raw) > 0 && string(raw) != "null" {
				var step map[string]json.RawMessage
				if err := json.Unmarshal(raw, &step); err != nil {
					return false, err
				}
				evidence = step
			}
		}
	}
	_, found := evidence[key]
	return found, nil
}
