package app

import (
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/forecast"
	"github.com/open-rails/openrails/internal/proposals"
)

// Forecaster reads the runtime's merchants' forecasts and pending actions
// through the passes and runner the fleet runs.
func (r *Runtime) Forecaster() *forecast.Forecaster {
	clock := r.Clock
	if clock == nil {
		clock = clockwork.NewRealClock()
	}
	return &forecast.Forecaster{DB: r.DB, Dunning: r.DunningWorker(clock), Money: r.MoneyService, Lifecycle: r.SubscriptionLifecycleService,
		Runner: r.IntentRunner(), Messages: r.Messages, Proposals: proposals.New(r.DB, r.Config, r.Clock, r.DestructiveAdmissions), Clock: clock, Log: r.Log}
}
