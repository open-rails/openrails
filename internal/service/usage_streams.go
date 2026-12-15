package service

import (
	"context"

	"github.com/open-rails/openrails/billing"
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

// IngestRawUsage validates a batch of pure decoupled raw usage telemetry events
// in memory and writes accepted rows directly to ClickHouse raw_usage_events.
// Deliberately does NOT call s.pin(ctx): ZERO PostgreSQL connections, queries,
// transactions, or locks are touched at intake.
func (s *Service) IngestRawUsage(ctx context.Context, params billing.IngestRawUsageParams, allows func(billing.CustomerID) bool) (*billing.IngestRawUsageResult, error) {
	return s.usageSyncer(allows).IngestRaw(ctx, params)
}

// ListUsageRatingFailures returns one page of dead-letter raw usage rating
// failures ordered newest-failed first.
func (s *Service) ListUsageRatingFailures(ctx context.Context, params billing.UsageRatingFailureListParams) (billing.ListPage[billing.UsageRatingFailure], error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return billing.ListPage[billing.UsageRatingFailure]{}, err
	}
	defer release()
	return s.usageSyncer(nil).ListRatingFailures(ctx, params)
}

// AmendUsageEvent replaces mutable fields of an active usage event in an open
// billing period by appending signed compensating events in ClickHouse and an
// immutable audit record in PostgreSQL.
func (s *Service) AmendUsageEvent(ctx context.Context, idempotencyKey, eventID string, params billing.AmendUsageEventParams, allows func(billing.CustomerID) bool) (*billing.UsageEventCorrection, bool, error) {
	key, err := RequireIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, false, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	return s.usageSyncer(allows).AmendEvent(ctx, key, eventID, params)
}

// VoidUsageEvent voids an active usage event in an open billing period by
// appending a compensating -1 event in ClickHouse and an immutable audit
// record in PostgreSQL.
func (s *Service) VoidUsageEvent(ctx context.Context, idempotencyKey, eventID string, params billing.VoidUsageEventParams, allows func(billing.CustomerID) bool) (*billing.UsageEventCorrection, bool, error) {
	key, err := RequireIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, false, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	return s.usageSyncer(allows).VoidEvent(ctx, key, eventID, params)
}

// CreateUsageBackfill submits a batch of historical usage events (dated up to
// 35 days back) into open billing periods, executing synchronously for batches
// up to billing.UsageBackfillSyncLimit or asynchronously via River when larger.
func (s *Service) CreateUsageBackfill(ctx context.Context, idempotencyKey string, params billing.CreateUsageBackfillParams, allows func(billing.CustomerID) bool) (*billing.UsageBackfill, bool, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	return s.usageSyncer(allows).CreateBackfill(ctx, idempotencyKey, params)
}

// GetUsageBackfill returns the status and refusal details of one usage
// backfill job.
func (s *Service) GetUsageBackfill(ctx context.Context, id billing.UsageBackfillID) (*billing.UsageBackfill, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.usageSyncer(nil).GetBackfill(ctx, id)
}

// ApplyUsageBackfill confirms a pending_confirmation closed-period backfill
// after verifying its diff digest, idempotently emitting GAAP credit notes or
// finalized adjustment invoices and committing staged events to ClickHouse.
func (s *Service) ApplyUsageBackfill(ctx context.Context, idempotencyKey string, id billing.UsageBackfillID, params billing.ApplyUsageBackfillParams, allows func(billing.CustomerID) bool) (*billing.UsageBackfill, bool, error) {
	key, err := RequireIdempotencyKey(idempotencyKey)
	if err != nil {
		return nil, false, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	return s.usageSyncer(allows).ApplyBackfill(ctx, key, id, params)
}

// DiscardUsageBackfill explicitly discards a pending_confirmation closed-period
// backfill without touching ClickHouse or issuing invoices/credit notes.
func (s *Service) DiscardUsageBackfill(ctx context.Context, id billing.UsageBackfillID, params billing.DiscardUsageBackfillParams) (*billing.UsageBackfill, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.usageSyncer(nil).DiscardBackfill(ctx, id, params)
}

func (s *Service) usageSyncer(allows func(billing.CustomerID) bool) usagestreams.Syncer {
	return usagestreams.Syncer{DB: s.rt.DB, Ledger: s.ledgerService(), FX: s.rt.FXProvider, Fair: s.rt.UsageSyncGate, Allows: allows, Now: s.now}
}
