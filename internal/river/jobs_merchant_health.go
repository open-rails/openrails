package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/invariants"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const KindMerchantHealth = "openrails.merchant_health"

// MerchantHealthInterval is the health pass's cadence: a deadline an hour
// late changes nothing.
const MerchantHealthInterval = time.Hour

// Merchants with activity in these windows, or a deadline passed in them,
// are looked at: a lapse or an operation that changed since the pass before
// last, with room for an outage. Engine renewals are held past an allowance
// of at least two hours; operations are stuck past two hours.
const (
	healthActiveWindow = 25 * time.Hour
	heldAllowanceMin   = 2 * time.Hour
	stuckAgeMin        = 2 * time.Hour
	healthMerchantPage = 500
)

type MerchantHealthArgs struct{}

func (MerchantHealthArgs) Kind() string { return KindMerchantHealth }

func (MerchantHealthArgs) InsertOpts() river.InsertOpts { return periodPass(MerchantHealthInterval) }

// MerchantHealthWorker evaluates the health findings (held renewals, the
// unverified backlog, stuck and abandoned provider operations) and timed
// access lapses, only for merchants with activity, an open health finding or
// a passed deadline.
type MerchantHealthWorker struct {
	WorkerDefaults[MerchantHealthArgs]
	DB     *db.DB
	Config *billing.Config
	Clock  clockwork.Clock
}

func (MerchantHealthWorker) Kind() string { return KindMerchantHealth }

func (w MerchantHealthWorker) Work(ctx context.Context, _ *river.Job[MerchantHealthArgs]) error {
	engine := converge.NewConvergeEngine(w.DB, w.Clock)
	now := engine.Now()
	postures := controls.View{DB: w.DB}
	failed := apperr.NewTally("merchants")
	observedAccessEnded := make(map[uuid.UUID]struct{})
	after := uuid.Nil
	healthTypes := append(converge.HealthTypes(), incidents.InvariantViolation)
	for {
		page, err := w.DB.GenDirectory().ListHealthMerchants(ctx, gen.ListHealthMerchantsParams{
			AfterMerchantID: after, ActiveSince: now.Add(-healthActiveWindow), Types: healthTypes,
			HeldBefore: now.Add(-heldAllowanceMin), StuckBefore: now.Add(-stuckAgeMin), LapsedSince: now.Add(-healthActiveWindow),
			RenewalReminderBefore: now.Add(subscriptions.AccessRenewalReminderLead), Now: now,
			MerchantLimit: healthMerchantPage,
		})
		if err != nil {
			return errors.Join(failed.Err(), fmt.Errorf("merchant health: list merchants: %w", err))
		}
		for _, mid := range page {
			id := billing.MerchantID(mid)
			if err := w.DB.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
				if postures.Posture(ctx, mid).ReadOnly() {
					observedAccessEnded[mid] = struct{}{}
					_, err := engine.ObserveAccessEnded(ctx, id)
					return err
				}
				_, healthErr := engine.Health(ctx, id)
				_, invErr := invariants.EvaluateAndTrip(ctx, w.DB, mid, now)
				return errors.Join(healthErr, invErr)
			}); err != nil {
				failed.Add(mid.String(), fmt.Errorf("merchant health: %w", err))
			}
		}
		if len(page) < healthMerchantPage {
			break
		}
		after = page[len(page)-1]
	}
	return errors.Join(
		failed.Err(),
		observeReadOnlyAccessEnded(ctx, w.DB, w.Clock, observedAccessEnded),
		stagePausedEndedNMICancels(ctx, w.DB, now),
		observeStillBilling(ctx, w.DB, w.Clock),
	)
}

// observeReadOnlyAccessEnded runs ObserveAccessEnded for active readonly
// merchants not already visited in the 25h health loop so recently closed
// last-access windows within AccessEndedLookback are still captured and held.
func observeReadOnlyAccessEnded(ctx context.Context, database *db.DB, clock clockwork.Clock, visited map[uuid.UUID]struct{}) error {
	activeIDs, err := database.GenDirectory().ListActiveMerchantIDs(ctx)
	if err != nil {
		return fmt.Errorf("readonly access-ended observe: list active merchants: %w", err)
	}
	engine := converge.NewConvergeEngine(database, clock)
	postures := controls.View{DB: database}
	failed := apperr.NewTally("readonly_access_ended_merchants")
	for _, mid := range activeIDs {
		if _, done := visited[mid]; done {
			continue
		}
		id := billing.MerchantID(mid)
		if err := database.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
			if !postures.Posture(ctx, mid).ReadOnly() {
				return nil
			}
			_, err := engine.ObserveAccessEnded(ctx, id)
			return err
		}); err != nil {
			failed.Add(mid.String(), fmt.Errorf("readonly access-ended observe: %w", err))
		}
	}
	return failed.Err()
}

// stagePausedEndedNMICancels stages idempotent provider_cancel actions for
// already-ended NMI subscriptions whose mirrored provider schedule is paused.
func stagePausedEndedNMICancels(ctx context.Context, database *db.DB, now time.Time) error {
	failed := apperr.NewTally("paused_ended_nmi_merchants")
	after := uuid.Nil
	for {
		page, err := database.GenDirectory().ListPausedEndedNMIMerchants(ctx, gen.ListPausedEndedNMIMerchantsParams{
			AfterMerchantID: after,
			MerchantLimit:   healthMerchantPage,
		})
		if err != nil {
			return errors.Join(failed.Err(), fmt.Errorf("paused-ended nmi cancel: list merchants: %w", err))
		}
		for _, mid := range page {
			id := billing.MerchantID(mid)
			if err := database.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
				_, err := reconcile.StagePausedEndedNMICancels(ctx, database, mid, now)
				return err
			}); err != nil {
				failed.Add(mid.String(), fmt.Errorf("paused-ended nmi cancel: %w", err))
			}
		}
		if len(page) < healthMerchantPage {
			break
		}
		after = page[len(page)-1]
	}
	return failed.Err()
}

// observeStillBilling runs provider-vs-local drift and duplicate-subscription
// observation (duplicate active subscriptions, still-billing canceled
// schedules, provider-ended/paused/absent schedules, unlinked provider
// schedules, terms mismatches, and active subscriptions missing live access)
// for active merchants with open drift incidents or drift candidates, and
// ensures readonly merchants (which skip full Converge) still surface
// duplicate-subscription incidents without mutating PSPs, subscriptions, or
// access.
func observeStillBilling(ctx context.Context, database *db.DB, clock clockwork.Clock) error {
	engine := converge.NewConvergeEngine(database, clock)
	now := engine.Now()
	failed := apperr.NewTally("still_billing_merchants")
	observed := make(map[uuid.UUID]struct{})
	after := uuid.Nil
	for {
		page, err := database.GenDirectory().ListDriftObserveMerchants(ctx, gen.ListDriftObserveMerchantsParams{
			AfterMerchantID: after,
			ActiveSince:     now.Add(-reconcile.StillBillingActiveWindow),
			MerchantLimit:   healthMerchantPage,
		})
		if err != nil {
			return errors.Join(failed.Err(), fmt.Errorf("still-billing observe: list merchants: %w", err))
		}
		for _, mid := range page {
			observed[mid] = struct{}{}
			id := billing.MerchantID(mid)
			if err := database.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
				_, err := engine.ObserveStillBilling(ctx, id)
				return err
			}); err != nil {
				failed.Add(mid.String(), fmt.Errorf("still-billing observe: %w", err))
			}
		}
		if len(page) < healthMerchantPage {
			break
		}
		after = page[len(page)-1]
	}

	// Readonly merchants skip full Converge, so also scan any active readonly
	// merchant not already covered above for duplicate active subscriptions.
	activeIDs, err := database.GenDirectory().ListActiveMerchantIDs(ctx)
	if err != nil {
		return errors.Join(failed.Err(), fmt.Errorf("duplicate-subscription observe: list active merchants: %w", err))
	}
	postures := controls.View{DB: database}
	for _, mid := range activeIDs {
		if _, done := observed[mid]; done {
			continue
		}
		id := billing.MerchantID(mid)
		if err := database.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
			if !postures.Posture(ctx, mid).ReadOnly() {
				return nil
			}
			_, err := engine.ObserveDuplicateSubscriptions(ctx, id)
			return err
		}); err != nil {
			failed.Add(mid.String(), fmt.Errorf("duplicate-subscription observe: %w", err))
		}
	}
	return failed.Err()
}
