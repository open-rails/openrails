package destructive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/incidents"
)

// TripHold is how long a trip holds its scope: from the trip, whatever its
// windows do since, unless a person resets it sooner.
const TripHold = 24 * time.Hour

// Class is the quota a spend draws on, and the subject of a trip of it.
type Class string

const (
	// Actions is every destructive action but a decline cleanup or automated
	// card retention erasure.
	Actions Class = holds.BreakerActions
	// DeclineCleanup removes the vault a declined card left: a larger
	// allowance of its own, so a card-testing flood cannot spend the actions'.
	DeclineCleanup Class = holds.BreakerCleanup
	// CardRetention is the retention-only breaker class for automated vault
	// dead-card retention erasures; tripping it halts only card retention and
	// never blocks subscription cancels or owner deletes.
	CardRetention Class = holds.BreakerCardRetention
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
	if s.MerchantID == uuid.Nil || s.Units < 1 || s.Units > 1000000000 || s.Kind == "" || s.Target == "" || (s.Class != Actions && s.Class != DeclineCleanup && s.Class != CardRetention) {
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

// scope is the merchant of a merchant's scope, nil for the deployment's.
func (s breakerScope) scope() *uuid.UUID {
	if s.merchant == uuid.Nil {
		return nil
	}
	return &s.merchant
}

// AdmitTx admits s in tx under the breaker's lock, which tx holds until it
// ends: the caller then writes the action's own record in tx, so the next
// decision counts it. A refusal is a *HeldError. A trip it opened is written
// in tx: the caller commits tx with nothing else written, then returns the
// refusal.
func (a *Admissions) AdmitTx(ctx context.Context, tx pgx.Tx, s Spend) error {
	if a == nil || a.db == nil {
		return errors.New("destructive breaker is not configured")
	}
	if err := s.validate(); err != nil {
		return err
	}
	q := a.db.NewWithPgxTx(tx).Gen(ctx)
	if err := q.LockDestructiveAdmissions(ctx); err != nil {
		return err
	}
	held, err := a.spend(ctx, q, s, false)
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
	return gen.New(tx).StampActionAdmission(ctx, gen.StampActionAdmissionParams{MerchantID: merchantID, ID: operationID, At: a.clock.Now()})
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
		if held, err = a.spend(ctx, q, s, spent); err != nil || held != nil {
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
// trip holding s (holds.Open) refuses it for TripHold from the trip, whatever
// its windows do since, and past that ends with no person. Unless already
// spent, s then counts against its class's merchant and deployment quotas,
// and the first it would cross trips: a hold.breaker incident of that scope.
func (a *Admissions) spend(ctx context.Context, q *gen.Queries, s Spend, spent bool) (*HeldError, error) {
	now := a.clock.Now()
	open, err := holds.Open(ctx, q, holds.Work{Merchant: s.MerchantID, Breaker: string(s.Class)})
	if err != nil {
		return nil, err
	}
	var longest *gen.BillingIncident
	latest := now
	for _, f := range open {
		if f.ExpiresAt != nil && !now.Before(*f.ExpiresAt) {
			if err := holds.EndTrip(ctx, q, f); err != nil {
				return nil, err
			}
			continue
		}
		until := now.Add(HeldRetryAfter)
		if f.ExpiresAt != nil {
			until = *f.ExpiresAt
		}
		if until.After(latest) {
			longest, latest = &f, until
		}
	}
	if longest != nil {
		return breakerHeld(*longest, now), nil
	}
	if spent || s.Class == CardRetention {
		// CardRetention uses its own per-merchant daily budget in the
		// retention sweep and its own admission-refusal breaker; it checks
		// open holds above and never consumes Actions or DeclineCleanup quota.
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
		f, err := a.trip(ctx, q, sc, s, m, now)
		if err != nil {
			return nil, fmt.Errorf("trip the breaker: %w", err)
		}
		return breakerHeld(f, now), nil
	}
	return nil, nil
}

// breakerHeld refuses while trip f holds, retrying when it expires.
func breakerHeld(f gen.BillingIncident, now time.Time) *HeldError {
	retryAfter := HeldRetryAfter
	if f.ExpiresAt != nil {
		retryAfter = max(1, (f.ExpiresAt.Sub(now)+time.Second-1)/time.Second) * time.Second
	}
	return &HeldError{Trip: tripOf(f), RetryAfter: retryAfter}
}

// trip opens sc's hold.breaker incident for TripHold from now, its evidence
// the quota s crossed and the actor whose action crossed it, who cannot
// resolve it.
func (a *Admissions) trip(ctx context.Context, q *gen.Queries, sc breakerScope, s Spend, m measurement, now time.Time) (gen.BillingIncident, error) {
	release := now.Add(TripHold)
	scope := "merchant"
	if sc.merchant == uuid.Nil {
		scope = "deployment"
	}
	evidence, err := json.Marshal(map[string]any{"scope": scope, "class": sc.class, "window": m.window, "observed": m.observed, "requested": s.Units,
		"limit": m.limit, "tripped_at": now.UTC(), "kind": s.Kind, "target": s.Target, "trigger": triggerOf(s.Actor)})
	if err != nil {
		return gen.BillingIncident{}, err
	}
	return incidents.Raise(ctx, q, incidents.Incident{Merchant: sc.merchant, Type: incidents.HoldBreaker, Subject: string(sc.class), Expires: &release,
		Action:   "Review the destructive actions that tripped the breaker: a compromised route, credential or job, or a real wave. New ones are refused and irreversible provider writes held for a day from the trip, unless another authorized person resolves it sooner.",
		Evidence: evidence})
}

// triggerOf is the actor a hold's evidence names as the one who opened it.
func triggerOf(a Actor) map[string]string { return map[string]string{"issuer": a.Issuer, "id": a.ID} }

// tripOf is an open breaker trip's or erasure hold's incident as a refusal
// names it.
func tripOf(f gen.BillingIncident) Trip {
	var e struct {
		Window   string `json:"window"`
		Observed int64  `json:"observed"`
		Limit    int64  `json:"limit"`
	}
	_ = json.Unmarshal(f.Evidence, &e)
	return Trip{Incident: f.ID, Deployment: f.MerchantID == nil, Window: e.Window, Observed: e.Observed, Limit: e.Limit, ExpiresAt: f.ExpiresAt}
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
	reset, err := q.HoldResetAt(ctx, gen.HoldResetAtParams{Type: incidents.HoldBreaker, Subject: string(sc.class), MerchantID: sc.scope()})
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

// TripCardRetentionBreaker opens a merchant-scoped retention-only breaker trip
// (incidents.HoldBreaker, subject holds.BreakerCardRetention) when automated
// card retention sees an abnormal admission-refusal rate. It halts only the
// retention sweep and retention erasures for TripHold and never blocks
// subscription cancels or owner deletes.
func (a *Admissions) TripCardRetentionBreaker(ctx context.Context, merchantID uuid.UUID, attempted, refused int64, reason string) (gen.BillingIncident, error) {
	if a == nil || a.db == nil {
		return gen.BillingIncident{}, errors.New("destructive breaker is not configured")
	}
	var out gen.BillingIncident
	err := a.transaction(ctx, merchantID, func(ctx context.Context, q *gen.Queries, _ pgx.Tx) error {
		now := a.clock.Now()
		// Close any expired prior card_retention breaker trip before raising a
		// fresh one so the new trip gets a live ExpiresAt window.
		open, err := holds.Open(ctx, q, holds.Work{Merchant: merchantID, Breaker: holds.BreakerCardRetention})
		if err != nil {
			return err
		}
		for _, f := range open {
			if f.Subject == holds.BreakerCardRetention && f.ExpiresAt != nil && !now.Before(*f.ExpiresAt) {
				if err := holds.EndTrip(ctx, q, f); err != nil {
					return err
				}
			}
		}
		release := now.Add(TripHold)
		evidence, err := json.Marshal(map[string]any{
			"scope":      "merchant",
			"class":      CardRetention,
			"window":     "sweep",
			"observed":   refused,
			"attempted":  attempted,
			"limit":      attempted,
			"tripped_at": now.UTC(),
			"kind":       string(DeletePaymentMethod),
			"reason":     reason,
			"trigger":    triggerOf(Actor{Issuer: "openrails:automation", ID: RetentionSource}),
		})
		if err != nil {
			return err
		}
		out, err = incidents.Raise(ctx, q, incidents.Incident{
			Merchant: merchantID,
			Type:     incidents.HoldBreaker,
			Subject:  holds.BreakerCardRetention,
			Expires:  &release,
			Action:   "Card retention erasure tripped its retention-only breaker due to a high admission-refusal rate (" + reason + "). Only automated card retention is paused for a day (subscription cancels and manual deletes are unaffected); investigate the mismatch and resolve the incident to resume earlier.",
			Evidence: evidence,
		})
		return err
	})
	return out, err
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
