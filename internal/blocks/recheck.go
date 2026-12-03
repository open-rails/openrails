package blocks

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
)

// UnavailableAfter is how long a PSP fails to answer before what needs it
// waits on it instead of retrying.
const UnavailableAfter = time.Hour

// Truth reads what this package cannot read itself.
type Truth struct {
	// PSPHeld reports whether a PSP's credentials still cannot be used:
	// missing, unreadable or refused by its posture.
	PSPHeld func(ctx context.Context, merchantID, psp uuid.UUID) (bool, error)
	// EndLapsedTrips ends the open trips of a breaker scope past their hold,
	// as the next destructive action would, releasing what they held.
	EndLapsedTrips func(ctx context.Context, merchantID uuid.UUID, scopeKey string) error
	// PlanOwnerUnheld reports whether no listed Solana cranker holds a plan
	// owner's key.
	PlanOwnerUnheld func(ctx context.Context, owner string) (bool, error)
}

// Recheck reads each open cause where its truth lives. It ends the open
// trips past their hold, which releases what they held and closes their
// findings. It reads each cause work waits on (the distinct blocked_by of the
// blocked operations and reads, one index probe each): one that cleared is
// released; an operator's still in force has its incident's impact refreshed.
// It closes each open cause incident nothing waits on any longer (its
// operations canceled, superseded or expired). And it places the orphans of
// each open orphan cause that no longer holds: a fix and a keep that raced
// past each other. Its cost is the open causes, never the work they hold. A
// cause whose truth cannot be read stays: no evidence, no release.
func (t Truth) Recheck(ctx context.Context, d *db.DB, now time.Time) (released int, err error) {
	var errs []error
	if t.EndLapsedTrips != nil {
		trips, err := d.GenDirectory().ListOpenTripScopes(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("open trips: %w", err))
		}
		for _, trip := range trips {
			if err := t.EndLapsedTrips(merchant.WithID(ctx, billing.MerchantID(trip.MerchantID)), trip.MerchantID, trip.ScopeKey); err != nil {
				errs = append(errs, fmt.Errorf("merchant %s trip %s: %w", trip.MerchantID, trip.ScopeKey, err))
			}
		}
	}
	var afterMerchant uuid.UUID
	afterCause := ""
	for {
		next, err := d.GenDirectory().NextBlockCause(ctx, gen.NextBlockCauseParams{AfterMerchantID: afterMerchant, AfterCause: afterCause})
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("next open cause: %w", err))
			break
		}
		afterMerchant, afterCause = next.MerchantID, next.Cause
		cause, err := Parse(next.Cause)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		n, err := t.recheck(ctx, d, next.MerchantID, cause, now)
		released += n
		if err != nil {
			errs = append(errs, fmt.Errorf("merchant %s cause %s: %w", next.MerchantID, cause, err))
		}
	}
	return released, errors.Join(append(errs, settleIncidents(ctx, d), placeOrphans(ctx, d))...)
}

// placeOrphans releases each open orphan cause that no longer holds.
func placeOrphans(ctx context.Context, d *db.DB) error {
	var errs []error
	after := uuid.Nil
	for {
		page, err := d.GenDirectory().ListOpenCauseIncidents(ctx, gen.ListOpenCauseIncidentsParams{Types: OrphanIncidentTypes(), AfterID: after, RowLimit: incidentsPage})
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("open orphan causes: %w", err))...)
		}
		for _, f := range page {
			cause, err := Parse(f.Subject)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			err = d.MerchantTx(merchant.WithID(ctx, billing.MerchantID(f.MerchantID)), func(ctx context.Context, tx pgx.Tx) error {
				q := d.NewWithPgxTx(tx).Gen(ctx)
				in, err := InForce(ctx, q, f.MerchantID, cause, time.Time{}, true)
				if err != nil || in {
					return err
				}
				return ReleaseOrphans(ctx, q, f.MerchantID, cause)
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("merchant %s orphans of %s: %w", f.MerchantID, cause, err))
			}
		}
		if len(page) < incidentsPage {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

// incidentsPage is one page of the open cause incidents.
const incidentsPage = 200

// settleIncidents resolves each open cause incident nothing waits on: no
// operation blocked on its cause and no other open item. A trip's resolves
// with its hold. An incident of these types about no cause (a cranker low on
// gas) is not a cause's.
func settleIncidents(ctx context.Context, d *db.DB) error {
	var types []string
	for _, t := range IncidentTypes() {
		if t != Breaker("").IncidentType() {
			types = append(types, t)
		}
	}
	var errs []error
	after := uuid.Nil
	for {
		page, err := d.GenDirectory().ListOpenCauseIncidents(ctx, gen.ListOpenCauseIncidentsParams{Types: types, AfterID: after, RowLimit: incidentsPage})
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("open cause incidents: %w", err))...)
		}
		for _, f := range page {
			cause, err := Parse(f.Subject)
			if err != nil || cause.Kind() == KindBreaker {
				continue
			}
			err = d.MerchantTx(merchant.WithID(ctx, billing.MerchantID(f.MerchantID)), func(ctx context.Context, tx pgx.Tx) error {
				q := d.NewWithPgxTx(tx).Gen(ctx)
				waiting, err := q.CauseHasWork(ctx, gen.CauseHasWorkParams{MerchantID: f.MerchantID, Cause: string(cause), IncidentID: f.ID})
				if err != nil || waiting {
					return err
				}
				_, err = incidents.Resolve(ctx, q, f.MerchantID, f.Type, pspOf(cause), string(cause))
				return err
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("merchant %s incident of %s: %w", f.MerchantID, cause, err))
			}
		}
		if len(page) < incidentsPage {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

func (t Truth) recheck(ctx context.Context, d *db.DB, mid uuid.UUID, cause Cause, now time.Time) (int, error) {
	ctx = merchant.WithID(ctx, billing.MerchantID(mid))
	if cause.Kind() == KindBreaker && t.EndLapsedTrips != nil {
		if err := t.EndLapsedTrips(ctx, mid, cause.ScopeKey()); err != nil {
			return 0, fmt.Errorf("end lapsed trips: %w", err)
		}
	}
	held := true
	if psp, ok := cause.PSP(); ok && cause.Kind() == KindPSPCredentials && t.PSPHeld != nil {
		h, err := t.PSPHeld(ctx, mid, psp)
		if err != nil {
			return 0, fmt.Errorf("read the PSP's credentials: %w", err)
		}
		held = h
	}
	if owner := cause.SolanaOwner(); owner != "" && t.PlanOwnerUnheld != nil {
		h, err := t.PlanOwnerUnheld(ctx, owner)
		if err != nil {
			return 0, fmt.Errorf("read the crankers' keys: %w", err)
		}
		held = h
	}
	released := 0
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		in, err := InForce(ctx, q, mid, cause, now, held)
		if err != nil {
			return err
		}
		if !in {
			if released, err = Release(ctx, q, mid, cause, now); err != nil || !cause.MerchantControl() {
				return err
			}
			// Its control changed outside OpenRails: what it held is due.
			return QueueDue(ctx, q, mid)
		}
		// A trip's incident is its own (raised and closed with its hold).
		if cause.Kind() == KindBreaker {
			return nil
		}
		return Raise(ctx, q, mid, cause, "", nil)
	})
	return released, err
}

// InForce reports whether cause still holds the merchant's work at now,
// read where its truth lives. Truth it cannot reach itself is the caller's,
// held: a PSP's credentials unusable (Truth.PSPHeld), a plan owner's key no
// cranker holds (Truth.PlanOwnerUnheld); a trip past its hold is in force
// until it is ended (Truth.EndLapsedTrips).
func InForce(ctx context.Context, q *gen.Queries, mid uuid.UUID, cause Cause, now time.Time, held bool) (bool, error) {
	psp, _ := cause.PSP()
	switch cause.Kind() {
	case KindReadonly, KindLimited, KindRebills, KindDestructive:
		c, err := q.GetMerchantControls(ctx, &mid)
		if err != nil {
			return true, fmt.Errorf("read merchant controls: %w", err)
		}
		switch cause.Kind() {
		case KindReadonly:
			// A copy of the book writes nothing, nor do replicas that disagree.
			return !c.BookArmed || c.ReplicasDisagree != "" || c.Writes == "readonly", nil
		case KindLimited:
			return !c.BookArmed || c.ReplicasDisagree != "" || c.Writes != "full", nil
		case KindRebills:
			return c.RebillsHeld, nil
		}
		return !c.DestructiveArmed, nil
	case KindBreaker:
		open, err := q.ListOpenDestructiveHolds(ctx, []string{cause.ScopeKey()})
		return err != nil || len(open) > 0, err
	case KindPSPCredentials, KindSolanaPlanOwner:
		return held, nil
	case KindPSPUnavailable:
		since, err := q.PSPFailingSince(ctx, gen.PSPFailingSinceParams{MerchantID: mid, PspID: psp})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return true, err
		}
		return since != nil && !since.After(now.Add(-UnavailableAfter)), nil
	case KindPriceUnmapped:
		mapped, err := q.ProviderPriceMapped(ctx, gen.ProviderPriceMappedParams{MerchantID: mid, PspID: psp, Ref: cause.ref()})
		return err != nil || !mapped, err
	case KindCustomerUnlinked:
		linked, err := q.ProviderCustomerLinked(ctx, gen.ProviderCustomerLinkedParams{MerchantID: mid, PspID: psp, Ref: cause.ref()})
		return err != nil || !linked, err
	case KindChargeUnknown:
		known, err := q.ProviderChargeKnown(ctx, gen.ProviderChargeKnownParams{MerchantID: mid, PspID: psp, Ref: cause.ref()})
		return err != nil || !known, err
	case KindSubscriptionUnknown:
		known, err := q.ProviderSubscriptionKnown(ctx, gen.ProviderSubscriptionKnownParams{MerchantID: mid, PspID: psp, Ref: cause.ref()})
		return err != nil || !known, err
	}
	return true, nil
}
