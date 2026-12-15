package manage

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
)

// priceWrite is one price version to store: its terms, the id they take, and
// its bindings (a provider price's provider object, or one of ours' Solana
// plan).
type priceWrite struct {
	terms                 pricedTerms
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
	req, product, priceID := w.terms.req, w.product, w.id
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
		if w.terms.metered != nil {
			if err := s.checkMeteredPrice(ctx, gen.New(tx), tid.UUID(), w.terms.metered, req.Archived); err != nil {
				return err
			}
		}
		if !req.Archived {
			if w.terms.metered != nil {
				active, aErr := prices.ListActiveByKey(ctx, tid.UUID(), product.ID, key)
				if aErr != nil {
					return fmt.Errorf("resolve active holders of metered price key %q: %w", key, aErr)
				}
				if req.EffectiveFrom != nil {
					// Scheduling a new effective-dated metered version closes any
					// earlier open-ended version at T while keeping it non-archived
					// so usage occurring before T still rates at the prior version.
					for _, displaced := range active {
						if displaced.ID == priceID {
							continue
						}
						if displaced.EffectiveUntil == nil && (displaced.EffectiveFrom == nil || displaced.EffectiveFrom.Before(*req.EffectiveFrom)) {
							if err := prices.SetEffectiveUntil(ctx, displaced.ID, req.EffectiveFrom); err != nil {
								if db.IsUniqueViolation(err) || db.IsExclusionViolation(err) {
									return priceConflict(err, product.Key, key, w)
								}
								return fmt.Errorf("close displaced metered price %s for key %q: %w", displaced.ID, key, err)
							}
						}
					}
				} else {
					for _, displaced := range active {
						if displaced.ID == priceID {
							continue
						}
						if err := prices.SetArchived(ctx, displaced.ID, true); err != nil {
							return fmt.Errorf("archive displaced price %s for key %q: %w", displaced.ID, key, err)
						}
					}
				}
			} else {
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
		}

		// The id is the terms': a deleted price of these terms revives.
		revived, err := gen.New(tx).RevivePrice(ctx, gen.RevivePriceParams{MerchantID: tid.UUID(), ID: priceID, Archived: req.Archived})
		if err != nil {
			return fmt.Errorf("revive price %s: %w", priceID, err)
		}
		if revived > 0 {
			if err := catalog.Authored(ctx, gen.New(tx), tid.UUID()); err != nil {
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
					if db.IsUniqueViolation(err) || db.IsExclusionViolation(err) {
						return priceConflict(err, product.Key, key, w)
					}
					return fmt.Errorf("reactivate price %s: %w", priceID, err)
				}
			}
			if w.terms.metered != nil && !sameTimePtr(existing.EffectiveUntil, req.EffectiveUntil) {
				if err := prices.SetEffectiveUntil(ctx, priceID, req.EffectiveUntil); err != nil {
					if db.IsUniqueViolation(err) || db.IsExclusionViolation(err) {
						return priceConflict(err, product.Key, key, w)
					}
					return err
				}
				existing.EffectiveUntil = req.EffectiveUntil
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
			price = w.terms.row(key)
			price.ID, price.MerchantID, price.PSPLinks, price.CreatedAt, price.UpdatedAt = priceID, tid.UUID(), w.links, now, now
			price.ProviderOwned, price.ProviderPSPID, price.ProviderSnapshot = w.providerOwned, w.providerPSPID, w.providerSnapshot
			price.BillingIntervalMonths, price.ProviderAccessDefault = w.providerMonths, w.providerAccessDefault
			if err := prices.Create(ctx, price); err != nil {
				if db.IsUniqueViolation(err) || db.IsExclusionViolation(err) {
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
