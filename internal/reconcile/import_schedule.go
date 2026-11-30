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
func ResolveImportedSchedule(ctx context.Context, d *db.DB, merchantID, subscriptionID uuid.UUID, scheduleID string, now time.Time) error {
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
	n, err := q.ResolveImportedSchedule(ctx, gen.ResolveImportedScheduleParams{MerchantID: merchantID, ID: subscriptionID, RailSubscriptionID: scheduleID})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotAwaitingSchedule
	}
	if err := q.SetImportScheduleResolved(ctx, gen.SetImportScheduleResolvedParams{MerchantID: merchantID, ObjectID: subscriptionID, ProviderRef: scheduleID}); err != nil {
		return err
	}
	if rec.State == string(billing.PSPImportUnresolved) {
		if _, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: merchantID, FindingType: FindingImportUnreadable,
			SubjectKey: "subscription:" + subscriptionID.String()}); err != nil {
			return err
		}
	}
	return QueueImportReads(ctx, d, merchantID, []uuid.UUID{subscriptionID}, now)
}
