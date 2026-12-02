package destructive

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// TripHold is how long a trip holds its scope: from the trip, whatever its
// windows do since, unless a person resets it sooner.
const TripHold = 24 * time.Hour

// Class is the quota a spend draws on.
type Class string

const (
	// Actions is every destructive action but a decline cleanup.
	Actions Class = "actions"
	// DeclineCleanup removes the vault a declined card left: a larger
	// allowance of its own, so a card-testing flood cannot spend the actions'.
	DeclineCleanup Class = "decline_cleanup"
)

// ProviderOperations are the provider operation types the breaker counts once
// sent when no admitted action owns them: irreversible writes and decline
// cleanups. A customer's own card removal counts by its admission stamp
// (StampAdmission).
type ProviderOperations struct {
	Writes, Cleanups []string
}

// Spend is one destructive action before the breaker. Actor, Kind and Target
// describe it on a trip it opens.
type Spend struct {
	MerchantID uuid.UUID
	Class      Class
	Units      int64
	Actor      Actor
	Kind       string
	Target     string
}

func (s Spend) validate() error {
	if s.MerchantID == uuid.Nil || s.Units < 1 || s.Units > 1000000000 || s.Kind == "" || s.Target == "" || (s.Class != Actions && s.Class != DeclineCleanup) {
		return errors.New("invalid destructive spend")
	}
	return s.Actor.validate()
}

// breakerScope is one quota's scope: a merchant's or the deployment's, for a
// class.
type breakerScope struct {
	class    Class
	merchant uuid.UUID // Nil for the deployment
}

func (s breakerScope) key() string {
	k := "deployment"
	if s.merchant != uuid.Nil {
		k = "merchant:" + s.merchant.String()
	}
	if s.class == DeclineCleanup {
		k = "cleanup:" + k
	}
	return k
}

func (s breakerScope) scope() Scope {
	if s.merchant == uuid.Nil {
		return ScopeDeployment
	}
	return ScopeMerchant
}

func scopeOfHold(h gen.BillingDestructiveHold) breakerScope {
	s := breakerScope{class: Actions}
	if len(h.ScopeKey) > len("cleanup:") && h.ScopeKey[:len("cleanup:")] == "cleanup:" {
		s.class = DeclineCleanup
	}
	if h.Scope == string(ScopeMerchant) {
		s.merchant = h.MerchantID
	}
	return s
}

// holding are the scopes whose trip holds a spend: its own class's, and for
// a decline cleanup the actions' too.
func holding(s Spend) []string {
	keys := []string{breakerScope{Actions, s.MerchantID}.key(), breakerScope{Actions, uuid.Nil}.key()}
	if s.Class == DeclineCleanup {
		keys = append(keys, breakerScope{DeclineCleanup, s.MerchantID}.key(), breakerScope{DeclineCleanup, uuid.Nil}.key())
	}
	return keys
}

// AdmitTx admits s in tx under the breaker's lock, which tx holds until it
// ends: the caller then writes the action's own record in tx, so the next
// decision counts it. A refusal is a *HeldError. A trip it opened is written
// in tx: the caller commits tx with nothing else written, then returns the
// refusal.
func (a *Admissions) AdmitTx(ctx context.Context, tx pgx.Tx, s Spend) error {
	if a == nil || a.db == nil || a.project == nil {
		return errors.New("destructive breaker is not configured")
	}
	if err := s.validate(); err != nil {
		return err
	}
	q := gen.New(tx)
	if err := q.LockDestructiveAdmissions(ctx); err != nil {
		return err
	}
	held, err := a.spend(ctx, q, tx, s, false)
	if err != nil {
		return err
	}
	if held != nil {
		return held
	}
	return nil
}

// StampAdmission marks the provider operation a customer's own card removal
// wrote in tx, after AdmitTx admitted it, with the breaker's clock: the
// breaker counts the removal by it, on the same clock as its windows.
func (a *Admissions) StampAdmission(ctx context.Context, tx pgx.Tx, merchantID, operationID uuid.UUID) error {
	return gen.New(tx).StampProviderIntentAdmission(ctx, gen.StampProviderIntentAdmissionParams{MerchantID: merchantID, ID: operationID, At: a.clock.Now().UTC()})
}

// AdmitWrite decides a queued irreversible provider write at execution, in
// its own transaction under the breaker's lock: held while a trip holding it
// is open, and counted against its quotas when no admitted action spent for
// it (spent false). Admitted, mark records it sent in the same transaction.
func (a *Admissions) AdmitWrite(ctx context.Context, s Spend, spent bool, mark func(context.Context, *db.DB) error) error {
	if err := s.validate(); err != nil {
		return err
	}
	var held *HeldError
	err := a.transaction(ctx, s.MerchantID, func(ctx context.Context, q *gen.Queries, tx pgx.Tx) error {
		var err error
		if held, err = a.spend(ctx, q, tx, s, spent); err != nil || held != nil {
			return err
		}
		return mark(ctx, a.db.NewWithPgxTx(tx))
	})
	if err != nil {
		return err
	}
	if held != nil {
		return held
	}
	return nil
}

// spend decides s under the breaker's lock, which the caller holds. An open
// trip holding s refuses it for TripHold from the trip, whatever its windows
// do since, and past that ends with no person. Unless already spent, s then
// counts against its class's merchant and deployment quotas, and the first it
// would cross trips.
func (a *Admissions) spend(ctx context.Context, q *gen.Queries, tx pgx.Tx, s Spend, spent bool) (*HeldError, error) {
	now := a.clock.Now().UTC()
	open, err := q.ListOpenDestructiveHolds(ctx, holding(s))
	if err != nil {
		return nil, err
	}
	for _, h := range open {
		if now.Before(h.OpenedAt.Add(TripHold)) {
			return &HeldError{Hold: holdOf(h)}, nil
		}
		if err := a.endLapsed(ctx, q, tx, h); err != nil {
			return nil, err
		}
	}
	if spent {
		return nil, nil
	}
	for _, sc := range []breakerScope{{s.Class, s.MerchantID}, {s.Class, uuid.Nil}} {
		m, err := a.measure(ctx, q, sc, now, s.Units)
		if err != nil {
			return nil, err
		}
		if !m.over {
			continue
		}
		id, err := uuid.NewV7()
		if err != nil {
			return nil, err
		}
		row, err := q.CreateDestructiveHold(ctx, gen.CreateDestructiveHoldParams{MerchantID: s.MerchantID, ID: id, Scope: string(sc.scope()), ScopeKey: sc.key(),
			ActorIssuer: s.Actor.Issuer, ActorID: s.Actor.ID, Credential: optional(s.Actor.Credential), ActionKind: s.Kind, Target: s.Target,
			WindowName: m.window, Observed: m.observed, Requested: s.Units, Ceiling: m.limit, OpenedAt: now})
		if err != nil {
			return nil, err
		}
		h := readHolds(row)[0]
		if err := a.project(ctx, tx, h); err != nil {
			return nil, fmt.Errorf("project the breaker's trip: %w", err)
		}
		return &HeldError{Hold: h}, nil
	}
	return nil, nil
}

// endLapsed ends a trip at its release, TripHold after it opened, with no
// person, in tx: its end is projected and what it held released.
func (a *Admissions) endLapsed(ctx context.Context, q *gen.Queries, tx pgx.Tx, h gen.BillingDestructiveHold) error {
	release := h.OpenedAt.Add(TripHold)
	ended, err := q.EndElapsedDestructiveHold(ctx, gen.EndElapsedDestructiveHoldParams{MerchantID: h.MerchantID, ID: h.ID, At: release})
	if err != nil {
		return err
	}
	if err := a.project(ctx, tx, holdOf(ended)); err != nil {
		return fmt.Errorf("project the breaker's release: %w", err)
	}
	if _, err := blocks.Release(ctx, a.db.NewWithPgxTx(tx).Gen(ctx), h.MerchantID, blocks.Breaker(h.ScopeKey), release); err != nil {
		return fmt.Errorf("release what the trip held: %w", err)
	}
	return nil
}

// EndLapsed ends the open trips of scopeKey past their hold, as the next
// destructive action would, so a lapsed trip releases what it held and
// closes its finding without waiting for one.
func (a *Admissions) EndLapsed(ctx context.Context, merchantID uuid.UUID, scopeKey string) error {
	return a.transaction(ctx, merchantID, func(ctx context.Context, q *gen.Queries, tx pgx.Tx) error {
		open, err := q.ListOpenDestructiveHolds(ctx, []string{scopeKey})
		if err != nil {
			return err
		}
		now := a.clock.Now().UTC()
		for _, h := range open {
			if h.Scope == string(ScopeErasure) || now.Before(h.OpenedAt.Add(TripHold)) {
				continue
			}
			if err := a.endLapsed(ctx, q, tx, h); err != nil {
				return err
			}
		}
		return nil
	})
}

// measurement is a scope's verdict on units more: over when they cross the
// hour's or the day's quota, naming the window, its count and its limit.
type measurement struct {
	over            bool
	window          string
	observed, limit int64
}

// measure counts a scope's spend since its windows began (an hour and a day
// ago, or a person's later reset) and decides units more. A quota above its
// floor reads only as many active customers as it needs.
func (a *Admissions) measure(ctx context.Context, q *gen.Queries, sc breakerScope, now time.Time, units int64) (measurement, error) {
	reset, err := q.BreakerResetAt(ctx, sc.key())
	if err != nil {
		return measurement{}, err
	}
	// What the reset forgave is at or before it: the windows restart just
	// after it, at the database's microsecond.
	reset = reset.Add(time.Microsecond)
	hourSince, daySince := later(now.Add(-time.Hour), reset), later(now.Add(-24*time.Hour), reset)
	hourly, daily, err := a.counts(ctx, q, sc, now, hourSince, daySince)
	if err != nil {
		return measurement{}, err
	}
	windows := a.windows(sc)
	for _, w := range []struct {
		name  string
		count int64
		quota Quota
	}{{"hour", hourly, windows.Hour}, {"day", daily, windows.Day}} {
		limit, err := a.quota(ctx, q, sc, w.name, w.quota, w.count+units, now)
		if err != nil {
			return measurement{}, err
		}
		if w.count+units > limit {
			return measurement{over: true, window: w.name, observed: w.count, limit: limit}, nil
		}
	}
	return measurement{}, nil
}

// endsAt is when an open trip releases by itself, TripHold after it opened:
// the next destructive action then ends it. Nil for an ended trip, and for an
// erasure hold, which holds until a person clears it.
func endsAt(h gen.BillingDestructiveHold) *time.Time {
	if h.ClearedAt != nil || h.Scope == string(ScopeErasure) {
		return nil
	}
	release := h.OpenedAt.Add(TripHold)
	return &release
}

func (a *Admissions) counts(ctx context.Context, q *gen.Queries, sc breakerScope, now, hourSince, daySince time.Time) (int64, int64, error) {
	ops := a.operations
	if sc.class == DeclineCleanup {
		var merchant *uuid.UUID
		if sc.merchant != uuid.Nil {
			merchant = &sc.merchant
		}
		n, err := q.BreakerCleanupSpend(ctx, gen.BreakerCleanupSpendParams{MerchantID: merchant, CleanupTypes: ops.Cleanups, HourSince: hourSince, DaySince: daySince})
		return n.Hourly, n.Daily, err
	}
	reservedSince := now.Add(-ReservationLife)
	if sc.merchant == uuid.Nil {
		n, err := q.BreakerDeploymentSpend(ctx, gen.BreakerDeploymentSpendParams{ReservedSince: reservedSince, DaySince: daySince, HourSince: hourSince, WriteTypes: ops.Writes})
		return n.Hourly, n.Daily, err
	}
	n, err := q.BreakerMerchantSpend(ctx, gen.BreakerMerchantSpendParams{MerchantID: sc.merchant, ReservedSince: reservedSince, DaySince: daySince, HourSince: hourSince, WriteTypes: ops.Writes})
	return n.Hourly, n.Daily, err
}

func (a *Admissions) windows(sc breakerScope) Windows {
	p := a.limitsNow()
	switch {
	case sc.class == DeclineCleanup && sc.merchant == uuid.Nil:
		return p.CleanupDeployment
	case sc.class == DeclineCleanup:
		return p.CleanupMerchant
	case sc.merchant == uuid.Nil:
		return p.Deployment
	}
	return p.Merchant
}

// merchantQuota is a merchant's quota of class for window.
func (a *Admissions) merchantQuota(class Class, window string) Quota {
	w := a.windows(breakerScope{class: class, merchant: uuid.Max})
	if window == "day" {
		return w.Day
	}
	return w.Hour
}

// quota is a window's limit as far as deciding need requires: its floor when
// need fits under it, else read from the scope's active customers (and for
// the deployment, from twice the largest merchant's quota). Under need it is
// the exact limit; at or above need, only proven to admit it.
func (a *Admissions) quota(ctx context.Context, q *gen.Queries, sc breakerScope, window string, quota Quota, need int64, now time.Time) (int64, error) {
	if need <= quota.Floor {
		return quota.Floor, nil
	}
	since := now.Add(-30 * 24 * time.Hour)
	var active int64
	var err error
	if sc.merchant != uuid.Nil {
		active, err = q.DestructiveMerchantActivityAtLeast(ctx, gen.DestructiveMerchantActivityAtLeastParams{MerchantID: sc.merchant, Since: since, Required: quota.required(need)})
	} else {
		active, err = q.DestructiveDeploymentActivityAtLeast(ctx, gen.DestructiveDeploymentActivityAtLeastParams{Since: since, Required: quota.required(need)})
	}
	if err != nil {
		return 0, err
	}
	limit := quota.at(active)
	if limit >= need || sc.merchant != uuid.Nil {
		return limit, nil
	}
	per := a.merchantQuota(sc.class, window)
	half := ceil(need, 2)
	limit = max(limit, 2*per.Floor)
	if limit >= need {
		return limit, nil
	}
	reached, err := q.DestructiveAnyMerchantActivityAtLeast(ctx, gen.DestructiveAnyMerchantActivityAtLeastParams{Since: since, Required: per.required(half)})
	if err != nil {
		return 0, err
	}
	if reached {
		return 2 * half, nil
	}
	return limit, nil
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
