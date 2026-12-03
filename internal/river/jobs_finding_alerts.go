package riverjobs

import (
	"context"
	"fmt"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/modules/alerting/alertjob"
)

const KindFindingAlerts = "openrails.finding_alerts"

// FindingAlertsInterval is the alert sweep's cadence: an episode alerts
// within a minute of its digest window's end.
const FindingAlertsInterval = time.Minute

// findingAlertsPage bounds one sweep; what is left is due the next minute.
const findingAlertsPage = 500

type FindingAlertsArgs struct{}

func (FindingAlertsArgs) Kind() string { return KindFindingAlerts }

func (FindingAlertsArgs) InsertOpts() river.InsertOpts { return periodPass(FindingAlertsInterval) }

// FindingAlertsWorker decides every finding whose alert is due: an open issue
// episode alerts once, naming what it gathered in its digest window.
type FindingAlertsWorker struct {
	WorkerDefaults[FindingAlertsArgs]
	DB    *db.DB
	Clock clockwork.Clock
	// Window is how long an alert gathers once pending; zero is
	// findings.DigestWindow.
	Window time.Duration
}

func (FindingAlertsWorker) Kind() string { return KindFindingAlerts }

func (w FindingAlertsWorker) Work(ctx context.Context, _ *river.Job[FindingAlertsArgs]) error {
	clock := w.Clock
	if clock == nil {
		clock = clockwork.NewRealClock() //openrails:clock default when no clock is supplied
	}
	return SweepFindingAlerts(ctx, w.DB, w.Window, clock.Now().UTC())
}

// SweepFindingAlerts decides the findings whose alert has been pending for
// window (zero: findings.DigestWindow), a page at a time.
func SweepFindingAlerts(ctx context.Context, d *db.DB, window time.Duration, now time.Time) error {
	if window == 0 {
		window = findings.DigestWindow
	}
	due, err := d.GenDirectory().ListDueFindingAlerts(ctx, gen.ListDueFindingAlertsParams{WindowSeconds: window.Seconds(), RowLimit: findingAlertsPage})
	if err != nil {
		return fmt.Errorf("finding alerts: list due: %w", err)
	}
	failed := failures.New("findings")
	for _, row := range due {
		if err := alertjob.SettleDue(ctx, d, row.MerchantID, row.ID, window, now); err != nil {
			failed.Add(row.ID.String(), err)
		}
	}
	return failed.Err()
}
