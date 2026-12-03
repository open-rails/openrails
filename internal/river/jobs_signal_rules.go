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
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/signals"
)

const KindSignalRules = "openrails.signal_rules"

// SignalRulesInterval is the rules' cadence: their windows are an hour or
// more.
const SignalRulesInterval = time.Hour

// signalActiveWindow: a merchant whose signals moved this long ago is looked
// at, past the longest window by two passes, so silence is seen once it
// starts and an outage of a pass misses nothing.
const (
	signalActiveWindow = 26*time.Hour + 2*SignalRulesInterval
	signalMerchantPage = 500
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
}

func (SignalRulesWorker) Kind() string { return KindSignalRules }

func (w SignalRulesWorker) Work(ctx context.Context, _ *river.Job[SignalRulesArgs]) error {
	now := timeutil.FirstClock(w.Clock).Now()
	postures := controls.View{DB: w.DB}
	failed := failures.New("merchants")
	after := uuid.Nil
	for {
		page, err := w.DB.GenDirectory().ListSignalMerchants(ctx, gen.ListSignalMerchantsParams{
			AfterMerchantID: after, ActiveSince: now.Add(-signalActiveWindow), Types: signals.Types(), MerchantLimit: signalMerchantPage,
		})
		if err != nil {
			return errors.Join(failed.Err(), fmt.Errorf("signal rules: list merchants: %w", err))
		}
		for _, mid := range page {
			if err := w.DB.RunInMerchantConn(merchant.WithID(ctx, billing.MerchantID(mid)), func(ctx context.Context) error {
				if postures.Posture(ctx, mid).ReadOnly() {
					return nil
				}
				return signals.Evaluate(ctx, w.DB, mid, now)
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
