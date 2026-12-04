package service

import (
	"context"
	"fmt"

	"github.com/open-rails/openrails/billing"

	"github.com/open-rails/openrails/internal/modules/ledger"
)

var (
	ErrUsageMeterNotFound = ledger.ErrUsageMeterNotFound
	ErrMeterInUse         = ledger.ErrMeterInUse
	ErrMeterPriceConflict = ledger.ErrMeterPriceConflict
)

// ListUsageMeters returns one page of the merchant's meters, by key.
func (s *Service) ListUsageMeters(ctx context.Context, page billing.PageRequest) (billing.ListPage[billing.Meter], error) {
	ctx, release, pinErr := s.pin(ctx)
	if pinErr != nil {
		return billing.ListPage[billing.Meter]{}, pinErr
	}
	defer release()
	if s == nil || s.rt == nil {
		return billing.ListPage[billing.Meter]{}, fmt.Errorf("service not initialized")
	}
	return s.ledgerService().ListUsageMeters(ctx, page)
}

// GetUsageMeter returns one merchant meter by its exact key.
func (s *Service) GetUsageMeter(ctx context.Context, meterKey string) (*billing.Meter, error) {
	ctx, release, pinErr := s.pin(ctx)
	if pinErr != nil {
		return nil, pinErr
	}
	defer release()
	if s == nil || s.rt == nil {
		return nil, fmt.Errorf("service not initialized")
	}
	return s.ledgerService().GetUsageMeter(ctx, meterKey)
}
