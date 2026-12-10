package riverjobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/delinquency"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const KindDelinquency = "openrails.delinquency"

// DelinquencyWorker announces what time did to customers' delinquency since
// the last passes (delinquency.Pass): a usage invoice fell due, a grace window
// ran out. The state itself is computed by every reader and a change to a
// usage invoice announces its own transition, so the scan is best effort: an
// onset it misses for longer than delinquency.Lookback stays unannounced. It
// moves no money and calls no provider, so it runs with no charger armed and
// under a limited or readonly write posture.
type DelinquencyWorker struct {
	DB    *db.DB
	Clock clockwork.Clock
	Log   *slog.Logger
}

func (w DelinquencyWorker) now() time.Time { return timeutil.FirstClock(w.Clock).Now() }

func (w DelinquencyWorker) Pass(ctx context.Context) error {
	if w.DB == nil {
		return nil
	}
	now := w.now()
	merchants, err := w.DB.GenDirectory().ListOverdueUsageMerchants(ctx, now)
	if err != nil {
		return fmt.Errorf("list merchants owed overdue usage invoices: %w", err)
	}
	failed := apperr.NewTally("delinquency passes")
	for _, id := range merchants {
		failed.Add(id.String(), w.DB.RunInMerchantScope(ctx, billing.MerchantID(id), "delinquency pass", func(ctx context.Context) error {
			return delinquency.Pass(ctx, w.DB, now)
		}))
	}
	return failed.Err()
}
