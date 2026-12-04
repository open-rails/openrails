package service

import (
	"context"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/admission"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
)

// SyncUsage syncs one gate's stream in one transaction: its events are taken
// and its usage holds are replaced; each view it names is answered once it
// committed. allows is the credential's customer scope.
func (s *Service) SyncUsage(ctx context.Context, params billing.SyncUsageParams, allows func(billing.CustomerID) bool) (*billing.SyncUsageResult, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.usageSyncer(allows).Sync(ctx, params)
}

// CreateUsageEvents takes one batch of usage events in one transaction, all
// of them or none. allows is the credential's customer scope.
func (s *Service) CreateUsageEvents(ctx context.Context, params billing.CreateUsageEventsParams, allows func(billing.CustomerID) bool) (*billing.CreateUsageEventsResult, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.usageSyncer(allows).Create(ctx, params)
}

func (s *Service) usageSyncer(allows func(billing.CustomerID) bool) usagestreams.Syncer {
	adm := admission.NewAdmitter().
		WithFailedUsageCutoff(failedUsageCutoff{s}).
		WithDelinquency(s.delinquencyService())
	return usagestreams.Syncer{DB: s.rt.DB, Ledger: s.ledgerService(), Admitter: adm, FX: s.rt.FXProvider, FailedWindows: s.failedUsageWindows, Allows: allows, Now: s.now}
}
