package service

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func (s *Service) catalogDatabase() *db.DB {
	if s.catalog.tx != nil {
		return s.catalog.tx
	}
	return s.rt.DB
}

// createPriceWithProduct owns the local product/price transaction. A natural
// product key reuses an existing product without changing labels;
// each explicitly keyed immutable price can be retried concurrently.
func (s *Service) createPriceWithProduct(ctx context.Context, req billing.CreatePriceParams) (*billing.Price, error) {
	if !req.ProductID.IsZero() || req.ProductKey != "" {
		return nil, apperr.Invalidf("product_id, product_key and product_data are mutually exclusive")
	}
	data := *req.ProductData
	data.Key = strings.TrimSpace(data.Key)
	data.DisplayName = strings.TrimSpace(data.DisplayName)
	if data.Key == "" || data.DisplayName == "" {
		return nil, apperr.Invalidf("product_data requires key and display_name")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var out *billing.Price
	err = s.catalogDatabase().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		scoped := *s
		scoped.catalog.tx = s.catalogDatabase().NewWithPgxTx(tx)
		scoped.catalog.localOnly = true
		product, err := scoped.EnsureProduct(ctx, billing.CreateProductParams{Key: data.Key, DisplayName: data.DisplayName, Description: data.Description})
		if err != nil {
			return err
		}
		req.ProductID = product.ID
		req.ProductData = nil
		req.Currency = catalog.Currency(ledger.NormalizeCurrency(string(req.Currency)))
		products, prices, err := scoped.requireCatalogServices()
		if err != nil {
			return err
		}
		model, err := products.GetByID(ctx, product.ID.UUID())
		if err != nil {
			return err
		}
		key, defaulted := resolvePriceKey(model, req)
		if err := lockCatalogKey(ctx, tx, mid, "price-key", key); err != nil {
			return err
		}
		current, err := prices.GetCurrentByKey(ctx, mid.UUID(), model.ID, key)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := defaultKeyCadenceConflict(defaulted, current, req, key); err != nil {
			return err
		}
		reg, err := scoped.registryFor(ctx, string(req.Currency))
		if err != nil {
			return err
		}
		terms := req
		terms.Key = key
		if err := validateCatalogPriceTerms(reg, &terms); err != nil {
			return err
		}
		if current != nil {
			currentReg, err := scoped.registryFor(ctx, current.Currency)
			if err != nil {
				return err
			}
			view, err := current.View(currentReg)
			if err != nil {
				return err
			}
			if !samePriceTerms(view, terms) {
				return ErrCatalogConflict
			}
		}
		stored, err := storedTerms(reg, terms)
		if err != nil {
			return err
		}
		existing, err := prices.FindByTerms(ctx, stored.row(key))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if existing != nil && existing.Archived != req.Archived {
			return ErrCatalogConflict
		}
		out, err = scoped.commandCreatePrice(ctx, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
