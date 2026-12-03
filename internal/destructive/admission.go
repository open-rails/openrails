package destructive

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/disputejob"
	"github.com/open-rails/openrails/internal/merchant"
)

// Admissions owns the durable admission boundary. The root pool is retained
// independently of domain transaction rebindings; no provider call runs here.
type Admissions struct {
	db         *db.DB
	clock      clockwork.Clock
	project    HoldProjector
	operations ProviderOperations
	// policy is DefaultLimits unless a test set others (SetLimits).
	policy atomic.Pointer[Limits]
}

// NewAdmissions admits under DefaultLimits, counting ops' provider operations.
func NewAdmissions(database *db.DB, clock clockwork.Clock, project HoldProjector, ops ProviderOperations) *Admissions {
	if clock == nil {
		clock = clockwork.NewRealClock()
	}
	return &Admissions{db: database, clock: clock, project: project, operations: ops}
}

func (a *Admissions) limitsNow() Limits {
	if l := a.policy.Load(); l != nil {
		return *l
	}
	return DefaultLimits
}
func (a *Admissions) transaction(ctx context.Context, merchantID uuid.UUID, f func(context.Context, *gen.Queries, pgx.Tx) error) error {
	if a == nil || a.db == nil || a.project == nil {
		return errors.New("destructive admission and incident projector must be configured")
	}
	return a.db.DataPool().CommittedMerchantTx(ctx, billing.MerchantID(merchantID), func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := q.LockDestructiveAdmissions(ctx); err != nil {
			return err
		}
		return f(ctx, q, tx)
	})
}

// PaymentProtectionSource identifies autonomous payment protection actions.
const PaymentProtectionSource = "dispute_response"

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
	case "startup_configuration", "operator_catalog", "reconciliation", PaymentProtectionSource:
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
		out, held, err = a.admitTx(ctx, q, tx, commands)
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
func (a *Admissions) admitTx(ctx context.Context, q *gen.Queries, tx pgx.Tx, commands []Command) ([]Action, *HeldError, error) {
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
	held, err := a.admitUnits(ctx, q, tx, commands[fresh[0]], fresh_count)
	if err != nil || held != nil {
		return nil, held, err
	}
	now := a.clock.Now().UTC()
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
func (a *Admissions) admitUnits(ctx context.Context, q *gen.Queries, tx pgx.Tx, c Command, n int64) (*HeldError, error) {
	return a.spend(ctx, q, tx, commandSpend(c, n), false)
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
	err := a.transaction(ctx, mid, func(ctx context.Context, q *gen.Queries, tx pgx.Tx) error {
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
			if held, err = a.spend(ctx, q, tx, commandSpend(commandOf(row), 1), true); err != nil || held != nil {
				return err
			}
		} else if h, err := q.FindOpenDestructiveHold(ctx, []string{erasureKey(mid)}); err == nil {
			held = &HeldError{Hold: holdOf(h)}
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if row.State != string(StateReserved) {
			out = actionOf(row)
			out.Replayed = true
			return nil
		}
		// A reservation past ReservationLife no longer holds budget: it is
		// admitted against the budget again before it starts.
		if row.AdmittedAt.Before(a.clock.Now().UTC().Add(-ReservationLife)) && Kind(row.Kind) != EraseContact {
			if held, err = a.admitUnits(ctx, q, tx, commandOf(row), 1); err != nil || held != nil {
				return err
			}
		}
		row, err = q.StartDestructiveAction(ctx, gen.StartDestructiveActionParams{MerchantID: mid, ID: id, Now: a.clock.Now().UTC()})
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
	if row.State == string(StateSucceeded) || row.State == string(StateNoEffect) {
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
	now := a.clock.Now().UTC()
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
	return Action{Origin: r.Origin, ID: r.ID, MerchantID: r.MerchantID, Kind: Kind(r.Kind), Target: r.Target, Key: r.ActionKey, Digest: r.RequestDigest, Units: r.Units, Actor: Actor{Issuer: r.ActorIssuer, ID: r.ActorID, Credential: text(r.Credential)}, State: State(r.State), AdmittedAt: r.AdmittedAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, Result: text(r.Result)}
}

// Clear is a person's reset of a breaker trip or an erasure hold, called only
// after the boundary proves their authority over its scope: the merchant's
// configuration manager for a merchant trip, one who also manages its
// customers for an erasure hold, root for any. It refuses the triggering principal. A reset restarts
// the scope's windows. The deployment's open trip is reset from any merchant.
func (a *Admissions) Clear(ctx context.Context, mid, id uuid.UUID, by Actor, reason string) (Hold, error) {
	if err := by.validate(); err != nil {
		return Hold{}, err
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 2000 {
		return Hold{}, errors.New("clear reason is required (at most 2000 bytes)")
	}
	mid, err := a.home(ctx, mid, id)
	if err != nil {
		return Hold{}, err
	}
	var out Hold
	err = a.transaction(db.ForMerchant(ctx, billing.MerchantID(mid)), mid, func(ctx context.Context, q *gen.Queries, tx pgx.Tx) error {
		row, err := q.GetDestructiveHold(ctx, gen.GetDestructiveHoldParams{MerchantID: mid, ID: id})
		if err != nil {
			return err
		}
		if row.Scope == string(ScopeErasure) {
			// The erasure scope admits under its merchant's lock.
			if err := q.LockErasureAdmissions(ctx, mid); err != nil {
				return err
			}
		}
		if row.ActorID == by.ID && (row.ActorIssuer == by.Issuer || row.ActorIssuer == UnqualifiedActorIssuer) {
			return ErrSelfClear
		}
		if row.ClearedAt != nil && row.ClearedByID == nil {
			return ErrHoldEnded
		}
		if row.ClearedAt != nil {
			if text(row.ClearedByIssuer) != by.Issuer || text(row.ClearedByID) != by.ID || text(row.ClearReason) != reason {
				return ErrConflict
			}
			out = holdOf(row)
			return nil
		}
		row, err = q.ClearDestructiveHold(ctx, gen.ClearDestructiveHoldParams{MerchantID: mid, ID: id, Issuer: by.Issuer, ActorID: by.ID, Reason: reason, Now: a.clock.Now().UTC()})
		if err != nil {
			return err
		}
		if err := disputejob.Wake(ctx, q); err != nil {
			return err
		}
		out = holdOf(row)
		if err := a.project(ctx, tx, out); err != nil {
			return fmt.Errorf("project destructive clear: %w", err)
		}
		if _, err := blocks.Release(ctx, a.db.NewWithPgxTx(tx).Gen(ctx), mid, blocks.Breaker(row.ScopeKey), a.clock.Now().UTC()); err != nil {
			return fmt.Errorf("release what the trip held: %w", err)
		}
		return nil
	})
	return out, err
}
func holdOf(r gen.BillingDestructiveHold) Hold {
	h := Hold{ID: r.ID, MerchantID: r.MerchantID, Scope: Scope(r.Scope), ScopeKey: r.ScopeKey, TriggerActor: Actor{Issuer: r.ActorIssuer, ID: r.ActorID, Credential: text(r.Credential)}, ActionKind: Kind(r.ActionKind), Target: r.Target, Window: r.WindowName, Observed: r.Observed, Requested: r.Requested, Limit: r.Ceiling, OpenedAt: r.OpenedAt, ClearedAt: r.ClearedAt, ClearReason: text(r.ClearReason)}
	if r.ClearedByID != nil {
		h.ClearedBy = &Actor{Issuer: text(r.ClearedByIssuer), ID: text(r.ClearedByID)}
	}
	return h
}

// home is the merchant whose hold mid reads as id: mid, or the merchant the
// deployment's open trip opened at. pgx.ErrNoRows when mid reads none.
func (a *Admissions) home(ctx context.Context, mid, id uuid.UUID) (uuid.UUID, error) {
	if a == nil || a.db == nil {
		return uuid.Nil, errors.New("destructive admissions unavailable")
	}
	var home uuid.UUID
	err := a.db.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
		var err error
		home, err = a.db.Gen(ctx).GetDestructiveHoldHome(ctx, gen.GetDestructiveHoldHomeParams{MerchantID: mid, ID: id})
		return err
	})
	return home, err
}

// GetHold reads a hold mid reads: its own, or the deployment's open trip.
func (a *Admissions) GetHold(ctx context.Context, mid, id uuid.UUID) (Hold, error) {
	home, err := a.home(ctx, mid, id)
	if err != nil {
		return Hold{}, err
	}
	var out Hold
	err = a.db.RunInMerchantConn(db.ForMerchant(ctx, billing.MerchantID(home)), func(ctx context.Context) error {
		q := a.db.Gen(ctx)
		row, err := q.GetDestructiveHold(ctx, gen.GetDestructiveHoldParams{MerchantID: home, ID: id})
		if err != nil {
			return err
		}
		out = readHolds(row)[0]
		return nil
	})
	return out, err
}

// ListHolds pages mid's holds: its own, and the deployment's open trip
// wherever it opened.
func (a *Admissions) ListHolds(ctx context.Context, mid uuid.UUID, limit int, after *uuid.UUID) ([]Hold, error) {
	if limit < 1 || limit > 101 {
		return nil, errors.New("fetch 1 to 101 holds")
	}
	out := []Hold{}
	if a == nil || a.db == nil {
		return nil, errors.New("destructive admissions unavailable")
	}
	err := a.db.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
		q := a.db.Gen(ctx)
		rows, err := q.ListDestructiveHolds(ctx, gen.ListDestructiveHoldsParams{MerchantID: mid, AfterID: after, RowLimit: int32(limit)}) // #nosec G115 -- limit is checked to 1..101 above
		if err != nil {
			return err
		}
		out = readHolds(rows...)
		return nil
	})
	return out, err
}

// ListHoldsByIDs reads the named holds of mid's that ListHolds pages.
func (a *Admissions) ListHoldsByIDs(ctx context.Context, mid uuid.UUID, ids []uuid.UUID) ([]Hold, error) {
	if a == nil || a.db == nil {
		return nil, errors.New("destructive admissions unavailable")
	}
	out := []Hold{}
	err := a.db.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
		q := a.db.Gen(ctx)
		rows, err := q.ListDestructiveHoldsByIDs(ctx, gen.ListDestructiveHoldsByIDsParams{MerchantID: mid, Ids: ids})
		if err != nil {
			return err
		}
		out = readHolds(rows...)
		return nil
	})
	return out, err
}

// readHolds is rows as holds, each open trip with when it releases.
func readHolds(rows ...gen.BillingDestructiveHold) []Hold {
	out := make([]Hold, 0, len(rows))
	for _, r := range rows {
		h := holdOf(r)
		h.EndsAt = endsAt(r)
		out = append(out, h)
	}
	return out
}

type HoldAddress struct{ MerchantID, ID uuid.UUID }

func (a *Admissions) ListOpenHoldsDirectory(ctx context.Context, limit int, after *uuid.UUID) ([]HoldAddress, error) {
	if limit < 1 || limit > 101 {
		return nil, errors.New("fetch 1 to 101 holds")
	}
	if a == nil || a.db == nil {
		return nil, errors.New("destructive admissions unavailable")
	}
	rows, err := a.db.GenDirectory().ListOpenDestructiveHoldAddresses(ctx, gen.ListOpenDestructiveHoldAddressesParams{AfterID: after, RowLimit: int32(limit)}) // #nosec G115 -- limit is checked to 1..101 above
	if err != nil {
		return nil, err
	}
	out := make([]HoldAddress, 0, len(rows))
	for _, r := range rows {
		out = append(out, HoldAddress{r.MerchantID, r.ID})
	}
	return out, nil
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
