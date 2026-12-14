package reconcile

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// Fetchers and probers are built per merchant (MerchantFetcherBuilder): armed
// PSPs and the secret store are the only credential source.

// NewEngine assembles a DB-backed engine over the given fetchers. cancels
// queues the provider cancel of a terminal decision; every pull (worker or
// CLI) supplies the system-origin scheduler. The caller supplies a
// merchant-scoped context at Run time.
func NewEngine(d *db.DB, cfg *billing.Config, contacts identity.Directory, fetchers map[Provider]RailFetcher, cancels subscriptions.ProviderCancelScheduler) *Engine {
	lc := subscriptions.NewSubscriptionLifecycleService(d, nil, nil, nil, nil)
	lc.SetConfig(cfg)
	if cancels != nil {
		lc.SetProviderCancelScheduler(cancels)
	}
	e := &Engine{
		Fetchers: fetchers,
		Store:    &PGStore{DB: d},
		Local:    &PGLocalStateLoader{DB: d, Contacts: contacts},
		Writer:   &PGLocalWriter{DB: d},
		// Subscription transitions route through ReprojectAndSync.
		Lifecycle: lc,
		// Evidence-staleness floor, read per run from the destructive policy.
		Policy: destructive.New(d),
		// Enforced subscription changes retain a maintenance record.
		Runs: &PGDestructiveRunRecorder{DB: d},
		Log:  d.Log,
	}
	return e
}
