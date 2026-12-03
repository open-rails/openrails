package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/logx"
)

// PreviewPriceMigration is what CreatePriceMigration would do, writing
// nothing.
func (s *Service) PreviewPriceMigration(ctx context.Context, p billing.CreatePriceMigrationParams) (*billing.PriceMigrationPreview, error) {
	if s.rt.PriceMigrationService == nil {
		return nil, errors.New("price migration service unavailable")
	}
	return s.rt.PriceMigrationService.Preview(ctx, p)
}

// CreatePriceMigration records the migration's rule with the job that tells
// its subscribers, then, outliving the caller, archives its sources as
// ordinary catalog edits and queues the pushes due now. An archive that
// fails is a warning on the migration, never a refusal. Repeating the
// request answers the same migration.
func (s *Service) CreatePriceMigration(ctx context.Context, p billing.CreatePriceMigrationParams) (*billing.PriceMigration, error) {
	migrations := s.rt.PriceMigrationService
	if migrations == nil {
		return nil, errors.New("price migration service unavailable")
	}
	pending, err := migrations.Create(ctx, p)
	if err != nil {
		return nil, err
	}
	ctx = context.WithoutCancel(ctx)
	var warnings []string
	for _, id := range pending.Archive {
		if _, err := s.UpdatePrice(ctx, id, billing.UpdatePriceParams{Archived: catalog.Value(true)}); err != nil {
			warnings = append(warnings, fmt.Sprintf("price %s is still on sale: archiving it failed (%v); archive it, then migrate its new subscribers", id, err))
		}
	}
	id := pending.Migration.ID
	if err := migrations.PushDue(ctx, id); err != nil {
		// The billing pass queues them.
		migrations.Log.WarnContext(ctx, "price migration: queueing pushes failed", logx.Err(err), "price_migration_id", id.UUID())
	}
	migration, err := migrations.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	migration.Warnings = append(migration.Warnings, warnings...)
	return migration, nil
}
