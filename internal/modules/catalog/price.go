package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/normalize"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

type PriceService struct {
	db *db.DB
}

// Database supplies the transaction owner for purchase admission and settlement.
func (s *PriceService) Database() *db.DB { return s.db }

func NewPriceService(db *db.DB) *PriceService {
	return &PriceService{db: db}
}

func (s *PriceService) Create(ctx context.Context, price *models.Price) error {
	if _, err := merchant.Require(ctx); err != nil {
		return err
	}
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		scoped := NewPriceService(s.db.NewWithPgxTx(tx))
		if err := scoped.createRow(ctx, price); err != nil {
			return err
		}
		if price.Metered != nil {
			return nil
		}
		return scoped.UpdatePSPLinks(ctx, price.ID, price.PSPLinks)
	})
}

func (s *PriceService) createRow(ctx context.Context, price *models.Price) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if price.MerchantID != uuid.Nil && price.MerchantID != mid.UUID() {
		return fmt.Errorf("price merchant does not match the authorized merchant")
	}
	price.MerchantID = mid.UUID()
	// The single price INSERT: every price row gets a canonical currency.
	price.Currency = moneyutil.NormalizeCurrency(price.Currency)
	var currency *string
	if price.Currency != "" {
		currency = &price.Currency
	}
	amount := &price.Amount
	var meterKey *string
	var meteredTerms []byte
	if price.Metered != nil {
		amount = nil
		meterKey = &price.Metered.Meter
		meteredTerms, err = json.Marshal(price.Metered.MeteredTerms)
		if err != nil {
			return err
		}
	}
	customAmount, err := models.PointerToJSONB(price.CustomerAmount)
	if err != nil {
		return err
	}
	quantity, err := models.PointerToJSONB(price.Quantity)
	if err != nil {
		return err
	}
	var providerSnapshot []byte
	if price.ProviderSnapshot != nil {
		providerSnapshot, err = json.Marshal(price.ProviderSnapshot)
		if err != nil {
			return err
		}
	}
	q := s.db.Gen(ctx)
	var row gen.BillingPrice
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		if price.IsRecurring() {
			if err := requireRecurringOwnership(ctx, q, price.MerchantID, price.ProductID); err != nil {
				return err
			}
		}
		revision, publicID, ok, err := PriceIdentity(ctx, q, price.MerchantID, price.ProductID, price.Key)
		if err != nil {
			return err
		}
		if !ok {
			return pgx.ErrNoRows
		}
		row, err = q.CreatePrice(ctx, gen.CreatePriceParams{
			Revision:             revision,
			PublicID:             publicID,
			Quantity:             quantity,
			ID:                   price.ID,
			MerchantID:           price.MerchantID,
			ProductID:            price.ProductID,
			Archived:             price.Archived,
			Amount:               amount,
			Currency:             currency,
			Kind:                 string(price.Kind()),
			MeterKey:             meterKey,
			MeteredTerms:         meteredTerms,
			EffectiveFrom:        price.EffectiveFrom,
			EffectiveUntil:       price.EffectiveUntil,
			CustomerAmount:       customAmount,
			AccessDurationHours:  models.IntPtrTo32(price.AccessDurationHours),
			BillingIntervalHours: models.IntPtrTo32(price.BillingIntervalHours),
			Key:                  price.Key,
			ProviderOwned:        price.ProviderOwned,
			ProviderPspID:        price.ProviderPSPID, ProviderSnapshot: providerSnapshot, BillingIntervalMonths: models.IntPtrTo32(price.BillingIntervalMonths), ProviderAccessDefault: price.ProviderAccessDefault,
			SellVia:   normalize.Strings[string](price.SellVia),
			CreatedAt: price.CreatedAt,
			UpdatedAt: price.UpdatedAt,
		})
		if err != nil {
			return err
		}
		return Authored(ctx, q, row.MerchantID)
	})
	if err != nil {
		return err
	}
	price.Revision = row.Revision
	price.PublicID = billing.PriceID(row.PublicID)
	return nil
}

// GetByPublicID resolves a canonical immutable identifier in the bound merchant.
func (s *PriceService) GetByPublicID(ctx context.Context, id billing.PriceID) (*models.Price, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	stored, err := s.db.Gen(ctx).LookupPriceStorageID(ctx, gen.LookupPriceStorageIDParams{MerchantID: mid.UUID(), PublicID: id.String()})
	if err != nil {
		return nil, err
	}
	return s.GetByID(ctx, stored)
}

func (s *PriceService) GetByID(ctx context.Context, id uuid.UUID) (*models.Price, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	row, err := s.db.Gen(ctx).GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: queryMerchant.UUID(), ID: id})
	if err != nil {
		return nil, err
	}
	return s.db.PriceFromGen(ctx, row)
}

// GetWithProductByIDs loads the scoped prices among ids, with their PSP links
// and Product, in constant queries; absent IDs are omitted from the result.
func (s *PriceService) GetWithProductByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*models.Price, error) {
	out := make(map[uuid.UUID]*models.Price, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	queryMerchant, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Gen(ctx).ListPricesWithProductByIDs(ctx, gen.ListPricesWithProductByIDsParams{MerchantID: queryMerchant.UUID(), Ids: ids})
	if err != nil {
		return nil, err
	}
	prices := make([]*models.Price, 0, len(rows))
	for _, row := range rows {
		price, err := models.PriceFromGen(row.BillingPrice)
		if err != nil {
			return nil, err
		}
		if price.Product, err = models.ProductFromGen(row.BillingProduct); err != nil {
			return nil, err
		}
		prices = append(prices, price)
		out[price.ID] = price
	}
	if err := s.db.LoadPricePSPBindings(ctx, prices, nil); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PriceService) pricesFromGen(ctx context.Context, rows []gen.BillingPrice) ([]*models.Price, error) {
	out := make([]*models.Price, 0, len(rows))
	for _, r := range rows {
		p, err := models.PriceFromGen(r)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, s.db.LoadPricePSPBindings(ctx, out, nil)
}

func (s *PriceService) GetByProductID(ctx context.Context, productID uuid.UUID) ([]*models.Price, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	// Archived included; GetActiveByProductID is the non-archived variant.
	rows, err := s.db.Gen(ctx).ListPricesByProduct(ctx, gen.ListPricesByProductParams{MerchantID: queryMerchant.UUID(), ProductID: productID})
	if err != nil {
		return nil, err
	}
	return s.pricesFromGen(ctx, rows)
}

func (s *PriceService) GetActiveByProductID(ctx context.Context, productID uuid.UUID) ([]*models.Price, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	rows, err := s.db.Gen(ctx).ListActivePricesByProductOrdered(ctx, gen.ListActivePricesByProductOrderedParams{MerchantID: queryMerchant.UUID(), ProductID: productID})
	if err != nil {
		return nil, err
	}
	return s.pricesFromGen(ctx, rows)
}

func (s *PriceService) priceWithProduct(ctx context.Context, p gen.BillingPrice, prod gen.BillingProduct) (*models.Price, error) {
	price, err := models.PriceFromGen(p)
	if err != nil {
		return nil, err
	}
	product, err := models.ProductFromGen(prod)
	if err != nil {
		return nil, err
	}
	price.Product = product
	return price, nil
}

// PriceFilter contains optional filters for listing prices
// IDs, when not nil, reads those prices instead, in one page.
type PriceFilter struct {
	IDs         []string
	Kind        catalog.PriceKind
	Archived    *bool
	Currency    string
	ProductID   *uuid.UUID
	ProductKey  string
	Key         string
	Recurring   *bool
	EffectiveAt *time.Time
}

// List returns one keyset page of prices, newest first.
func (s *PriceService) List(ctx context.Context, filter PriceFilter, page billing.PageRequest) (billing.ListPage[*models.Price], error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return billing.ListPage[*models.Price]{}, queryScopeErr
	}
	if filter.IDs != nil {
		ids, err := db.ResolvePriceIDs(ctx, s.db.Gen(ctx), queryMerchant.UUID(), filter.IDs)
		if err != nil {
			return billing.ListPage[*models.Price]{}, err
		}
		rows, err := s.db.Gen(ctx).ListPricesWithProductByIDs(ctx, gen.ListPricesWithProductByIDsParams{MerchantID: queryMerchant.UUID(), Ids: ids})
		if err != nil {
			return billing.ListPage[*models.Price]{}, err
		}
		out := make([]*models.Price, 0, len(rows))
		for _, row := range rows {
			price, err := s.priceWithProduct(ctx, row.BillingPrice, row.BillingProduct)
			if err != nil {
				return billing.ListPage[*models.Price]{}, err
			}
			out = append(out, price)
		}
		return billing.ListPage[*models.Price]{Items: out}, s.db.LoadPricePSPBindings(ctx, out, nil)
	}
	limit, err := pagination.Limit(page)
	if err != nil {
		return billing.ListPage[*models.Price]{}, err
	}
	afterAt, afterID, err := pagination.After(page.Cursor)
	if err != nil {
		return billing.ListPage[*models.Price]{}, err
	}
	var currency *string
	if filter.Currency != "" {
		currency = &filter.Currency
	}
	var productKey, key, kind *string
	if filter.Kind != "" {
		kind = new(string(filter.Kind))
	}
	if filter.ProductKey != "" {
		productKey = &filter.ProductKey
	}
	if filter.Key != "" {
		key = &filter.Key
	}
	rows, err := s.db.Gen(ctx).ListPricesFiltered(ctx, gen.ListPricesFilteredParams{MerchantID: queryMerchant.UUID(),
		Archived: filter.Archived, Currency: currency, ProductID: filter.ProductID, ProductKey: productKey, Key: key, Kind: kind, Recurring: filter.Recurring, EffectiveAt: filter.EffectiveAt,
		AfterAt: afterAt, AfterID: afterID, FetchLimit: pagination.Fetch(limit)})
	if err != nil {
		return billing.ListPage[*models.Price]{}, err
	}
	out := make([]*models.Price, 0, len(rows))
	for _, row := range rows {
		price, err := s.priceWithProduct(ctx, row.BillingPrice, row.BillingProduct)
		if err != nil {
			return billing.ListPage[*models.Price]{}, err
		}
		out = append(out, price)
	}
	if err := s.db.LoadPricePSPBindings(ctx, out, nil); err != nil {
		return billing.ListPage[*models.Price]{}, err
	}
	return pagination.Cut(out, limit, func(p *models.Price) any { return pagination.TimeID{At: p.CreatedAt, ID: p.ID} }), nil
}

func (s *PriceService) GetByNMIPlan(ctx context.Context, rail, nmiPlanID string) (*models.Price, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return nil, err
	}
	rail = normalize.Lower(rail)
	if rail == "" {
		return nil, fmt.Errorf("nmi rail is required for plan %q", normalize.Trim(nmiPlanID))
	}
	// Archived prices must still resolve here so grandfathered subscriptions
	// keep billing.
	row, err := s.db.Gen(ctx).GetPriceByNMIPlan(ctx, gen.GetPriceByNMIPlanParams{
		MerchantID: mid.UUID(), PspID: pspID,
		Rail:   rail,
		PlanID: nmiPlanID,
	})
	if err != nil {
		return nil, err
	}
	price, err := s.db.PriceFromGen(ctx, row)
	return price.ForPSP(pspID), err
}

func (s *PriceService) GetByCCBillPriceID(ctx context.Context, recurringBillingOptionID, flexID string) (*models.Price, error) {
	objectKind, ccbillPriceID := "recurring_billing_option", normalize.Trim(recurringBillingOptionID)
	if ccbillPriceID == "" {
		objectKind, ccbillPriceID = "flex", normalize.Trim(flexID)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Gen(ctx).GetPriceWithProductByCCBillPriceID(ctx, gen.GetPriceWithProductByCCBillPriceIDParams{ObjectKind: objectKind, MerchantID: mid.UUID(), PspID: pspID, CcbillPriceID: ccbillPriceID})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, pgx.ErrNoRows
	}
	if len(rows) != 1 {
		return nil, fmt.Errorf("ambiguous CCBill %s %q for PSP %s; supply recurring billing option identity", objectKind, ccbillPriceID, pspID)
	}
	row := rows[0]
	price, err := s.priceWithProduct(ctx, row.BillingPrice, row.BillingProduct)
	if err != nil {
		return nil, err
	}
	if err = s.db.LoadPricePSPBindings(ctx, []*models.Price{price}, &pspID); err != nil {
		return nil, err
	}
	return price, nil
}

func (s *PriceService) GetByStripePriceID(ctx context.Context, stripePriceID string) (*models.Price, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	pspID, err := db.RequirePSPID(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.db.Gen(ctx).GetPriceWithProductByStripePriceID(ctx, gen.GetPriceWithProductByStripePriceIDParams{MerchantID: mid.UUID(), PspID: pspID, StripePriceID: stripePriceID})
	if err != nil {
		return nil, err
	}
	price, err := s.priceWithProduct(ctx, row.BillingPrice, row.BillingProduct)
	if err != nil {
		return nil, err
	}
	if err = s.db.LoadPricePSPBindings(ctx, []*models.Price{price}, &pspID); err != nil {
		return nil, err
	}
	return price, nil
}

// Prices have no full-row update: money and identity columns are immutable.
// Only archived (SetArchived), sell_via (SetSellVia) and PSP bindings
// (UpdatePSPLinks) change, each through its own narrow query that counts the
// version's edits.

// Deactivate archives a price so it won't appear in product listings and
// cannot be purchased by new customers. Existing subscriptions and payments
// referencing this price are grandfathered and keep billing.
func (s *PriceService) Deactivate(ctx context.Context, id uuid.UUID) error {
	return s.SetArchived(ctx, id, true)
}

// Activate un-archives a price so it appears in product listings.
func (s *PriceService) Activate(ctx context.Context, id uuid.UUID) error {
	return s.SetArchived(ctx, id, false)
}

// SetArchived sets the archived lifecycle flag on a price.
// SetSellVia sets the methods one of our prices sells through; nil is every
// method.
func (s *PriceService) SetSellVia(ctx context.Context, id uuid.UUID, methods []catalog.SellVia) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return db.Atomic(ctx, s.db.Gen(ctx), func(q *gen.Queries) error {
		n, err := q.UpdatePriceSellVia(ctx, gen.UpdatePriceSellViaParams{MerchantID: mid.UUID(), ID: id, SellVia: normalize.Strings[string](methods)})
		if err != nil {
			return err
		}
		if n == 0 {
			return pgx.ErrNoRows
		}
		return Authored(ctx, q, mid.UUID())
	})
}

// SetEffectiveUntil sets or clears the exclusive end of a metered price's
// effective window.
func (s *PriceService) SetEffectiveUntil(ctx context.Context, id uuid.UUID, effectiveUntil *time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return db.Atomic(ctx, s.db.Gen(ctx), func(q *gen.Queries) error {
		n, err := q.SetPriceEffectiveUntil(ctx, gen.SetPriceEffectiveUntilParams{
			MerchantID:     mid.UUID(),
			ID:             id,
			EffectiveUntil: effectiveUntil,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return pgx.ErrNoRows
		}
		return Authored(ctx, q, mid.UUID())
	})
}

// ListActiveByKey returns every non-archived price version under a key, ordered
// by effective_from ascending (NULLS FIRST).
func (s *PriceService) ListActiveByKey(ctx context.Context, merchantID, productID uuid.UUID, key string) ([]*models.Price, error) {
	rows, err := s.db.Gen(ctx).ListActivePricesByKey(ctx, gen.ListActivePricesByKeyParams{
		MerchantID: merchantID,
		ProductID:  productID,
		Key:        key,
	})
	if err != nil {
		return nil, err
	}
	return s.pricesFromGen(ctx, rows)
}

func (s *PriceService) SetArchived(ctx context.Context, id uuid.UUID, archived bool) error {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return queryScopeErr
	}

	return db.Atomic(ctx, s.db.Gen(ctx), func(q *gen.Queries) error {
		mid := queryMerchant.UUID()
		if !archived {
			price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: mid, ID: id})
			if err != nil {
				return err
			}
			if price.Archived && (price.BillingIntervalHours != nil || price.BillingIntervalMonths != nil) {
				if err := requireRecurringOwnership(ctx, q, price.MerchantID, price.ProductID); err != nil {
					return err
				}
			}
		}
		change, err := q.UpdatePriceStatus(ctx, gen.UpdatePriceStatusParams{MerchantID: mid, ID: id, Archived: archived})
		if err != nil {
			return err
		}
		if err := Authored(ctx, q, mid); err != nil {
			return err
		}
		if !change.Reactivated {
			return nil
		}
		order, err := q.GetUsagePriceReactivationOrder(ctx, gen.GetUsagePriceReactivationOrderParams{
			MerchantID: mid, ProductID: change.ProductID, Key: change.Key,
		})
		if err != nil {
			return err
		}
		return q.AddUsagePriceReactivation(ctx, gen.AddUsagePriceReactivationParams{
			MerchantID: mid, ID: uuidutil.NewV7(), PriceID: id, AfterRevision: order.AfterRevision, KeyEdits: order.KeyEdits,
		})
	})
}

// Revive restores a soft-deleted price row. When restoring recurring terms,
// it enforces the same unique-ownership rule as Create and SetArchived and
// rolls back cleanly if refused, leaving the tombstone intact.
func (s *PriceService) Revive(ctx context.Context, id uuid.UUID, archived bool) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	var revived bool
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		n, err := q.RevivePrice(ctx, gen.RevivePriceParams{MerchantID: mid.UUID(), ID: id, Archived: archived})
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: mid.UUID(), ID: id})
		if err != nil {
			return err
		}
		if price.BillingIntervalHours != nil || price.BillingIntervalMonths != nil {
			if err := requireRecurringOwnership(ctx, q, price.MerchantID, price.ProductID); err != nil {
				return err
			}
		}
		revived = true
		return Authored(ctx, q, mid.UUID())
	})
	if err != nil {
		return false, err
	}
	return revived, nil
}

func requireRecurringOwnership(ctx context.Context, q *gen.Queries, merchantID, productID uuid.UUID) error {
	product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: merchantID, ID: productID})
	if err != nil {
		return err
	}
	return validateRecurringOwnership(catalog.Ownership(models.DerefStr(product.Ownership)))
}

func validateRecurringOwnership(ownership catalog.Ownership) error {
	if ownership != "" && ownership != catalog.OwnershipUnique {
		return apperr.Invalidf("recurring price requires unique product ownership (got %q)", ownership)
	}
	return nil
}

// A price key is a product-local handle pointing at the current row of a
// version chain. These methods move the key and log its movements; they never
// touch the immutable financial columns.

// GetCurrentByKey returns the CURRENT (non-archived) row for a key, or
// pgx.ErrNoRows if the key names no live price. At most one such row can
// exist per (merchant, product, key) — enforced by prices_key_key.
func (s *PriceService) GetCurrentByKey(ctx context.Context, merchantID, productID uuid.UUID, key string) (*models.Price, error) {
	row, err := s.db.Gen(ctx).GetCurrentPriceByKey(ctx, gen.GetCurrentPriceByKeyParams{
		MerchantID: merchantID,
		ProductID:  productID,
		Key:        key,
	})
	if err != nil {
		return nil, err
	}
	return s.db.PriceFromGen(ctx, row)
}

// GetCurrentByProductKey resolves the product and price keys as an opaque pair.
func (s *PriceService) GetCurrentByProductKey(ctx context.Context, merchantID uuid.UUID, productKey, key string) (*models.Price, error) {
	row, err := s.db.Gen(ctx).GetCurrentPriceByProductKey(ctx, gen.GetCurrentPriceByProductKeyParams{MerchantID: merchantID, ProductKey: productKey, Key: key})
	if err != nil {
		return nil, err
	}
	return s.db.PriceFromGen(ctx, row)
}

// ListChainByKey returns every row (archived + current) that has ever been
// named by this key — the version chain.
func (s *PriceService) ListChainByKey(ctx context.Context, merchantID, productID uuid.UUID, key string) ([]*models.Price, error) {
	rows, err := s.db.Gen(ctx).ListPriceChainByKey(ctx, gen.ListPriceChainByKeyParams{
		MerchantID: merchantID,
		ProductID:  productID,
		Key:        key,
	})
	if err != nil {
		return nil, err
	}
	return s.pricesFromGen(ctx, rows)
}

// ListPriorVersionsByKey returns the archived members of a key's chain.
func (s *PriceService) ListPriorVersionsByKey(ctx context.Context, merchantID, productID uuid.UUID, key string) ([]*models.Price, error) {
	rows, err := s.db.Gen(ctx).ListPriorVersionsByKey(ctx, gen.ListPriorVersionsByKeyParams{
		MerchantID: merchantID,
		ProductID:  productID,
		Key:        key,
	})
	if err != nil {
		return nil, err
	}
	return s.pricesFromGen(ctx, rows)
}

// CurrentByProducts returns the current (non-archived) prices of each
// product, cheapest first.
func (s *PriceService) CurrentByProducts(ctx context.Context, productIDs []uuid.UUID) (map[uuid.UUID][]*models.Price, error) {
	queryMerchant, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Gen(ctx).ListCurrentPricesByProducts(ctx, gen.ListCurrentPricesByProductsParams{MerchantID: queryMerchant.UUID(), ProductIds: productIDs})
	if err != nil {
		return nil, err
	}
	prices, err := s.pricesFromGen(ctx, rows)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID][]*models.Price, len(productIDs))
	for _, p := range prices {
		out[p.ProductID] = append(out[p.ProductID], p)
	}
	return out, nil
}

// ListKeyMovements returns one keyset page of a key's moves from the
// configuration history, most recent first.
func (s *PriceService) ListKeyMovements(ctx context.Context, merchantID, productID uuid.UUID, key string, page billing.PageRequest) (billing.ListPage[gen.ListPriceKeyMovesRow], error) {
	limit, err := pagination.Limit(page)
	if err != nil {
		return billing.ListPage[gen.ListPriceKeyMovesRow]{}, err
	}
	afterAt, afterID, err := pagination.After(page.Cursor)
	if err != nil {
		return billing.ListPage[gen.ListPriceKeyMovesRow]{}, err
	}
	rows, err := s.db.Gen(ctx).ListPriceKeyMoves(ctx, gen.ListPriceKeyMovesParams{
		MerchantID: merchantID,
		ProductID:  productID,
		Key:        key,
		AfterAt:    afterAt,
		AfterID:    afterID,
		FetchLimit: pagination.Fetch(limit),
	})
	if err != nil {
		return billing.ListPage[gen.ListPriceKeyMovesRow]{}, err
	}
	return pagination.Cut(rows, limit, func(m gen.ListPriceKeyMovesRow) any { return pagination.TimeID{At: m.OccurredAt, ID: m.ID} }), nil
}

// FindByTerms is the stored price holding p's terms under p.Key, which keeps
// an existing price's id, imported history included.
func (s *PriceService) FindByTerms(ctx context.Context, p *models.Price) (*models.Price, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if p.Metered != nil {
		terms, err := json.Marshal(p.Metered.MeteredTerms)
		if err != nil {
			return nil, err
		}
		var currency *string
		if p.Currency != "" {
			currency = &p.Currency
		}
		row, err := s.db.Gen(ctx).GetMeteredPriceByTerms(ctx, gen.GetMeteredPriceByTermsParams{
			MerchantID: mid.UUID(), ProductID: p.ProductID, Key: p.Key,
			MeterKey: p.Metered.Meter, Currency: currency, MeteredTerms: terms, EffectiveFrom: p.EffectiveFrom,
		})
		if err != nil {
			return nil, err
		}
		return s.db.PriceFromGen(ctx, row)
	}
	customAmount, err := models.PointerToJSONB(p.CustomerAmount)
	if err != nil {
		return nil, err
	}
	quantity, err := models.PointerToJSONB(p.Quantity)
	if err != nil {
		return nil, err
	}
	row, err := s.db.Gen(ctx).GetPriceByTerms(ctx, gen.GetPriceByTermsParams{
		Quantity:   quantity,
		MerchantID: mid.UUID(), ProductID: p.ProductID, Key: p.Key,
		Amount: p.Amount, Currency: p.Currency, AccessDurationHours: models.IntPtrTo32(p.AccessDurationHours), BillingIntervalHours: models.IntPtrTo32(p.BillingIntervalHours), BillingIntervalMonths: models.IntPtrTo32(p.BillingIntervalMonths),
		CustomerAmount: customAmount,
	})
	if err != nil {
		return nil, err
	}
	return s.db.PriceFromGen(ctx, row)
}
