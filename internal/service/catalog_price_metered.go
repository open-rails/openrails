package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// meteredTerms validates and canonicalizes a price before it names a version.
func meteredTerms(reg currency.Registry, req billing.CreatePriceParams) (*catalogwire.MeteredPrice, error) {
	if req.FixedPriceTerms != nil || req.Metered == nil {
		return nil, apperr.Invalidf("a metered price requires metered terms")
	}
	for _, key := range []struct{ value, name string }{{req.Key, "price"}, {req.Metered.Meter, "meter"}} {
		if err := syntax.ValidateApplicationKey(strings.TrimSpace(key.value), key.name); err != nil {
			return nil, apperr.Invalidf("%v", err)
		}
	}
	if req.Currency != "" {
		if err := moneyutil.ValidateBalanceCurrency(string(req.Currency)); err != nil {
			return nil, apperr.Invalidf("%v", err)
		}
	}
	raw, err := json.Marshal(req.Metered)
	if err != nil {
		return nil, err
	}
	var terms catalogwire.MeteredPrice
	if err := json.Unmarshal(raw, &terms); err != nil {
		return nil, err
	}
	terms.Meter = strings.TrimSpace(terms.Meter)
	if req.Currency == "" && terms.Pricing.Model != catalogwire.ModelDynamic {
		return nil, apperr.Invalidf("a metered price with amounts names its currency; only a dynamic price charges each usage in its own").WithParam("currency")
	}
	scale := 0
	if req.Currency != "" {
		if u, ok := reg.Lookup(string(req.Currency)); ok {
			scale = u.Decimals
		} else if currency.IsUnitCode(string(req.Currency)) {
			scale = catalogwire.UnitScale
		}
	}
	if err := catalogrules.ValidateUsagePrice("metered price", &terms.Pricing, scale); err != nil {
		return nil, apperr.Invalidf("%v", err)
	}
	if err := catalogrules.ValidateFilter("metered price", &terms.Filter); err != nil {
		return nil, apperr.Invalidf("%v", err)
	}
	if len(terms.Filter) == 0 {
		terms.Filter = nil
	}
	for _, values := range terms.Filter {
		slices.Sort(values)
	}
	return &terms, nil
}

func catalogMeteredPriceRequest(reg currency.Registry, product *billing.Product, key string, decl catalogwire.ApplyPrice, chain []billing.Price, byID map[string]billing.Price) (*billing.Price, billing.CreatePriceParams, error) {
	req := billing.CreatePriceParams{ProductID: product.ID, Key: key, Kind: catalogwire.PriceMetered,
		Currency: catalogwire.Currency(ledger.NormalizeCurrency(string(decl.Currency.Value))), Metered: decl.Metered, Archived: decl.Archived.Value}
	terms, err := meteredTerms(reg, req)
	if err != nil {
		return nil, req, err
	}
	req.Metered = terms
	if decl.ID != "" {
		price, ok := byID[decl.ID]
		if !ok || price.Key != key || !samePriceTerms(price, req) {
			return nil, req, apperr.Invalidf("price id does not select this product/key and terms")
		}
		return &price, req, nil
	}
	for i := range chain {
		if samePriceTerms(chain[i], req) {
			return &chain[i], req, nil
		}
	}
	return nil, req, nil
}

func (s *Service) checkMeteredPrice(ctx context.Context, q *gen.Queries, mid uuid.UUID, req billing.CreatePriceParams) error {
	if s.catalogDatabase().EventStore() == nil {
		return apperr.New(http.StatusConflict, billing.CodeEventStoreRequired, "a metered price requires an event store")
	}
	row, err := q.GetUsageMeterForUpdate(ctx, gen.GetUsageMeterForUpdateParams{MerchantID: mid, MeterKey: req.Metered.Meter})
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.New(http.StatusNotFound, billing.CodeUsageMeterNotFound, "the price's meter does not exist").WithParam("metered.meter")
	}
	if err != nil {
		return err
	}
	if req.Archived {
		return nil
	}
	agg := catalogwire.Aggregation(row.Aggregation)
	if agg == "" {
		agg = catalogwire.AggregationSum
	}
	if err := catalogrules.ValidateMeterPrice("metered price", agg, req.Metered.Pricing); err != nil {
		return apperr.Invalidf("%v", err)
	}
	var dimensions map[string]string
	if err := json.Unmarshal(row.Dimensions, &dimensions); err != nil {
		return err
	}
	if err := catalogrules.ValidateDimensions("metered price", dimensions, req.Metered.Filter, &req.Metered.Pricing); err != nil {
		return apperr.Invalidf("%v", err)
	}
	return nil
}
