package nmi

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/railresolve"
)

// NMIClientResolver arms the store-scoped NMI client for one merchant write
// (rebills, deletes, refunds, collection reads). ok=false with nil err = the
// merchant declares no NMI account; err = declared but not armable (fail
// closed, never a boot-plane fallback).
type NMIClientResolver interface {
	ResolveNMIClient(ctx context.Context, merchantID uuid.UUID, stampedAccountID *uuid.UUID) (*nmiint.NMIClient, bool, error)
}

// NMIArmer is the store-armed NMIClientResolver: per merchant, at decision
// time, from the armed rail state. Nothing is cached, so a rotated credential
// takes effect on the next call. MerchantsFn is late-bound.
type NMIArmer struct {
	DB          *db.DB
	MerchantsFn func() *merchants.Service
	// Factory, when set, is the runtime's shared NMI factory (it carries the
	// runtime's seams); otherwise a default factory is used.
	Factory *NMIFactory
	Log     *slog.Logger
}

var _ NMIClientResolver = (*NMIArmer)(nil)

func (a *NMIArmer) scopeResolver() *railresolve.ScopeResolver {
	if a == nil {
		return nil
	}
	return &railresolve.ScopeResolver{DB: a.DB, MerchantsFn: a.MerchantsFn}
}

func (a *NMIArmer) merchants() *merchants.Service {
	if a == nil || a.MerchantsFn == nil {
		return nil
	}
	return a.MerchantsFn()
}

// ResolveNMIClient arms the client for the stamped provenance account when
// present (archived stays chargeable for existing obligations), else the
// merchant's NMI pull scope.
func (a *NMIArmer) ResolveNMIClient(ctx context.Context, merchantID uuid.UUID, stampedAccountID *uuid.UUID) (*nmiint.NMIClient, bool, error) {
	svc := a.merchants()
	if svc == nil || a.DB == nil {
		return nil, false, nil
	}
	mid := billing.MerchantID(merchantID)
	scope, ok, err := a.ResolveScope(ctx, mid, string(models.RailNMI), stampedAccountID)
	if err != nil || !ok {
		return nil, false, err
	}
	client, err := a.NMIClient(ctx, mid, scope)
	if err != nil {
		return nil, false, err
	}
	return client, true, nil
}

// ResolveScope delegates to railresolve.ScopeResolver.
func (a *NMIArmer) ResolveScope(ctx context.Context, mid billing.MerchantID, rail string, stamped *uuid.UUID) (merchants.PSPScope, bool, error) {
	return a.scopeResolver().ResolveScope(ctx, mid, rail, stamped)
}

// NMIClient builds the store-armed client for scope through the one factory.
func (a *NMIArmer) NMIClient(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope) (*nmiint.NMIClient, error) {
	svc := a.merchants()
	if svc == nil {
		return nil, errors.New("merchant credential store is not armed")
	}
	return a.factory().Client(ctx, svc.Secrets(), mid, scope)
}

func (a *NMIArmer) factory() *NMIFactory {
	if a.Factory != nil {
		return a.Factory
	}
	return &NMIFactory{Log: a.Log}
}

// Secret loads one scoped secret honouring the PSP row's rotation floor.
func (a *NMIArmer) Secret(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, key string) (string, bool, error) {
	return a.scopeResolver().Secret(ctx, mid, scope, key)
}

// RequireSecret is Secret plus the fail-closed contract.
func (a *NMIArmer) RequireSecret(ctx context.Context, mid billing.MerchantID, scope merchants.PSPScope, key string) (string, error) {
	return a.scopeResolver().RequireSecret(ctx, mid, scope, key)
}
