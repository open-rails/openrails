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
}

// Recheck reads each open cause (the distinct blocked_by of the blocked
// operations, one index probe each) where its truth lives: one that cleared
// is released; an operator's still in force has its finding's impact
// refreshed. Its cost is the open causes, never the operations they hold. A
// cause whose truth cannot be read stays: no evidence, no release.
func (t Truth) Recheck(ctx context.Context, d *db.DB, now time.Time) (released int, err error) {
	var afterMerchant uuid.UUID
	afterCause := ""
	var errs []error
	for {
		next, err := d.GenDirectory().NextBlockCause(ctx, gen.NextBlockCauseParams{AfterMerchantID: afterMerchant, AfterCause: afterCause})
		if errors.Is(err, pgx.ErrNoRows) {
			return released, errors.Join(errs...)
		}
		if err != nil {
			return released, errors.Join(append(errs, fmt.Errorf("next open cause: %w", err))...)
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
}

func (t Truth) recheck(ctx context.Context, d *db.DB, mid uuid.UUID, cause Cause, now time.Time) (int, error) {
	ctx = merchant.WithID(ctx, billing.MerchantID(mid))
	if cause.Kind() == KindBreaker && t.EndLapsedTrips != nil {
		if err := t.EndLapsedTrips(ctx, mid, cause.ScopeKey()); err != nil {
			return 0, fmt.Errorf("end lapsed trips: %w", err)
		}
	}
	pspHeld := true
	if psp, ok := cause.PSP(); ok && cause.Kind() == KindPSPCredentials && t.PSPHeld != nil {
		held, err := t.PSPHeld(ctx, mid, psp)
		if err != nil {
			return 0, fmt.Errorf("read the PSP's credentials: %w", err)
		}
		pspHeld = held
	}
	released := 0
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		in, err := InForce(ctx, q, mid, cause, now, pspHeld)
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
		// A trip's finding is its own (raised and closed with its hold).
		if cause.Kind() == KindBreaker {
			return nil
		}
		return Raise(ctx, q, mid, cause, "", nil)
	})
	return released, err
}

// InForce reports whether cause still holds the merchant's work at now,
// read where its truth lives. Truth it cannot reach itself is the caller's:
// pspHeld for a PSP's credentials (Truth.PSPHeld); a trip past its hold is
// in force until it is ended (Truth.EndLapsedTrips).
func InForce(ctx context.Context, q *gen.Queries, mid uuid.UUID, cause Cause, now time.Time, pspHeld bool) (bool, error) {
	psp, _ := cause.PSP()
	switch cause.Kind() {
	case KindWrites, KindRebills, KindDestructive:
		c, err := q.GetMerchantControls(ctx, &mid)
		if err != nil {
			return true, fmt.Errorf("read merchant controls: %w", err)
		}
		switch cause.Kind() {
		case KindWrites:
			// A copy of the book writes nothing.
			return !c.BookArmed || c.Writes != "full", nil
		case KindRebills:
			return c.RebillsHeld, nil
		}
		return !c.DestructiveArmed, nil
	case KindBreaker:
		open, err := q.ListOpenDestructiveHolds(ctx, []string{cause.ScopeKey()})
		return err != nil || len(open) > 0, err
	case KindPSPCredentials:
		return pspHeld, nil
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
	}
	return true, nil
}
