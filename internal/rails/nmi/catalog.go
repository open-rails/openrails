package nmi

import (
	"context"
	"errors"
	"fmt"

	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/rails"
)

// NewCatalogReader constructs a read-only NMI catalog reader for target.
func (r *Rail) NewCatalogReader(ctx context.Context, target rails.PSPTarget) (rails.CatalogReader, error) {
	svc := r.merchants()
	if svc == nil {
		return nil, errors.New("provider catalog: merchant configuration is not wired")
	}
	clients := r.nmiClients()
	if clients == nil {
		return nil, errors.New("provider catalog: nmi clients are not wired")
	}
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return nil, err
	}
	client, err := clients.Client(ctx, svc.Secrets(), target.MerchantID, scope)
	if err != nil {
		return nil, err
	}
	client.ReadOnly = true
	return catalogReader{client: client}, nil
}

type catalogReader struct {
	client *nmiint.NMIClient
}

func (r catalogReader) Prices(ctx context.Context) ([]rails.CatalogPrice, error) {
	plans, err := r.client.ListRecurringPlans(ctx)
	if err != nil {
		return nil, fmt.Errorf("nmi plans: %w", err)
	}
	out := make([]rails.CatalogPrice, 0, len(plans))
	for _, p := range plans {
		if price := providercatalog.NMIPlan(p); price.Ref != "" {
			out = append(out, price)
		}
	}
	return out, nil
}

func (r catalogReader) Price(ctx context.Context, ref string) (rails.CatalogPrice, bool, error) {
	plan, found, err := r.client.GetRecurringPlan(ctx, ref)
	if err != nil || !found {
		return rails.CatalogPrice{}, found, err
	}
	p := providercatalog.NMIPlan(plan)
	if p.Ref == "" {
		p.Ref = ref
	}
	return p, true, nil
}
