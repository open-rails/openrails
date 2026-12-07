package providercatalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/blocks"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// position is a catalog list's keyset position.
type position struct {
	Ref string `json:"r"`
}

// Unreadable is a provider that did not answer for its prices: retry.
func Unreadable(psp merchants.PSPScope, err error) error {
	return apperr.New(http.StatusBadGateway, billing.CodeProviderPriceUnreadable, fmt.Sprintf("PSP %s did not answer for its prices; retry: %v", psp.Key, err))
}

// Scope resolves a PSP named by id (psp_…) or key for the merchant in ctx.
func (c *Catalogs) Scope(ctx context.Context, ref string) (merchants.PSPScope, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return merchants.PSPScope{}, err
	}
	psp, err := billing.ParsePSPRef(ref)
	if err != nil {
		psp = billing.PSPRef{Key: strings.TrimSpace(ref)}
	}
	if psp.IsZero() {
		return merchants.PSPScope{}, apperr.Invalidf("psp is required").WithParam("psp")
	}
	if c.Merchants == nil {
		return merchants.PSPScope{}, errors.New("provider catalog: merchant configuration is not wired")
	}
	var scope merchants.PSPScope
	var found bool
	if psp.ID != nil {
		scope, found, err = c.Merchants.PSPScopeByID(ctx, mid, psp.ID.UUID())
	} else {
		scope, found, err = c.Merchants.PSPScopeByKey(ctx, mid, psp.Key)
	}
	if err != nil {
		return scope, err
	} else if !found {
		if psp.ID == nil {
			if archived, archErr := c.Merchants.PSPKeyArchived(ctx, mid, psp.Key); archErr == nil && archived {
				return scope, apperr.Invalidf("PSP %q is archived; unarchive it first", psp.Key).WithParam("psp")
			}
		}
		return scope, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, fmt.Sprintf("PSP %s not found", psp)).WithParam("psp")
	}
	return scope, nil
}

// List reads one PSP's prices from the provider now, in ref order, each with
// the live provider price mapping it and its open unmapped finding. Every
// page reads the provider again.
func (c *Catalogs) List(ctx context.Context, p billing.ProviderCatalogListParams) (billing.ListPage[billing.ProviderCatalogPrice], error) {
	var out billing.ListPage[billing.ProviderCatalogPrice]
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	scope, err := c.Scope(ctx, p.PSP)
	if err != nil {
		return out, err
	}
	if scope.Archived {
		return out, apperr.Invalidf("PSP %q is archived; unarchive it first", scope.Key).WithParam("psp")
	}
	limit, err := pagination.Limit(p.PageRequest)
	if err != nil {
		return out, err
	}
	var after position
	if _, err := pagination.Decode(p.Cursor, &after); err != nil {
		return out, err
	}
	reader, err := c.Reader(ctx, scope)
	if errors.Is(err, ErrNoCatalog) {
		return out, apperr.Invalidf("PSP %s is on %s, which has no catalog to read", scope.Key, scope.Rail).WithParam("psp")
	}
	if err != nil {
		return out, Unreadable(scope, err)
	}
	prices, err := reader.Prices(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, Unreadable(scope, err)
	}
	q := c.DB.Gen(ctx)
	bound, err := q.ListPSPBoundRefs(ctx, gen.ListPSPBoundRefsParams{MerchantID: mid.UUID(), PspID: scope.ID})
	if err != nil {
		return out, err
	}
	mapped := map[string]string{}
	for _, b := range bound {
		mapped[b.Ref] = b.PublicID
	}
	open, err := q.ListPSPUnmappedPriceIncidents(ctx, gen.ListPSPUnmappedPriceIncidentsParams{MerchantID: mid.UUID(), PspID: scope.ID})
	if err != nil {
		return out, err
	}
	unmapped := map[string]gen.ListPSPUnmappedPriceIncidentsRow{}
	prefix := string(blocks.PriceUnmapped(scope.ID, ""))
	for _, f := range open {
		if ref, ok := strings.CutPrefix(f.Cause, prefix); ok {
			unmapped[ref] = f
		}
	}
	slices.SortFunc(prices, func(a, b Price) int { return strings.Compare(a.Ref, b.Ref) })
	fetch := int(pagination.Fetch(limit))
	items := make([]billing.ProviderCatalogPrice, 0, min(len(prices), fetch))
	for _, pr := range prices {
		if pr.Ref <= after.Ref {
			continue
		}
		price, isMapped := mapped[pr.Ref]
		if p.Mapped != nil && *p.Mapped != isMapped {
			continue
		}
		item := billing.ProviderCatalogPrice{Ref: pr.Ref, Retired: pr.Retired, Terms: pr.Terms()}
		if pr.ProductRef != "" {
			item.ProductRef = new(pr.ProductRef)
		}
		if pr.Name != "" {
			item.Name = new(pr.Name)
		}
		if isMapped {
			item.Price = new(billing.PriceID(price))
		}
		if f, ok := unmapped[pr.Ref]; ok {
			item.Incident, item.Waiting = new(billing.IncidentID(f.ID)), int(f.Waiting)
		}
		if items = append(items, item); len(items) == fetch {
			break
		}
	}
	return pagination.Cut(items, limit, func(v billing.ProviderCatalogPrice) any { return position{Ref: v.Ref} }), nil
}
