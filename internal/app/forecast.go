package app

import (
	"github.com/open-rails/openrails/internal/forecast"
	"github.com/open-rails/openrails/internal/proposals"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// Forecaster reads the runtime's merchants' forecasts and pending actions
// through the passes and runner the fleet runs.
func (r *Runtime) Forecaster() *forecast.Forecaster {
	clock := timeutil.FirstClock(r.Clock)
	return &forecast.Forecaster{DB: r.DB, Dunning: r.DunningWorker(clock), Money: r.MoneyService, Lifecycle: r.SubscriptionLifecycleService,
		Runner: r.IntentRunner(), Messages: r.Messages, Proposals: proposals.New(r.DB, r.Config, r.Clock, r.DestructiveAdmissions), Clock: clock, Log: r.Log}
}
