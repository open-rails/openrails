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
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/signals"
)

const KindSignalRules = "openrails.signal_rules"

// KindFastSignalRules is the 10-minute short-window signal and deployment
// outage detection pass.
const KindFastSignalRules = "openrails.signal_rules_fast"

// SignalRulesInterval is the rules' cadence: their windows are an hour or
// more.
const SignalRulesInterval = time.Hour

// FastSignalRulesInterval is the fast outage detection cadence for deployment
// rules and short-window per-merchant payment/portal rules.
const FastSignalRulesInterval = 10 * time.Minute

// signalActiveWindow: a merchant whose signals moved this long ago is looked
// at, past the longest window by two passes, so silence is seen once it
// starts and an outage of a pass misses nothing.
const (
	signalActiveWindow     = 26*time.Hour + 2*SignalRulesInterval
	fastSignalActiveWindow = time.Hour + 2*FastSignalRulesInterval
	signalMerchantPage     = 500
)

type SignalRulesArgs struct{}

func (SignalRulesArgs) Kind() string { return KindSignalRules }

func (SignalRulesArgs) InsertOpts() river.InsertOpts { return periodPass(SignalRulesInterval) }

// SignalRulesWorker evaluates the rules for the merchants whose signals
// moved, or with an incident a rule raised still open.
type SignalRulesWorker struct {
	WorkerDefaults[SignalRulesArgs]
	DB    *db.DB
	Clock clockwork.Clock
	// Merchants names each merchant's archived PSPs, which are not evaluated.
	Merchants *merchants.Service
}

func (SignalRulesWorker) Kind() string { return KindSignalRules }

func (w SignalRulesWorker) Work(ctx context.Context, _ *river.Job[SignalRulesArgs]) error {
	now := timeutil.FirstClock(w.Clock).Now()
	failed := apperr.NewTally("merchants")
	after := uuid.Nil
	for {
		page, err := w.DB.GenDirectory().ListSignalMerchants(ctx, gen.ListSignalMerchantsParams{
			AfterMerchantID: after, ActiveSince: now.Add(-signalActiveWindow), Types: signals.Types(), MerchantLimit: signalMerchantPage,
		})
		if err != nil {
			return errors.Join(failed.Err(), fmt.Errorf("signal rules: list merchants: %w", err))
		}
		for _, mid := range page {
			// A readonly merchant's are evaluated too: rules write nothing to a
			// provider, and a new merchant's webhooks are set up while it is.
			if err := w.DB.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
				archived, err := w.archived(ctx, billing.MerchantID(mid))
				if err != nil {
					return err
				}
				return signals.Evaluate(ctx, w.DB, mid, now, archived)
			}); err != nil {
				failed.Add(mid.String(), fmt.Errorf("signal rules: %w", err))
			}
		}
		if len(page) < signalMerchantPage {
			return failed.Err()
		}
		after = page[len(page)-1]
	}
}

// archived is the merchant's archived PSPs.
func (w SignalRulesWorker) archived(ctx context.Context, mid billing.MerchantID) (map[uuid.UUID]bool, error) {
	return archivedPSPs(ctx, w.Merchants, mid)
}

type FastSignalRulesArgs struct{}

func (FastSignalRulesArgs) Kind() string { return KindFastSignalRules }

func (FastSignalRulesArgs) InsertOpts() river.InsertOpts {
	return periodPass(FastSignalRulesInterval)
}

// FastSignalRulesWorker evaluates cross-merchant deployment payment and portal
// outage rules plus short-window per-merchant rules (system_errors and
// portal_client_failures) every 10 minutes.
type FastSignalRulesWorker struct {
	WorkerDefaults[FastSignalRulesArgs]
	DB        *db.DB
	Clock     clockwork.Clock
	Merchants *merchants.Service
}

func (FastSignalRulesWorker) Kind() string { return KindFastSignalRules }

func (w FastSignalRulesWorker) Work(ctx context.Context, _ *river.Job[FastSignalRulesArgs]) error {
	now := timeutil.FirstClock(w.Clock).Now()
	failed := apperr.NewTally("signal_rules_fast")
	if err := signals.EvaluateDeployment(ctx, w.DB, now); err != nil {
		failed.Add("deployment", fmt.Errorf("deployment signal rules: %w", err))
	}
	after := uuid.Nil
	for {
		page, err := w.DB.GenDirectory().ListSignalMerchants(ctx, gen.ListSignalMerchantsParams{
			AfterMerchantID: after, ActiveSince: now.Add(-fastSignalActiveWindow), Types: signals.FastTypes(), MerchantLimit: signalMerchantPage,
		})
		if err != nil {
			return errors.Join(failed.Err(), fmt.Errorf("fast signal rules: list merchants: %w", err))
		}
		for _, mid := range page {
			if err := w.DB.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
				archived, err := archivedPSPs(ctx, w.Merchants, billing.MerchantID(mid))
				if err != nil {
					return err
				}
				return signals.EvaluateFast(ctx, w.DB, mid, now, archived)
			}); err != nil {
				failed.Add(mid.String(), fmt.Errorf("fast signal rules: %w", err))
			}
		}
		if len(page) < signalMerchantPage {
			return failed.Err()
		}
		after = page[len(page)-1]
	}
}

func archivedPSPs(ctx context.Context, svc *merchants.Service, mid billing.MerchantID) (map[uuid.UUID]bool, error) {
	out := map[uuid.UUID]bool{}
	if svc == nil {
		return out, nil
	}
	scopes, err := svc.PSPScopes(ctx, mid)
	if err != nil {
		return nil, fmt.Errorf("read PSPs: %w", err)
	}
	for _, p := range scopes {
		if p.Archived {
			out[p.ID] = true
		}
	}
	return out, nil
}
