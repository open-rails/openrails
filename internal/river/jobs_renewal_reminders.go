package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

const (
	KindRenewalReminders  = "openrails.renewal_reminders"
	renewalRemindersBatch = 200
)

// RenewalRemindersWorker scans active, verified, renewing subscriptions whose
// next renewal enters their applicable reminder window (annual-or-longer
// subscriptions by default at 30 days; shorter terms when enabled by the
// merchant's messages document) and records one subscription_renewal_upcoming
// fact per (subscription, period_ends_at).
type RenewalRemindersWorker struct {
	DB        *db.DB
	Merchants func() *merchants.Service
	Clock     clockwork.Clock
	Log       *slog.Logger
}

func (w RenewalRemindersWorker) Pass(ctx context.Context) error {
	now := workerNow(w.Clock)
	lc := subscriptions.NewSubscriptionLifecycleService(w.DB, nil, nil, nil, nil, w.Clock)
	maxHorizon := now.Add(time.Duration(subscriptions.MaxRenewalReminderLeadDays) * 24 * time.Hour)
	var errs error
	after := uuid.Nil
	for {
		page, err := w.DB.GenDirectory().ListRenewalReminderMerchants(ctx, gen.ListRenewalReminderMerchantsParams{
			Now:             now,
			Horizon:         maxHorizon,
			AfterMerchantID: after,
			MerchantLimit:   renewalRemindersBatch,
		})
		if err != nil {
			return errors.Join(errs, fmt.Errorf("renewal reminders: list merchants: %w", err))
		}
		for _, mid := range page {
			if err := ctx.Err(); err != nil {
				return errors.Join(errs, err)
			}
			errs = errors.Join(errs, w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "renewal reminders", func(ctx context.Context) error {
				return w.remindMerchant(ctx, lc, mid, now)
			}))
		}
		if len(page) < renewalRemindersBatch {
			return errs
		}
		after = page[len(page)-1]
	}
}

func (w RenewalRemindersWorker) merchantMessages(ctx context.Context, mid billing.MerchantID) (billing.MessageSettings, error) {
	if w.Merchants != nil {
		if svc := w.Merchants(); svc != nil {
			return svc.MerchantMessages(ctx, mid)
		}
	}
	return merchantconfig.NewStore(w.DB).Messages(ctx)
}

func (w RenewalRemindersWorker) remindMerchant(ctx context.Context, lc *subscriptions.SubscriptionLifecycleService, mid uuid.UUID, now time.Time) error {
	settings, err := w.merchantMessages(ctx, billing.MerchantID(mid))
	if err != nil {
		return fmt.Errorf("renewal reminders: merchant %s settings: %w", mid, err)
	}
	annualLead, generalLead := subscriptions.RenewalReminderPolicy(settings)
	horizonLead := max(annualLead, generalLead)
	if horizonLead <= 0 {
		return nil
	}
	horizon := now.Add(horizonLead)
	after := uuid.Nil
	for {
		ids, err := w.DB.Gen(ctx).ListUpcomingRenewalCandidates(ctx, gen.ListUpcomingRenewalCandidatesParams{
			MerchantID: mid,
			Now:        now,
			Horizon:    horizon,
			AfterID:    after,
			RowLimit:   renewalRemindersBatch,
		})
		if err != nil {
			return fmt.Errorf("renewal reminders: list candidates: %w", err)
		}
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := lc.RemindUpcomingRenewal(ctx, w.DB.NewWithPgxTx(tx), id, now, annualLead, generalLead)
				return err
			}); err != nil {
				return fmt.Errorf("renewal reminders: %s: %w", id, err)
			}
		}
		if len(ids) < renewalRemindersBatch {
			return nil
		}
		after = ids[len(ids)-1]
	}
}
