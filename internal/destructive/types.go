package destructive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/requestauth"
)

// Kind identifies the admitted command, not its provider's internal effects.
type Kind string

const (
	Refund              Kind = "refund"
	CancelSubscription  Kind = "cancel_subscription"
	DeletePaymentMethod Kind = "delete_payment_method"
	// BlockPaymentMethod keeps a charged-back or fraud-reported card from
	// being charged again; the card stays.
	BlockPaymentMethod Kind = "block_payment_method"
	RevokeAccess       Kind = "revoke_access"
	// WaiveInvoice keeps the kind actions recorded before invoices were named.
	WaiveInvoice        Kind = "waive_order"
	MarkUncollectible   Kind = "mark_uncollectible"
	CatalogChange       Kind = "catalog_change"
	ConfigurationChange Kind = "configuration_change"
	// EraseContact is a directory's erasure of a customer's contact (SCIM
	// DELETE).
	EraseContact Kind = "erase_contact"
)

// Actor is verified command attribution. Credential is audit only; rotation
// never changes the issuer-qualified principal whose allowance is counted.
type Actor struct {
	Issuer     string
	ID         string
	Credential string
}

// UnqualifiedActorIssuer stands for the deployment's own issuer where a
// record names only the invoker (an approval's approved_by): a person with
// that ID under any issuer is the actor.
const UnqualifiedActorIssuer = "openrails:unqualified"

// ActorFromContext reads only an identity admitted by OpenRails' route gate:
// its invoker, so a person the in-process host names is the actor. The host's
// own work is the host actor. Autonomous work has a separate policy and never
// borrows a staff identity.
func ActorFromContext(ctx context.Context) (Actor, error) {
	var who billingauth.Identity
	if staff, ok := billingauth.StaffFromContext(ctx); ok {
		who = staff.Identity
	} else if identity, ok := billingauth.IdentityFromContext(ctx); ok {
		who = identity
	} else {
		return Actor{}, errors.New("destructive command has no admitted actor")
	}
	actor := Actor{Issuer: who.Invoker.Issuer, ID: who.Invoker.ID, Credential: billingauth.CredentialName(who)}
	if err := actor.validate(); err != nil {
		return Actor{}, err
	}
	if _, host := requestauth.HostPrincipalFromContext(ctx); actor.Issuer == billingauth.HostIssuer && !host {
		return Actor{}, errors.New("only the in-process host acts as the host")
	}
	return actor, nil
}
func (a Actor) validate() error {
	if strings.TrimSpace(a.Issuer) == "" || strings.TrimSpace(a.ID) == "" || len(a.Issuer) > 2048 || len(a.ID) > 2048 || len(a.Credential) > 4096 {
		return errors.New("destructive command has invalid actor")
	}
	return nil
}
func (a Actor) key() string { return Digest([]string{a.Issuer, a.ID}) }

// Digest hashes safe canonical request terms. Never pass secrets or retain the
// raw request: only this digest is written to the action audit.
func Digest(terms any) string {
	body, err := json.Marshal(terms)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Command is a validated logical action. Key binds its existing idempotency
// key or target lifecycle revision; a re-cancel after resume uses a new key.
type Command struct {
	origin     string
	MerchantID uuid.UUID
	Kind       Kind
	Target     string
	Key        string
	Digest     string
	Units      int64
	Actor      Actor
}

// originName is the audit origin: named automation, the in-process host's own
// work, or a staff or application actor (including a person the host names).
func (c Command) originName() string {
	switch {
	case c.origin != "":
		return c.origin
	case c.Actor.Issuer == billingauth.HostIssuer:
		return "host"
	}
	return "staff"
}

// actorKey is whose allowance the action spends.
func (c Command) actorKey() string { return c.Actor.key() }

func (c Command) validate() error {
	if c.MerchantID == uuid.Nil || c.Units < 1 || c.Units > 1000000000 || strings.TrimSpace(c.Key) == "" || len(c.Key) > 2048 || strings.TrimSpace(c.Target) == "" || len(c.Target) > 2048 {
		return errors.New("invalid destructive command")
	}
	b, err := hex.DecodeString(c.Digest)
	if err != nil || len(b) != 32 || c.Digest != strings.ToLower(c.Digest) {
		return errors.New("destructive command requires a SHA256 digest")
	}
	switch c.Kind {
	case Refund, CancelSubscription, DeletePaymentMethod, BlockPaymentMethod, RevokeAccess, WaiveInvoice, MarkUncollectible, CatalogChange, ConfigurationChange, EraseContact:
	default:
		return fmt.Errorf("unknown destructive command kind %q", c.Kind)
	}
	return c.Actor.validate()
}

// ReservationLife is how long an admitted command may wait to start while it
// still holds budget: one a crash or an abandoned batch left reserved stops
// counting after it. A started one counts until it finishes.
const ReservationLife = 15 * time.Minute

type State string

const (
	StateReserved  State = "reserved"
	StateStarted   State = "started"
	StateSucceeded State = "succeeded"
	StateNoEffect  State = "no_effect"
	StateUncertain State = "uncertain"
)

type Outcome string

const (
	OutcomeSucceeded Outcome = "succeeded"
	OutcomeNoEffect  Outcome = "no_effect"
	OutcomeUncertain Outcome = "uncertain"
)

// Action is the durable admission, reused by its provider and local effects.
type Action struct {
	Origin     string
	ID         uuid.UUID
	MerchantID uuid.UUID
	Kind       Kind
	Target     string
	Key        string
	Digest     string
	Units      int64
	Actor      Actor
	State      State
	AdmittedAt time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
	Result     string
	Replayed   bool
}

type Scope string

const (
	ScopeMerchant   Scope = "merchant"
	ScopeDeployment Scope = "deployment"
)

// Hold is a breaker trip or an erasure hold. MerchantID is the triggering
// merchant, not the authority boundary of a deployment trip. ClearedBy is
// the person who reset it; a trip whose windows rolled back under quota ended
// with none. EndsAt is when an open trip's windows roll back (endsAt).
type Hold struct {
	ID           uuid.UUID
	MerchantID   uuid.UUID
	Scope        Scope
	ScopeKey     string
	TriggerActor Actor
	ActionKind   Kind
	Target       string
	Window       string
	Observed     int64
	Requested    int64
	Limit        int64
	OpenedAt     time.Time
	ClearedAt    *time.Time
	ClearedBy    *Actor
	ClearReason  string
	EndsAt       *time.Time
}

// HoldProjector MUST commit the finding, typed event and durable delivery job
// through tx. Returning an error aborts the incident; no external I/O here.
// ClearedAt is nil when opening, set when clearing an episode.
type HoldProjector func(context.Context, pgx.Tx, Hold) error

var (
	ErrHeld        = errors.New("too many destructive actions; try again later")
	ErrHoldEnded   = errors.New("the breaker trip already ended")
	ErrConflict    = errors.New("destructive action key already names another command")
	ErrActionFinal = errors.New("destructive action is final")
	ErrSelfClear   = errors.New("the triggering actor cannot clear a destructive hold")
)

// HeldRetryAfter is the Retry-After of a refused action's 429: when to look
// again, as a trip ends once its windows roll back under quota or a person
// resets it.
const HeldRetryAfter = time.Hour

// HeldError refuses a destructive action while its scope is tripped. It is
// returned only once the trip is durably committed (or by AdmitTx to a caller
// that commits it). HTTP maps it to 429 with HeldRetryAfter.
type HeldError struct{ Hold Hold }

func (e *HeldError) Error() string        { return ErrHeld.Error() }
func (e *HeldError) Is(target error) bool { return target == ErrHeld }
