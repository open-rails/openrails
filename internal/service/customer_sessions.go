package service

import (
	"context"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/customersessions"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

var errCustomerSessionsUnwired = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "customer sessions unavailable")

func customerSessionCall[T any](s *Service, ctx context.Context, op func(context.Context, *customersessions.Service, billing.MerchantID) (T, error)) (T, error) {
	var zero T
	if s.rt.CustomerSessions == nil {
		return zero, errCustomerSessionsUnwired
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return zero, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return zero, err
	}
	return op(ctx, s.rt.CustomerSessions, mid)
}

// CreateCustomerSession mints a short-lived opaque browser session (csess_)
// for one existing customer.
func (s *Service) CreateCustomerSession(ctx context.Context, params billing.CreateCustomerSessionParams) (*billing.CustomerSession, error) {
	return customerSessionCall(s, ctx, func(ctx context.Context, svc *customersessions.Service, mid billing.MerchantID) (*billing.CustomerSession, error) {
		return svc.Create(ctx, mid, params)
	})
}

// RevokeCustomerSession immediately revokes an active customer session.
func (s *Service) RevokeCustomerSession(ctx context.Context, id billing.CustomerSessionID) (*billing.DeleteResult, error) {
	return customerSessionCall(s, ctx, func(ctx context.Context, svc *customersessions.Service, mid billing.MerchantID) (*billing.DeleteResult, error) {
		return svc.Revoke(ctx, mid, id)
	})
}
