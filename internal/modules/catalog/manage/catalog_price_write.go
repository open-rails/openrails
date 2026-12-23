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
		q := gen.New(tx)
		var historyErr error
		var overlaps catalogOverlaps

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
			if err := s.checkMeteredPrice(ctx, q, tid.UUID(), w.terms.metered, req.Archived); err != nil {
				return err
			}
		}
		if req.Archived && w.terms.metered != nil {
			if st := s.catalog.before[priceObject(product.Key, key)]; st != nil &&
				slices.ContainsFunc(st.schedule, func(window meteredWindow) bool { return window.id == priceID }) {
				current, err := prices.GetByID(ctx, priceID)
				if err != nil {
					return err
				}
				archived := true
				if err := s.editMeteredPrice(ctx, prices, current, UpdatePriceRequest{Archived: &archived}); err != nil {
					return err
				}
				price, err = prices.GetByID(ctx, priceID)
				return err
			}
		}
		if !req.Archived {
			if w.terms.metered != nil {
				if !s.catalog.applying {
					var before []meteredWindow
					if st := s.catalog.before[priceObject(product.Key, key)]; st != nil {
						before = st.schedule
					}
					next := meteredWindow{From: req.EffectiveFrom, Until: req.EffectiveUntil, Currency: req.Currency, Metered: w.terms.metered}
					safe, fresh, err := s.meteredScheduleGuard(ctx, q, tid.UUID(), product.ID, key, before, []meteredWindow{next})
					if err != nil {
						return err
					}
					implicitStart := next.From == nil && next.Until == nil && !fresh
					if implicitStart {
						next.From = &safe
						if len(before) > 0 {
							last := before[len(before)-1]
							if last.Until == nil && sameWindowIdentity(last, meteredWindow{From: last.From, Currency: next.Currency, Metered: next.Metered}) {
								next.From = last.From
							} else if store := s.catalogDatabase().EventStore(); store != nil && last.Until != nil && last.Until.Before(safe) && last.Until.After(s.now()) &&
								last.Metered.Meter == next.Metered.Meter {
								// A just-withdrawn offer can hand off at its existing end
								// if no intake used the intervening gap under the same fence.
								meter, err := q.GetUsageMeterForUpdate(ctx, gen.GetUsageMeterForUpdateParams{MerchantID: tid.UUID(), MeterKey: next.Metered.Meter})
								if err != nil {
									return err
								}
								eventType := meter.EventType
								if eventType == "" {
									eventType = next.Metered.Meter
								}
								used, err := store.UsageExistsBetween(ctx, eventType, *last.Until, safe)
								if err != nil {
									return err
								}
								if !used {
									next.From = last.Until
									safe = *last.Until
								}
							}
						}
						req.EffectiveFrom = next.From
						w.terms.req = req
						priceID = w.terms.id(product.ID, key)
						existing, err := prices.FindByTerms(ctx, w.terms.row(key))
						if err == nil {
							priceID = existing.ID
						} else if !errors.Is(err, pgx.ErrNoRows) {
							return err
						}
					}
					next.id = priceID
					after := meteredCreateWindows(before, next)
					if implicitStart && next.From != nil && len(before) > 0 {
						last := before[len(before)-1]
						if last.Until != nil && last.Until.After(*next.From) && compareWindowStarts(last, next) < 0 {
							after[len(before)-1].Until = next.From
						}
					}
					if err := validateMeteredEdit(before, after, safe, true); err != nil {
						return err
					}
					historyErr = validateMeteredEdit(before, after, safe, fresh)
					if historyErr != nil {
						overlaps, err = readCatalogOverlaps(ctx, q, tid.UUID(), true)
						if err != nil {
							return err
						}
					}
					if err := writeMeteredBounds(ctx, prices, before, after); err != nil {
						return err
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
		if _, err := prices.Revive(ctx, priceID, req.Archived); err != nil {
			return err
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
			if w.terms.metered != nil && !sameTimePtr(existing.EffectiveUntil, req.EffectiveUntil) {
				if err := prices.SetEffectiveUntil(ctx, priceID, req.EffectiveUntil); err != nil {
					if db.IsUniqueViolation(err) || db.IsExclusionViolation(err) {
						return priceConflict(err, product.Key, key, w)
					}
					return err
				}
				existing.EffectiveUntil = req.EffectiveUntil
			}
			if existing.Archived != req.Archived {
				if err := prices.SetArchived(ctx, priceID, req.Archived); err != nil {
					if db.IsUniqueViolation(err) || db.IsExclusionViolation(err) {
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

		if historyErr != nil {
			if err := overlaps.refuseNew(ctx, q, tid.UUID()); err != nil {
				return err
			}
		}
		return historyErr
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
