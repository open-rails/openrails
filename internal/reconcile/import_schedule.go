package reconcile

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
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

var (
	// ErrNotAwaitingSchedule: the subscription is no import's waiting for its
	// schedule (resolved already, or never named by a charge).
	ErrNotAwaitingSchedule = errors.New("subscription is not awaiting its schedule")
	// ErrScheduleHeld: another subscription holds the schedule.
	ErrScheduleHeld = errors.New("another subscription holds the schedule")
)

// ResolveImportedSchedule gives a subscription a book named only by one of
// its charges the provider schedule a read found that charge billed. Its
// status, access and end are unchanged; its import record names the schedule,
// so later books map onto it by source id, and a read of it is queued. Call
// it in the read's transaction; a read that finds no schedule calls
// ImportUnreadable instead.
func ResolveImportedSchedule(ctx context.Context, d *db.DB, reg *rails.Registry, merchantID, subscriptionID uuid.UUID, scheduleID string, now time.Time) error {
	q := d.Gen(ctx)
	rec, err := q.GetImportRecordOf(ctx, gen.GetImportRecordOfParams{MerchantID: merchantID, ObjectID: subscriptionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotAwaitingSchedule
	} else if err != nil {
		return err
	}
	if rec.State != string(billing.PSPImportAwaitingSchedule) && rec.State != string(billing.PSPImportUnresolved) {
		return ErrNotAwaitingSchedule
	}
	subs, err := q.ListSubscriptionsByIDs(ctx, gen.ListSubscriptionsByIDsParams{MerchantID: merchantID, Ids: []uuid.UUID{subscriptionID}})
	if err != nil {
		return err
	}
	if len(subs) != 1 || subs[0].RailSubscriptionID != nil {
		return ErrNotAwaitingSchedule
	}
	holders, err := q.ListSubscriptionsByPSPSubIDs(ctx, gen.ListSubscriptionsByPSPSubIDsParams{MerchantID: merchantID,
		PspIds: []uuid.UUID{subs[0].PspID}, Rails: []string{subs[0].Rail}, Refs: []string{scheduleID}})
	if err != nil {
		return err
	}
	if len(holders) > 0 {
		return fmt.Errorf("%w: %s", ErrScheduleHeld, billing.SubscriptionID(holders[0].BillingSubscription.ID))
	}
	n, err := subscriptionlog.Write(ctx, q, merchantID, []uuid.UUID{subscriptionID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
		return q.ResolveImportedSchedule(ctx, gen.ResolveImportedScheduleParams{MerchantID: merchantID, ID: subscriptionID, RailSubscriptionID: scheduleID})
	})
	if err != nil {
		return err
	}
	if len(n) == 0 {
		return ErrNotAwaitingSchedule
	}
	if err := q.SetImportScheduleResolved(ctx, gen.SetImportScheduleResolvedParams{MerchantID: merchantID, ObjectID: subscriptionID, ProviderRef: scheduleID}); err != nil {
		return err
	}
	_, err = queueImportReads(ctx, d, reg, merchantID, []uuid.UUID{subscriptionID}, now, true)
	return err
}

// Why a charge finds no schedule: one cause each.
const (
	chargeAbsentReason  = "its provider holds no transaction the book names as its charge"
	chargeUnnamedReason = "its provider ties the charge the book names to no schedule"
	scheduleHeldReason  = "the schedule its charge billed is another subscription's"
)

// importCharges is the charge each subscription's book record names while
// the subscription waits for its schedule; one that waits for none is absent.
func importCharges(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, subs []*models.Subscription) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	for _, sub := range subs {
		rec, err := q.GetImportRecordOf(ctx, gen.GetImportRecordOfParams{MerchantID: merchantID, ObjectID: sub.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		} else if err != nil {
			return nil, err
		}
		if rec.ProviderRef != nil && (rec.State == string(billing.PSPImportAwaitingSchedule) || rec.State == string(billing.PSPImportUnresolved)) {
			out[sub.ID] = *rec.ProviderRef
		}
	}
	return out, nil
}

// resolveSchedules gives each subscription named only by a charge the
// schedule its provider ties that charge to (schedules, by charge), which
// queues its read; one whose charge the provider does not hold or ties to no
// schedule, or whose schedule another subscription holds, is
// ImportUnreadable. It stamps, ends and cancels nothing. Each settles in its
// own transaction, which takes it off the queue; one that failed, readErr
// included, answers its error.
func resolveSchedules(ctx context.Context, d *db.DB, reg *rails.Registry, subs []*models.Subscription, charges map[uuid.UUID]string, schedules map[string]string, readErr error, now time.Time) map[uuid.UUID]error {
	out := make(map[uuid.UUID]error, len(subs))
	for _, sub := range subs {
		charge := charges[sub.ID]
		if charge != "" && readErr != nil {
			out[sub.ID] = readErr
			continue
		}
		out[sub.ID] = d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := d.NewWithPgxTx(tx)
			q := txdb.Gen(ctx)
			if err := q.DeletePSPReads(ctx, gen.DeletePSPReadsParams{MerchantID: sub.MerchantID, Ids: []uuid.UUID{sub.ID}}); err != nil {
				return err
			}
			schedule, known := schedules[charge]
			why := chargeAbsentReason
			switch {
			case charge == "":
				return nil // no book charge to find it by
			case known && schedule == "":
				why = chargeUnnamedReason
			case known:
				err := ResolveImportedSchedule(ctx, txdb, reg, sub.MerchantID, sub.ID, schedule, now)
				switch {
				case errors.Is(err, ErrScheduleHeld):
					why = scheduleHeldReason
				case errors.Is(err, ErrNotAwaitingSchedule):
					return nil
				default:
					return err
				}
			}
			return ImportUnreadable(ctx, q, sub.MerchantID, sub.ID, why)
		})
	}
	return out
}
