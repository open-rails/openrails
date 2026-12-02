package destructive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Class is the quota a spend draws on.
type Class string

const (
	Actions        Class = "actions"
	DeclineCleanup Class = "decline_cleanup"
	Charge         Class = "charge"
	Email          Class = "email"
)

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
	if s.MerchantID == uuid.Nil || s.Units != 1 || strings.TrimSpace(s.Kind) == "" || len(s.Kind) > 128 || strings.TrimSpace(s.Target) == "" || len(s.Target) > 2048 {
		return errors.New("invalid external write spend")
	}
	switch s.Class {
	case Actions, DeclineCleanup, Charge, Email:
	default:
		return errors.New("unknown external write class")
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
	switch s.class {
	case DeclineCleanup:
		k = "cleanup:" + k
	case Charge, Email:
		k = string(s.class) + ":" + k
	}
	return k
}

func (s breakerScope) scope() Scope {
	if s.merchant == uuid.Nil {
		return ScopeDeployment
	}
	return ScopeMerchant
}

func activityForScopeKey(key string) string {
	prefix, _, _ := strings.Cut(key, ":")
	switch prefix {
	case "cleanup":
		return string(DeclineCleanup)
	case string(Charge), string(Email), string(ScopeErasure):
		return prefix
	default:
		return string(Actions)
	}
}

func scopeOfHold(h gen.BillingDestructiveHold) breakerScope {
	s := breakerScope{class: Class(activityForScopeKey(h.ScopeKey))}
	if h.Scope == string(ScopeMerchant) {
		s.merchant = h.MerchantID
	}
	return s
}

// holding includes the shared action holds for declined vault cleanup.
func holding(s Spend) []string {
	keys := []string{breakerScope{s.Class, s.MerchantID}.key(), breakerScope{s.Class, uuid.Nil}.key()}
	if s.Class == DeclineCleanup {
		keys = append(keys, breakerScope{Actions, s.MerchantID}.key(), breakerScope{Actions, uuid.Nil}.key())
	}
	return keys
}

// AdmitExternalWrite reserves one unit for a logical external operation before
// dispatch. Every dispatch checks open holds, including a retry of an operation
// that already spent its unit. mark can fence a provider intent's claimed attempt
// in the same transaction. It must perform database work only.
func (a *Admissions) AdmitExternalWrite(ctx context.Context, s Spend, operationKey string, mark func(context.Context, *db.DB) error) error {
	var held *HeldError
	err := a.transaction(ctx, s.MerchantID, func(ctx context.Context, q *gen.Queries, tx pgx.Tx) error {
		var err error
		held, err = a.admitExternalWrite(ctx, q, tx, s, operationKey)
		if err != nil || held != nil || mark == nil {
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

// AdmitExternalWriteTx couples the breaker admission to a caller's durable
// dispatch claim. On HeldError the caller commits the incident without a claim.
func (a *Admissions) AdmitExternalWriteTx(ctx context.Context, tx pgx.Tx, s Spend, operationKey string) error {
	if a == nil || a.db == nil || a.project == nil || tx == nil {
		return errors.New("external write breaker is not configured")
	}
	q := gen.New(tx)
	if err := q.LockDestructiveAdmissions(ctx); err != nil {
		return err
	}
	held, err := a.admitExternalWrite(ctx, q, tx, s, operationKey)
	if err != nil {
		return err
	}
	if held != nil {
		return held
	}
	return nil
}

func (a *Admissions) admitExternalWrite(ctx context.Context, q *gen.Queries, tx pgx.Tx, s Spend, operationKey string) (*HeldError, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(operationKey) == "" {
		return nil, errors.New("external write requires a logical operation key")
	}
	digest := sha256.Sum256([]byte(operationKey))
	key := hex.EncodeToString(digest[:])
	receipt, err := q.GetExternalWriteAdmission(ctx, gen.GetExternalWriteAdmissionParams{MerchantID: s.MerchantID, Class: string(s.Class), OperationKey: key})
	spent := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if spent && (receipt.Kind != s.Kind || receipt.Target != s.Target) {
		return nil, ErrConflict
	}
	now := a.clock.Now().UTC()
	held, err := a.spend(ctx, q, tx, s, now, spent)
	if err != nil || held != nil || spent {
		return held, err
	}
	return nil, q.RecordExternalWriteAdmission(ctx, gen.RecordExternalWriteAdmissionParams{MerchantID: s.MerchantID, Class: string(s.Class), OperationKey: key, Kind: s.Kind, Target: s.Target, AdmittedAt: now})
}

// spend decides s under the breaker's lock, which the caller holds. An open
// trip holding s ends first if its windows rolled back under quota; one that
// has not refuses s. Unless already spent, s then counts against its class's
// merchant and deployment quotas, and the first it would cross trips.
func (a *Admissions) spend(ctx context.Context, q *gen.Queries, tx pgx.Tx, s Spend, now time.Time, spent bool) (*HeldError, error) {
	open, err := q.ListOpenDestructiveHolds(ctx, holding(s))
	if err != nil {
		return nil, err
	}
	for _, h := range open {
		m, err := a.measure(ctx, q, scopeOfHold(h), now, 1)
		if err != nil {
			return nil, err
		}
		if m.over {
			return &HeldError{Hold: holdOf(h)}, nil
		}
		ended, err := q.EndRecoveredDestructiveHold(ctx, gen.EndRecoveredDestructiveHoldParams{MerchantID: h.MerchantID, ID: h.ID, Now: now})
		if err != nil {
			return nil, err
		}
		if err := a.project(ctx, tx, holdOf(ended)); err != nil {
			return nil, fmt.Errorf("project the breaker's recovery: %w", err)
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
		h := holdOf(row)
		if err := a.project(ctx, tx, h); err != nil {
			return nil, fmt.Errorf("project the breaker's trip: %w", err)
		}
		return &HeldError{Hold: h}, nil
	}
	return nil, nil
}

// measurement is a scope's verdict on units more: over when they cross the
// hour's or the day's quota, naming the window, its count and its limit.
type measurement struct {
	over            bool
	window          string
	observed, limit int64
}

// measure counts recent admissions after the last operator reset. A quota
// above its floor reads only as many active customers as it needs.
func (a *Admissions) measure(ctx context.Context, q *gen.Queries, sc breakerScope, now time.Time, units int64) (measurement, error) {
	reset, err := q.DestructiveScopeClearEpoch(ctx, sc.key())
	if err != nil {
		return measurement{}, err
	}
	hourly, daily, err := a.counts(ctx, q, sc, now.Add(-time.Hour), now.Add(-24*time.Hour), reset)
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

// endsAt is when an open trip's windows roll back under the quotas they are
// measured against now, should nothing more be counted, to the minute: the
// next dispatch then ends it. Nil for an ended trip or an erasure hold.
func (a *Admissions) endsAt(ctx context.Context, q *gen.Queries, h gen.BillingDestructiveHold, now time.Time) (*time.Time, error) {
	if h.ClearedAt != nil || h.Scope == string(ScopeErasure) {
		return nil, nil
	}
	sc := scopeOfHold(h)
	reset, err := q.DestructiveScopeClearEpoch(ctx, sc.key())
	if err != nil {
		return nil, err
	}
	counts := func(at time.Time) (int64, int64, error) {
		return a.counts(ctx, q, sc, at.Add(-time.Hour), at.Add(-24*time.Hour), reset)
	}
	hourly, daily, err := counts(now)
	if err != nil {
		return nil, err
	}
	windows := a.windows(sc)
	hourLimit, err := a.quota(ctx, q, sc, "hour", windows.Hour, hourly+1, now)
	if err != nil {
		return nil, err
	}
	dayLimit, err := a.quota(ctx, q, sc, "day", windows.Day, daily+1, now)
	if err != nil {
		return nil, err
	}
	if hourly+1 <= hourLimit && daily+1 <= dayLimit {
		return &now, nil
	}
	// With nothing more counted, binary search the first minute both windows fit.
	over := func(at time.Time) (bool, error) {
		hourly, daily, err := counts(at)
		return hourly+1 > hourLimit || daily+1 > dayLimit, err
	}
	lo, hi := now, now.Add(24*time.Hour+time.Minute)
	if held, err := over(hi); err != nil || held {
		return nil, err
	}
	for hi.Sub(lo) > time.Minute {
		mid := lo.Add(hi.Sub(lo) / 2)
		held, err := over(mid)
		if err != nil {
			return nil, err
		}
		if held {
			lo = mid
		} else {
			hi = mid
		}
	}
	return &hi, nil
}

func (a *Admissions) counts(ctx context.Context, q *gen.Queries, sc breakerScope, hourSince, daySince time.Time, clearAfter int64) (int64, int64, error) {
	if sc.merchant == uuid.Nil {
		n, err := q.BreakerDeploymentSpend(ctx, gen.BreakerDeploymentSpendParams{Class: string(sc.class), DaySince: daySince, HourSince: hourSince, ClearAfter: clearAfter})
		return n.Hourly, n.Daily, err
	}
	n, err := q.BreakerMerchantSpend(ctx, gen.BreakerMerchantSpendParams{MerchantID: sc.merchant, Class: string(sc.class), DaySince: daySince, HourSince: hourSince, ClearAfter: clearAfter})
	return n.Hourly, n.Daily, err
}

func (a *Admissions) windows(sc breakerScope) Windows {
	p := a.limitsNow()
	var merchant, deployment Windows
	switch sc.class {
	case DeclineCleanup:
		merchant, deployment = p.CleanupMerchant, p.CleanupDeployment
	case Charge:
		merchant, deployment = p.ChargeMerchant, p.ChargeDeployment
	case Email:
		merchant, deployment = p.EmailMerchant, p.EmailDeployment
	default:
		merchant, deployment = p.Merchant, p.Deployment
	}
	if sc.merchant == uuid.Nil {
		return deployment
	}
	return merchant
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
