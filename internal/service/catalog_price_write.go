package service

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/catalogrev"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// priceWrite is one price version to store: its terms, the id they take, and
// its bindings (a provider price's provider object, or one of ours' Solana
// plan).
type priceWrite struct {
	req                   billing.CreatePriceParams
	product               *models.Product
	id                    uuid.UUID
	links                 map[string]map[string]string
	providerOwned         bool
	providerPSPID         *uuid.UUID
	providerSnapshot      map[string]string
	providerMonths        *int
	providerAccessDefault bool
}

// writeCatalogPrice atomically moves the key, writes the immutable financial
// row, and records its movement. Provider reads completed before entry.
// Nested calls reuse the existing transaction through a savepoint.
func (s *Service) writeCatalogPrice(ctx context.Context, w priceWrite) (*models.Price, error) {
	req, product, priceID := w.req, w.product, w.id
	if req.FixedPriceTerms != nil && !w.providerOwned {
		w.providerMonths = req.BillingIntervalMonths
	}
	var price *models.Price
	err := s.catalogDatabase().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		prices := catalog.NewPriceService(s.catalogDatabase().NewWithPgxTx(tx))
		tid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		now := s.now()

		// A key names at most one non-archived row per product (prices_key_key),
		// so the row holding it is archived first, never after. Same key with new
		// terms archives the displaced row, then creates or reactivates the terms'
		// deterministic row: flip-flopping between two amounts keeps two rows. A
		// price created archived never claims the key.
		key, defaulted := resolvePriceKey(product, req)
		if err := lockCatalogKey(ctx, tx, tid, "product", product.Key); err != nil {
			return err
		}
		if err := lockCatalogKey(ctx, tx, tid, "price-key", key); err != nil {
			return err
		}
		chain, err := prices.ListChainByKey(ctx, tid.UUID(), product.ID, key)
		if err != nil {
			return err
		}
		if len(chain) > 0 && chain[0].Kind() != req.Kind {
			return priceConflict(nil, product.Key, key, w)
		}
		if req.Metered != nil {
			if err := s.checkMeteredPrice(ctx, gen.New(tx), tid.UUID(), req); err != nil {
				return err
			}
		}
		if !req.Archived {
			displaced, dErr := prices.GetCurrentByKey(ctx, tid.UUID(), product.ID, key)
			if dErr != nil && !errors.Is(dErr, pgx.ErrNoRows) {
				return fmt.Errorf("resolve current holder of price key %q: %w", key, dErr)
			}
			if displaced != nil && displaced.ProductID != product.ID {
				return priceConflict(nil, product.Key, key, w)
			}
			if err := defaultKeyCadenceConflict(defaulted, displaced, req, key); err != nil {
				return err
			}
			if displaced != nil && displaced.ID != priceID {
				if err := prices.SetArchived(ctx, displaced.ID, true); err != nil {
					return fmt.Errorf("archive displaced price %s for key %q: %w", displaced.ID, key, err)
				}
			}
		}

		// The id is the terms': a deleted price of these terms revives.
		revived, err := gen.New(tx).RevivePrice(ctx, gen.RevivePriceParams{MerchantID: tid.UUID(), ID: priceID, Archived: req.Archived})
		if err != nil {
			return fmt.Errorf("revive price %s: %w", priceID, err)
		}
		if revived > 0 {
			if err := catalogrev.Authored(ctx, gen.New(tx), tid.UUID()); err != nil {
				return err
			}
		}
		existing, existErr := prices.GetByID(ctx, priceID)
		if existErr != nil && !errors.Is(existErr, pgx.ErrNoRows) {
			return existErr
		}
		reactivating := existErr == nil

		if reactivating {
			if existing.ProviderOwned != w.providerOwned {
				return priceConflict(nil, product.Key, key, w)
			}
			if existing.Archived != req.Archived {
				if err := prices.SetArchived(ctx, priceID, req.Archived); err != nil {
					if db.IsUniqueViolation(err) {
						return priceConflict(err, product.Key, key, w)
					}
					return fmt.Errorf("reactivate price %s: %w", priceID, err)
				}
			}
			if req.FixedPriceTerms != nil && !w.providerOwned && !slices.Equal(existing.SellVia, req.SellVia) {
				if err := prices.SetSellVia(ctx, priceID, req.SellVia); err != nil {
					return err
				}
				existing.SellVia = req.SellVia
			}

			existing.Archived = req.Archived
			price = existing
		} else {
			price = &models.Price{
				ID:            priceID,
				MerchantID:    tid.UUID(),
				ProductID:     req.ProductID.UUID(),
				Archived:      req.Archived,
				Currency:      string(req.Currency),
				Metered:       req.Metered,
				PSPLinks:      w.links,
				ProviderOwned: w.providerOwned,
				ProviderPSPID: w.providerPSPID, ProviderSnapshot: w.providerSnapshot, BillingIntervalMonths: w.providerMonths, ProviderAccessDefault: w.providerAccessDefault,
				Key: key, CreatedAt: now, UpdatedAt: now,
			}
			if fixed := req.FixedPriceTerms; fixed != nil {
				var unitAmount int64
				if fixed.UnitAmount != "" {
					reg, err := s.currencyRegistry(ctx)
					if err != nil {
						return err
					}
					unitAmount, err = moneyutil.ParseWireIn(reg, string(req.Currency), fixed.UnitAmount)
					if err != nil {
						return apperr.Invalidf("unit_amount: %v", err).WithParam("unit_amount")
					}
				}
				price.Amount, price.CustomerAmount, price.Quantity = unitAmount, fixed.CustomerAmount, fixed.Quantity
				price.AccessDurationHours, price.BillingIntervalHours = fixed.AccessDurationHours, fixed.BillingIntervalHours
				price.SellVia = fixed.SellVia
			}
			if err := prices.Create(ctx, price); err != nil {
				if db.IsUniqueViolation(err) {
					return priceConflict(err, product.Key, key, w)
				}
				return err
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	return price, nil
}

// Every catalog creation path locks the product before a price lookup key.
func lockCatalogKey(ctx context.Context, tx pgx.Tx, mid billing.MerchantID, kind, key string) error {
	return gen.New(tx).LockCatalogKey(ctx, "catalog-"+kind+":"+mid.String()+":"+key)
}
