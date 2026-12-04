package service

import (
	"context"
	"fmt"

	"github.com/open-rails/openrails/internal/catalogrev"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// Arrears seams: meters and exposure-freshness sweeps.

// Usage collection methods, as money's.
const (
	CollectionChargeAutomatically = ledger.CollectionChargeAutomatically
	CollectionSendInvoice         = ledger.CollectionSendInvoice
)

func (s *Service) ensureUsageMeter(ctx context.Context, spec catalogrules.Meter, checkPrice bool) error {
	ctx, release, pinErr := s.pin(ctx)
	if pinErr != nil {
		return pinErr
	}
	defer release()

	if s == nil || s.rt == nil {
		return fmt.Errorf("service not initialized")
	}
	return ledger.NewService(s.catalogDatabase(), s.moneyService().CanCollectUsage).EnsureUsageMeter(ctx, spec, checkPrice, catalogrev.Write)
}

// SetUsageMeter declares a meter at its expected definition revision.
func (s *Service) SetUsageMeter(ctx context.Context, spec catalogrules.Meter, expectedRevision *int64) error {
	_, err := catalogCommand(ctx, s, "meter/"+spec.Key, spec, "", meterEditPlan(spec, expectedRevision), func(ctx context.Context, s *Service) (struct{}, error) {
		return catalogMutation(ctx, s, func(ctx context.Context, scoped *Service) (struct{}, error) {
			if err := scoped.expectCatalogRevision(meterObject(spec.Key), expectedRevision); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, scoped.ensureUsageMeter(ctx, spec, true)
		})
	})
	return err
}
