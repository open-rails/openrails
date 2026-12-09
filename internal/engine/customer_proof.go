package engine

import (
	"context"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/routes"
)

func (e *Engine) ResolveCustomer(ctx context.Context, authority auth.Authenticator, verified auth.Verified) (billing.CustomerProof, error) {
	if err := e.CheckOpen(); err != nil {
		return billing.CustomerProof{}, err
	}
	binding, err := routes.ResolveExistingCustomer(ctx, e.Log, e.App.Runtime, authority, verified)
	if err != nil {
		return billing.CustomerProof{}, err
	}
	if err := e.CheckOpen(); err != nil {
		return billing.CustomerProof{}, err
	}
	return binding, nil
}
