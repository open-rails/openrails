package app

import (
	"context"
	"fmt"

	riverhelpers "github.com/open-rails/helpers/river"
	"github.com/riverqueue/river"

	riverjobs "github.com/open-rails/openrails/internal/river"
)

// defaultRiverQueues returns the worker limits OpenRails registers for every
// River queue not explicitly overridden by the caller.
func defaultRiverQueues() map[string]int {
	return map[string]int{
		river.QueueDefault:             riverDefaultQueueMaxWorkers,
		riverjobs.QueueBilling:         riverBillingQueueMaxWorkers,
		riverjobs.QueueConverge:        riverConvergeQueueMaxWorkers,
		riverjobs.QueuePSPImport:       riverPSPImportQueueMaxWorkers,
		riverjobs.QueueProviderRefresh: riverProviderRefreshQueueMaxWorkers,
	}
}

// riverJobs is OpenRails' own River composition: its workers, queues and
// periodic jobs, and the binding of its producers to the client. Every
// process on the billing database registers the same set: River's leader
// schedules and rescues from its own registrations.
func (r *Runtime) riverJobs() riverhelpers.Contribution {
	claimed := false
	return riverhelpers.NewContribution("openrails", func(ctx context.Context, cfg *river.Config) error {
		r.riverCompositionMu.Lock()
		if r.riverClosed.Load() || r.riverCompositionFailed {
			r.riverCompositionMu.Unlock()
			return fmt.Errorf("runtime is closed or River composition failed")
		}
		claimed = true
		r.riverCompositionMu.Unlock()
		// Replicas of another version share the queue: a kind this one does
		// not know waits, its attempts untouched, for one that does.
		cfg.FetchOnlyKnownKinds = true
		// River's rescuer returns a crashed job to work once it has run past
		// its timeout and this window.
		if cfg.RescueStuckJobsAfter == 0 {
			cfg.RescueStuckJobsAfter = riverjobs.RescueAfter
		}
		if cfg.Queues == nil {
			cfg.Queues = map[string]river.QueueConfig{}
		}
		for name, count := range defaultRiverQueues() {
			if _, set := cfg.Queues[name]; !set {
				cfg.Queues[name] = river.QueueConfig{MaxWorkers: count}
			}
		}
		if err := r.addBillingWorkersToRegistry(ctx, cfg.Workers); err != nil {
			return err
		}
		cfg.PeriodicJobs = append(cfg.PeriodicJobs, r.buildRiverPeriodicJobs(cfg)...)
		return nil
	}, func(ctx context.Context, binding riverhelpers.Binding) error {
		client := binding.Client
		if err := r.DB.ValidateRiverJobBinding(ctx, binding.Pool, client.Schema()); err != nil {
			return err
		}
		r.riverCompositionMu.Lock()
		defer r.riverCompositionMu.Unlock()
		if r.riverClosed.Load() || r.riverCompositionFailed {
			return fmt.Errorf("runtime closed during River composition")
		}
		r.RiverClient = client
		r.RiverProducer = client
		r.DB.SetRiverJobInserter(client)
		return nil
	}, func() error {
		if !claimed {
			return nil
		}
		r.riverCompositionMu.Lock()
		defer r.riverCompositionMu.Unlock()
		if r.riverClosed.Load() {
			return nil
		}
		r.riverCompositionFailed = true
		r.RiverClient = nil
		r.RiverProducer = r.insertProducer
		if r.insertProducer != nil {
			r.DB.SetRiverJobInserter(r.insertProducer)
		} else {
			r.DB.SetRiverJobInserter(nil)
		}
		return nil
	})
}
