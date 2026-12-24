package destructive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/open-rails/openrails/internal/jobargs"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// Admissions owns the durable admission boundary. The root pool is retained
// independently of domain transaction rebindings; no provider call runs here.
type Admissions struct {
	db         *db.DB
	clock      clockwork.Clock
	operations ProviderOperations
	// policy is DefaultLimits unless a test set others (SetLimits).
	policy atomic.Pointer[Limits]
}

// NewAdmissions admits under DefaultLimits, counting ops' provider operations.
func NewAdmissions(database *db.DB, clock clockwork.Clock, ops ProviderOperations) *Admissions {
	return &Admissions{db: database, clock: timeutil.FirstClock(clock), operations: ops}
}

func (a *Admissions) limitsNow() Limits {
	if l := a.policy.Load(); l != nil {
		return *l
	}
	return DefaultLimits
}
func (a *Admissions) transaction(ctx context.Context, merchantID uuid.UUID, f func(context.Context, *gen.Queries, pgx.Tx) error) error {
	if a == nil || a.db == nil {
		return errors.New("destructive admission must be configured")
	}
	return a.db.DataPool().CommittedMerchantTx(ctx, billing.MerchantID(merchantID), func(ctx context.Context, tx pgx.Tx) error {
		q := a.db.NewWithPgxTx(tx).Gen(ctx)
		if err := q.LockDestructiveAdmissions(ctx); err != nil {
			return err
		}
		return f(ctx, q, tx)
	})
}

// PaymentProtectionSource identifies autonomous payment protection actions.
const PaymentProtectionSource = "dispute_response"

// RetentionSource identifies autonomous vault card retention erasures.
const RetentionSource = "retention"

// Admit reserves the entire validated command. A trip is committed before
// HeldError escapes. A proven no-effect retry creates a fresh immutable attempt.
func (a *Admissions) Admit(ctx context.Context, c Command) (Action, error) {
	actions, err := a.AdmitBatch(ctx, []Command{c})
	if err != nil {
		return Action{}, err
	}
	return actions[0], nil
}

// AdmitAutonomous admits explicitly named internal maintenance. An HTTP or
// host principal cannot relabel itself as automation to borrow this budget.
func (a *Admissions) AdmitAutonomous(ctx context.Context, c Command, source string) (Action, error) {
	if _, ok := billingauth.StaffFromContext(ctx); ok {
		return Action{}, errors.New("staff command cannot become autonomous")
	}
	if _, ok := billingauth.IdentityFromContext(ctx); ok {
		return Action{}, errors.New("verified command cannot become autonomous")
	}
	switch source {
	case "startup_configuration", "operator_catalog", "reconciliation", PaymentProtectionSource, RetentionSource:
	default:
		return Action{}, errors.New("unknown autonomous destructive source")
	}
	c.Actor = Actor{Issuer: "openrails:automation", ID: source}
	c.origin = "automation"
	return a.Admit(ctx, c)
}

// AdmitBatch atomically reserves all fresh commands of one admitted principal
// and merchant. Existing replays cost zero; no fresh receipt survives a trip.
func (a *Admissions) AdmitBatch(ctx context.Context, commands []Command) ([]Action, error) {
	if err := validBatch(commands); err != nil {
		return nil, err
	}
	first := commands[0]
	var out []Action
	var held *HeldError
	err := a.transaction(ctx, first.MerchantID, func(ctx context.Context, q *gen.Queries, tx pgx.Tx) error {
		var err error
		out, held, err = a.admitTx(ctx, q, commands)
		return err
	})
	if err != nil {
		return nil, err
	}
	if held != nil {
		return nil, held
	}
	return out, nil
}
func validBatch(commands []Command) error {
	if len(commands) < 1 || len(commands) > 1000 {
		return errors.New("admit 1 to 1000 destructive commands")
	}
	first := commands[0]
	keysSeen := map[string]bool{}
	for _, c := range commands {
		if err := c.validate(); err != nil {
			return err
		}
		if c.Kind == EraseContact {
			return errors.New("an erasure is admitted by AdmitErasure")
		}
		if c.MerchantID != first.MerchantID || c.Actor.Issuer != first.Actor.Issuer || c.Actor.ID != first.Actor.ID || c.origin != first.origin {
			return errors.New("destructive batch must share merchant and actor")
		}
		if keysSeen[c.Key] {
			return errors.New("duplicate destructive command key")
		}
		keysSeen[c.Key] = true
	}
	return nil
}

// admitTx reserves a validated batch in tx: replays cost nothing; a trip
// creates no fresh receipt.
func (a *Admissions) admitTx(ctx context.Context, q *gen.Queries, commands []Command) ([]Action, *HeldError, error) {
	out := make([]Action, len(commands))
	var fresh []int
	var fresh_count int64
	for i, c := range commands {
		old, err := q.GetDestructiveActionByKey(ctx, gen.GetDestructiveActionByKeyParams{MerchantID: c.MerchantID, ActionKey: c.Key})
		if err == nil {
			if old.RequestDigest != c.Digest || old.Kind != string(c.Kind) || old.Target != c.Target || old.Units != c.Units || old.ActorIssuer != c.Actor.Issuer || old.ActorID != c.Actor.ID || old.ActorKey != c.actorKey() || (old.Origin == "automation") != (c.origin == "automation") {
				return nil, nil, ErrConflict
			}
			if old.State != string(StateNoEffect) {
				out[i] = actionOf(old)
				out[i].Replayed = true
				continue
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
		fresh = append(fresh, i)
		fresh_count++
	}
	if len(fresh) == 0 {
		return out, nil, nil
	}
	held, err := a.admitUnits(ctx, q, commands[fresh[0]], fresh_count)
	if err != nil || held != nil {
		return nil, held, err
	}
	now := a.clock.Now()
	for _, i := range fresh {
		c := commands[i]
		id, err := uuid.NewV7()
		if err != nil {
			return nil, nil, err
		}
		row, err := q.CreateDestructiveAction(ctx, gen.CreateDestructiveActionParams{MerchantID: c.MerchantID, ID: id, Kind: string(c.Kind), Target: c.Target, ActionKey: c.Key, RequestDigest: c.Digest, Origin: c.originName(), ActorIssuer: c.Actor.Issuer, ActorID: c.Actor.ID, ActorKey: c.actorKey(), Credential: optional(c.Actor.Credential), Units: c.Units, AdmittedAt: now})
		if err != nil {
			return nil, nil, err
		}
		out[i] = actionOf(row)
	}
	return out, nil, nil
}

// admitUnits counts n commands against the breaker, under the lock the
// caller's transaction holds: each command is one action, whatever its
// targets (Command.Units, the audit of what it touches).
func (a *Admissions) admitUnits(ctx context.Context, q *gen.Queries, c Command, n int64) (*HeldError, error) {
	return a.spend(ctx, q, commandSpend(c, n), false)
}

func commandSpend(c Command, units int64) Spend {
	return Spend{MerchantID: c.MerchantID, Class: Actions, Units: units, Actor: c.Actor, Kind: string(c.Kind), Target: c.Target}
}

// Start is the first-effect fence. Once a local or provider effect started,
// recovery and required consequences keep that admission through later holds.
func (a *Admissions) Start(ctx context.Context, mid, id uuid.UUID) (Action, error) {
	return a.start(ctx, mid, id, false)
}

// StartPending is only for a canonical provider result proving that the
// previous attempt sent nothing. It rechecks holds even on a started receipt;
// a possibly submitted operation uses Start and its verification path instead.
func (a *Admissions) StartPending(ctx context.Context, mid, id uuid.UUID) (Action, error) {
	return a.start(ctx, mid, id, true)
}
func (a *Admissions) start(ctx context.Context, mid, id uuid.UUID, provenUnsent bool) (Action, error) {
	var out Action
	var held *HeldError
	err := a.transaction(ctx, mid, func(ctx context.Context, q *gen.Queries, _ pgx.Tx) error {
		row, err := q.LockDestructiveAction(ctx, gen.LockDestructiveActionParams{MerchantID: mid, ID: id})
		if err != nil {
			return err
		}
		if row.State == string(StateNoEffect) {
			return ErrActionFinal
		}
		if row.State != string(StateReserved) && !provenUnsent {
			out = actionOf(row)
			out.Replayed = true
			return nil
		}
		if Kind(row.Kind) != EraseContact {
			if held, err = a.spend(ctx, q, commandSpend(commandOf(row), 1), true); err != nil || held != nil {
				return err
			}
		} else if held, err = erasureHold(ctx, q, mid); err != nil || held != nil {
			return err
		}
		if row.State != string(StateReserved) {
			out = actionOf(row)
			out.Replayed = true
			return nil
		}
		// A reservation past ReservationLife no longer holds budget: it is
		// admitted against the budget again before it starts.
		if row.AdmittedAt.Before(a.clock.Now().Add(-ReservationLife)) && Kind(row.Kind) != EraseContact {
			if held, err = a.admitUnits(ctx, q, commandOf(row), 1); err != nil || held != nil {
				return err
			}
		}
		row, err = q.StartDestructiveAction(ctx, gen.StartDestructiveActionParams{MerchantID: mid, ID: id, Now: a.clock.Now()})
		if err == nil {
			out = actionOf(row)
		}
		return err
	})
	if err != nil {
		return Action{}, err
	}
	if held != nil {
		return Action{}, held
	}
	return out, nil
}

// commandOf is the command an admitted row records.
func commandOf(row gen.BillingDestructiveAction) Command {
	c := Command{MerchantID: row.MerchantID, Kind: Kind(row.Kind), Target: row.Target, Key: row.ActionKey, Digest: row.RequestDigest, Units: row.Units,
		Actor: Actor{Issuer: row.ActorIssuer, ID: row.ActorID, Credential: text(row.Credential)}}
	if row.Origin == "automation" {
		c.origin = "automation"
	}
	return c
}

// Finish records only a proven outcome; a generic network error is Uncertain.
func (a *Admissions) Finish(ctx context.Context, mid, id uuid.UUID, outcome Outcome, result string) error {
	return a.transaction(ctx, mid, func(ctx context.Context, _ *gen.Queries, tx pgx.Tx) error {
		return a.FinishTx(ctx, tx, mid, id, outcome, result)
	})
}

// FinishTx couples a local effect and its outcome to the caller's transaction.
// Provider writers call it after updating the intent and enqueueing consequences.
func (a *Admissions) FinishTx(ctx context.Context, tx pgx.Tx, mid, id uuid.UUID, outcome Outcome, result string) error {
	if a == nil || tx == nil || mid == uuid.Nil || id == uuid.Nil {
		return errors.New("destructive outcome has no admission")
	}
	if len(result) > 2048 {
		return errors.New("destructive result reference too long")
	}
	switch outcome {
	case OutcomeSucceeded, OutcomeNoEffect, OutcomeUncertain:
	default:
		return errors.New("invalid destructive outcome")
	}
	q := gen.New(tx)
	row, err := q.LockDestructiveAction(ctx, gen.LockDestructiveActionParams{MerchantID: mid, ID: id})
	if err != nil {
		return err
	}
	if row.State == string(StateSucceeded) || row.State == string(StateNoEffect) || row.State == string(StateUnresolved) {
		if row.State == string(outcome) || row.State == string(StateSucceeded) && outcome == OutcomeNoEffect {
			return nil
		}
		return ErrActionFinal
	}
	provider, err := q.DestructiveActionProviderState(ctx, gen.DestructiveActionProviderStateParams{MerchantID: mid, ID: id})
	if err != nil {
		return err
	}
	if outcome == OutcomeNoEffect && (provider.Pending || provider.Succeeded) {
		return errors.New("provider effects cannot be declared absent")
	}
	if outcome == OutcomeSucceeded && row.State == string(StateReserved) {
		return errors.New("destructive action has not started")
	}
	now := a.clock.Now()
	state := string(outcome)
	started := row.StartedAt
	var finished *time.Time
	if outcome == OutcomeSucceeded && provider.Pending {
		state = string(StateStarted)
	} else if outcome != OutcomeUncertain {
		finished = &now
	}
	if outcome == OutcomeUncertain && started == nil {
		started = &now
	}
	_, err = q.FinishDestructiveAction(ctx, gen.FinishDestructiveActionParams{MerchantID: mid, ID: id, State: state, StartedAt: started, FinishedAt: finished, Result: optional(result)})
	return err
}

func (a *Admissions) GetAction(ctx context.Context, mid, id uuid.UUID) (Action, error) {
	var out Action
	if a == nil || a.db == nil {
		return out, errors.New("destructive admissions unavailable")
	}
	err := a.db.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
		row, err := a.db.Gen(ctx).GetDestructiveAction(ctx, gen.GetDestructiveActionParams{MerchantID: mid, ID: id})
		if err == nil {
			out = actionOf(row)
		}
		return err
	})
	return out, err
}

// GetActionByKey reads the merchant's admission of key.
func (a *Admissions) GetActionByKey(ctx context.Context, mid uuid.UUID, key string) (Action, error) {
	var out Action
	if a == nil || a.db == nil {
		return out, errors.New("destructive admissions unavailable")
	}
	err := a.db.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
		row, err := a.db.Gen(ctx).GetDestructiveActionByKey(ctx, gen.GetDestructiveActionByKeyParams{MerchantID: mid, ActionKey: key})
		if err == nil {
			out = actionOf(row)
		}
		return err
	})
	return out, err
}

func ceil(n, d int64) int64 { return n/d + min(n%d, 1) }
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
func text(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
func actionOf(r gen.BillingDestructiveAction) Action {
	return Action{Origin: r.Origin, ID: r.ID, MerchantID: r.MerchantID, Kind: Kind(r.Kind), Target: r.Target, Key: r.ActionKey, Digest: r.RequestDigest, Units: r.Units, Actor: Actor{Issuer: r.ActorIssuer, ID: r.ActorID, Credential: text(r.Credential)}, State: State(r.State), AdmittedAt: r.AdmittedAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, Result: text(r.Result), ImportRecords: r.ImportRecordIds}
}

// HoldOpenedBy reports whether actor is the person whose action opened f.
func HoldOpenedBy(f gen.BillingIncident, actor Actor) bool {
	var trigger struct {
		Trigger Actor `json:"trigger"`
	}
	_ = json.Unmarshal(f.Evidence, &trigger)
	t := trigger.Trigger
	return t.ID == actor.ID && (t.Issuer == actor.Issuer || t.Issuer == UnqualifiedActorIssuer)
}

// Reset is actor's resolution of an open breaker trip or erasure hold f,
// with why, recorded as theirs (issuer|id), called only after the boundary
// proves their authority over it: the merchant's configuration manager for
// its trip, one who also manages its customers for its erasure hold, root
// for any; mid is the merchant the request acts on. It refuses the person
// whose action opened it. A reset restarts a breaker scope's windows, or the
// erasure budget, and what the hold held runs: its operations, and its
// waiting erasures.
func (a *Admissions) Reset(ctx context.Context, mid uuid.UUID, f gen.BillingIncident, actor Actor, reason string) (gen.BillingIncident, error) {
	if err := actor.validate(); err != nil {
		return gen.BillingIncident{}, err
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 2000 {
		return gen.BillingIncident{}, errors.New("a reset's reason is required (at most 2000 bytes)")
	}
	if f.Type != incidents.HoldBreaker && f.Type != incidents.HoldErasures {
		return gen.BillingIncident{}, fmt.Errorf("incident %s is no breaker trip or erasure hold", f.ID)
	}
	if HoldOpenedBy(f, actor) {
		return gen.BillingIncident{}, ErrSelfClear
	}
	scope := uuid.Nil
	if f.MerchantID != nil {
		scope = *f.MerchantID
	}
	var out gen.BillingIncident
	reset := func(ctx context.Context, q *gen.Queries, tx pgx.Tx) error {
		if f.Type == incidents.HoldErasures {
			// The erasure budget admits under its merchant's lock.
			if err := q.LockErasureAdmissions(ctx, scope); err != nil {
				return err
			}
		}
		var err error
		out, err = incidents.CloseAt(ctx, q, scope, f.ID, incidents.StateResolved, actor.Issuer+"|"+actor.ID, reason, a.clock.Now())
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrHoldEnded
		}
		if err != nil {
			return err
		}
		if err := jobargs.WakeDisputeResponses(ctx, q); err != nil {
			return err
		}
		if f.Type == incidents.HoldErasures {
			return QueueDrain(ctx, a.db, tx, scope)
		}
		return nil
	}
	var err error
	if mid == uuid.Nil && scope == uuid.Nil {
		err = a.db.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := a.db.NewWithPgxTx(tx).Gen(ctx)
			if err := q.LockDestructiveAdmissions(ctx); err != nil {
				return err
			}
			return reset(ctx, q, tx)
		})
	} else {
		err = a.transaction(ctx, mid, reset)
	}
	return out, err
}

// ConfigurationDeleteGeneration returns the sequence of the last successful
// document deletion, or zero for the initial generation.
func (a *Admissions) ConfigurationDeleteGeneration(ctx context.Context, mid billing.MerchantID, target string) (int64, error) {
	var generation int64
	err := a.db.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		var err error
		generation, err = a.db.Gen(ctx).ConfigurationDeleteGeneration(ctx, gen.ConfigurationDeleteGenerationParams{
			MerchantID: mid.UUID(),
			Target:     target,
		})
		return err
	})
	return generation, err
}

// FindPending returns an earlier unresolved external command for a retry whose
// latest document revision may already include a successful-but-unacknowledged
// write. The caller must read back its exact safe terms before another write.
func (a *Admissions) FindPending(ctx context.Context, mid uuid.UUID, target string, actor Actor, digest string) (Action, bool, error) {
	if err := actor.validate(); err != nil {
		return Action{}, false, err
	}
	if a == nil || a.db == nil {
		return Action{}, false, errors.New("destructive admissions unavailable")
	}
	var out Action
	found := false
	err := a.db.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
		row, err := a.db.Gen(ctx).FindPendingDestructiveAction(ctx, gen.FindPendingDestructiveActionParams{MerchantID: mid, Target: target, ActorIssuer: actor.Issuer, ActorID: actor.ID, RequestDigest: digest})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = actionOf(row)
		out.Replayed = true
		found = true
		return nil
	})
	return out, found, err
}

// RememberConfigurationAttempt persists the candidate before sending it to Vault.
func (a *Admissions) RememberConfigurationAttempt(ctx context.Context, action Action, result string) error {
	return a.db.DataPool().CommittedMerchantTx(ctx, billing.MerchantID(action.MerchantID), func(ctx context.Context, tx pgx.Tx) error {
		n, err := gen.New(tx).RememberConfigurationAttempt(ctx, gen.RememberConfigurationAttemptParams{
			MerchantID: action.MerchantID, ID: action.ID, Result: optional(result),
		})
		if err == nil && n == 0 {
			return ErrActionFinal
		}
		return err
	})
}

// HasConfigurationAttempts reports whether an edit needs source reconciliation before admission.
func (a *Admissions) HasConfigurationAttempts(ctx context.Context, mid uuid.UUID, target string) (bool, error) {
	var found bool
	err := a.db.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
		rows, err := a.db.Gen(ctx).ListConfigurationAttempts(ctx, gen.ListConfigurationAttemptsParams{MerchantID: mid, Target: &target})
		found = len(rows) != 0
		return err
	})
	return found, err
}
