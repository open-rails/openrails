package holds

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
)

// Truth reads what this package cannot read itself.
type Truth struct {
	// PSPHeld reports whether a PSP's credentials still cannot be used:
	// missing, unreadable or refused by its posture.
	PSPHeld func(ctx context.Context, merchantID, psp uuid.UUID) (bool, error)
	// PlanOwnerUnheld reports whether no listed Solana cranker holds a plan
	// owner's key.
	PlanOwnerUnheld func(ctx context.Context, owner string) (bool, error)
}

// recheckPage is one page of the open holds.
const recheckPage = 200

// Recheck resolves the open holds that cleared by themselves, which releases
// what they held: a breaker trip past its expiry ends; a hold opened when it
// parked work (a control, a PSP's credentials or availability, a Solana plan's
// owner) resolves once its truth no longer holds, or nothing waits on it any
// longer (its work canceled, superseded or expired). A person's hold, a stale
// PSP's and the replicas' resolve where they are watched. Its cost is the
// open holds, never the work they hold. A hold whose truth cannot be read
// stays: no evidence, no release.
func (t Truth) Recheck(ctx context.Context, d *db.DB, now time.Time) (resolved int, err error) {
	types, _ := incidents.Holding()
	var errs []error
	after := uuid.Nil
	for {
		page, err := d.GenDirectory().ListOpenHoldingIncidents(ctx, gen.ListOpenHoldingIncidentsParams{Types: types, AfterID: after, RowLimit: recheckPage})
		if err != nil {
			return resolved, errors.Join(append(errs, fmt.Errorf("open holds: %w", err))...)
		}
		for _, f := range page {
			ok, err := t.recheck(ctx, d, f, now)
			if ok {
				resolved++
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("incident %s (%s): %w", f.ID, f.Type, err))
			}
		}
		if len(page) < recheckPage {
			return resolved, errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

func (t Truth) recheck(ctx context.Context, d *db.DB, f gen.BillingIncident, now time.Time) (bool, error) {
	switch f.Type {
	case incidents.HoldBreaker:
		if f.ExpiresAt == nil || now.Before(*f.ExpiresAt) {
			return false, nil
		}
		return true, EndTrip(ctx, d.GenDirectory(), f)
	case incidents.HoldErasures, incidents.PSPStale, incidents.ReplicasDisagree:
		return false, nil
	}
	if f.MerchantID == nil {
		return false, nil
	}
	mid := *f.MerchantID
	ctx = merchant.WithID(ctx, billing.MerchantID(mid))
	in, err := t.inForce(ctx, d, f, now)
	if err != nil {
		return false, err
	}
	resolved := false
	err = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		reason := "its cause cleared"
		if in {
			own := incidents.DefaultKey(incidents.Incident{Merchant: mid, PSP: f.PspID, Subject: f.Subject})
			waiting, err := q.HoldHasWork(ctx, gen.HoldHasWorkParams{IncidentID: f.ID, OwnKey: own})
			if err != nil || waiting {
				return err
			}
			reason = "nothing waits on it"
		}
		_, err := incidents.Close(ctx, q, mid, f.ID, incidents.StateResolved, "", reason)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		resolved = true
		if f.Type == incidents.HoldControls && !in {
			// Its control changed outside OpenRails: what it held is due.
			return controls.QueueDue(ctx, q, mid)
		}
		return nil
	})
	return resolved, err
}

// inForce reports whether a hold opened when it parked work still holds,
// read where its truth lives.
func (t Truth) inForce(ctx context.Context, d *db.DB, f gen.BillingIncident, now time.Time) (bool, error) {
	mid := *f.MerchantID
	switch f.Type {
	case incidents.HoldControls:
		c, err := controls.Load(ctx, d.Gen(ctx), mid)
		if err != nil {
			return true, err
		}
		return c.Holds(f.Subject), nil
	case incidents.HoldPSPCredentials:
		if refusedCredentials(f) || t.PSPHeld == nil || f.PspID == nil {
			return true, nil
		}
		return t.PSPHeld(ctx, mid, *f.PspID)
	case incidents.PSPUnavailable:
		if f.PspID == nil {
			return true, nil
		}
		_, held, err := Unavailable(ctx, d.Gen(ctx), mid, *f.PspID, now)
		return held, err
	case incidents.SolanaPlanOwner:
		if t.PlanOwnerUnheld == nil {
			return true, nil
		}
		return t.PlanOwnerUnheld(ctx, f.Subject)
	}
	return true, nil
}

// Unavailable reports whether the merchant's PSP has not answered for
// UnavailableAfter at now, and since when.
func Unavailable(ctx context.Context, q *gen.Queries, mid, psp uuid.UUID, now time.Time) (time.Time, bool, error) {
	since, err := q.PSPFailingSince(ctx, gen.PSPFailingSinceParams{MerchantID: mid, PspID: psp})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && since == nil {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, true, err
	}
	return *since, !since.After(now.Add(-UnavailableAfter)), nil
}

// EndTrip ends an open breaker trip at its expiry, with no person, in q's
// transaction (its own when q holds none): what it held is released.
func EndTrip(ctx context.Context, q *gen.Queries, f gen.BillingIncident) error {
	merchant := uuid.Nil
	if f.MerchantID != nil {
		merchant = *f.MerchantID
	}
	_, err := incidents.CloseAt(ctx, q, merchant, f.ID, incidents.StateResolved, "", "a day passed since the trip", *f.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}
