package catalog

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrev"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ErrProductTierGroupInUse requires an explicit product migration instead of regrouping live subscriptions.
var ErrProductTierGroupInUse = apperr.New(http.StatusConflict, billing.CodeProductTierGroupInUse, "product tier group cannot change while a live subscription has a plan change in flight")

// ErrProductTierGroupConflict refuses joining products into a group in which
// a customer would hold two live memberships.
var ErrProductTierGroupConflict = apperr.New(http.StatusConflict, billing.CodeProductTierGroupConflict, "a customer holds live subscriptions to more than one product of this tier group")

type ProductService struct {
	db *db.DB
}

func NewProductService(db *db.DB) *ProductService {
	return &ProductService{db: db}
}

// ownershipColumn stores an undeclared rule as NULL.
func ownershipColumn(o catalogwire.Ownership) *string {
	if o == "" {
		return nil
	}
	v := string(o)
	return &v
}

func productTierRankInt32(v int) (int32, error) {
	if v < math.MinInt32 || v > math.MaxInt32 {
		return 0, fmt.Errorf("product tier_rank %d outside int32 range", v)
	}
	return int32(v), nil
}

// KeyEdit attributes a change of a product's keys: the valid time it takes
// effect and who made it.
type KeyEdit struct {
	At    time.Time
	Actor string
}

func (e KeyEdit) validate() error {
	if e.At.IsZero() || strings.TrimSpace(e.Actor) == "" {
		return fmt.Errorf("a key edit needs its instant and actor")
	}
	return nil
}

// KeyChange is how one edit changed a product's keys.
type KeyChange struct {
	Added   []string
	Removed []string
}

// Changed reports whether the edit added or removed a key.
func (c KeyChange) Changed() bool { return len(c.Added) > 0 || len(c.Removed) > 0 }

func (s *ProductService) Create(ctx context.Context, product *models.Product, edit KeyEdit) error {
	if err := product.Ownership.Validate(); err != nil {
		return apperr.Invalidf("%v", err)
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if product.MerchantID != uuid.Nil && product.MerchantID != mid.UUID() {
		return fmt.Errorf("product merchant does not match the authorized merchant")
	}
	product.MerchantID = mid.UUID()
	entitlements, err := syntax.NormalizeProductEntitlements(product.Entitlements)
	if err != nil {
		return apperr.Invalidf("%v", err)
	}
	if entitlements == nil {
		entitlements = []string{}
	}
	if len(entitlements) > 0 {
		if err := edit.validate(); err != nil {
			return err
		}
	}
	product.Entitlements = entitlements
	required, err := syntax.NormalizeRequiredEntitlements(product.RequiredEntitlements)
	if err != nil {
		return apperr.Invalidf("%v", err)
	}
	if required == nil {
		required = []string{}
	}
	product.RequiredEntitlements = required
	credit, err := models.PointerToJSONB(product.CreditGrant)
	if err != nil {
		return err
	}
	var desc *string
	if product.Description != "" {
		desc = &product.Description
	}
	tierRank32, err := productTierRankInt32(product.TierRank)
	if err != nil {
		return err
	}
	// The id is the key's: a deleted product of this key revives instead.
	rows, err := s.db.Gen(ctx).ReviveProduct(ctx, gen.ReviveProductParams{
		MerchantID:           product.MerchantID,
		ID:                   product.ID,
		DisplayName:          product.DisplayName,
		Description:          desc,
		CreditGrant:          credit,
		TierGroup:            product.TierGroup,
		TierRank:             tierRank32,
		Ownership:            ownershipColumn(product.Ownership),
		Archived:             product.Archived,
		RequiredEntitlements: required,
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		rows, err = s.db.Gen(ctx).CreateProduct(ctx, gen.CreateProductParams{
			ID:                   product.ID,
			MerchantID:           product.MerchantID,
			Key:                  product.Key,
			DisplayName:          product.DisplayName,
			Description:          desc,
			CreditGrant:          credit,
			TierGroup:            product.TierGroup,
			TierRank:             tierRank32,
			Ownership:            ownershipColumn(product.Ownership),
			Archived:             product.Archived,
			RequiredEntitlements: required,
			CreatedAt:            product.CreatedAt,
			UpdatedAt:            product.UpdatedAt,
		})
		if err != nil {
			return err
		}
	}
	if rows < 1 {
		return errors.New("no rows affected")
	}
	if err := catalogrev.Authored(ctx, s.db.Gen(ctx), product.MerchantID); err != nil {
		return err
	}
	if len(entitlements) == 0 {
		return nil
	}
	added, err := s.db.Gen(ctx).AddProductEntitlements(ctx, gen.AddProductEntitlementsParams{
		MerchantID: product.MerchantID, ProductID: product.ID, Entitlements: entitlements, At: edit.At, Actor: edit.Actor,
	})
	if err != nil || len(added) == 0 {
		return err
	}
	return catalogrev.Authored(ctx, s.db.Gen(ctx), product.MerchantID)
}

func (s *ProductService) GetByID(ctx context.Context, id uuid.UUID) (*models.Product, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	row, err := s.db.Gen(ctx).GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: queryMerchant.UUID(), ID: id})
	if err != nil {
		return nil, err
	}
	return s.db.ProductFromGen(ctx, row)
}

func (s *ProductService) GetActive(ctx context.Context) ([]*models.Product, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	rows, err := s.db.Gen(ctx).ListActiveProducts(ctx, queryMerchant.UUID())
	if err != nil {
		return nil, err
	}
	return s.db.ProductsFromGen(ctx, rows)
}

// ProductFilter selects products. Archived nil lists every product; false
// lists live products only; true lists archived products only. Entitlement
// lists the products granting that key now. ForSale true lists products a
// live price sells; false, products only granted. IDs, when not nil, reads
// those products instead, in one page.
type ProductFilter struct {
	IDs          []uuid.UUID
	Keys         []string
	Archived     *bool
	TierGroup    string
	Entitlements []string
	ForSale      *bool
}

// List returns one keyset page of products, newest first.
func (s *ProductService) List(ctx context.Context, filter ProductFilter, page billing.PageRequest) (billing.ListPage[*models.Product], error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return billing.ListPage[*models.Product]{}, queryScopeErr
	}
	if filter.IDs != nil {
		rows, err := s.db.Gen(ctx).ListProductsByIDs(ctx, gen.ListProductsByIDsParams{MerchantID: queryMerchant.UUID(), Ids: filter.IDs})
		if err != nil {
			return billing.ListPage[*models.Product]{}, err
		}
		products, err := s.db.ProductsFromGen(ctx, rows)
		return billing.ListPage[*models.Product]{Items: products}, err
	}
	limit, err := pagination.Limit(page)
	if err != nil {
		return billing.ListPage[*models.Product]{}, err
	}
	afterAt, afterID, err := pagination.After(page.Cursor)
	if err != nil {
		return billing.ListPage[*models.Product]{}, err
	}
	rows, err := s.db.Gen(ctx).ListProductsFiltered(ctx, gen.ListProductsFilteredParams{MerchantID: queryMerchant.UUID(), Archived: filter.Archived,
		TierGroup: strings.TrimSpace(filter.TierGroup), Keys: filter.Keys, Entitlements: filter.Entitlements, ForSale: filter.ForSale,
		AfterAt: afterAt, AfterID: afterID, FetchLimit: pagination.Fetch(limit)})
	if err != nil {
		return billing.ListPage[*models.Product]{}, err
	}
	products, err := s.db.ProductsFromGen(ctx, rows)
	if err != nil {
		return billing.ListPage[*models.Product]{}, err
	}
	return pagination.Cut(products, limit, func(p *models.Product) any { return pagination.TimeID{At: p.CreatedAt, ID: p.ID} }), nil
}

func (s *ProductService) GetByKey(ctx context.Context, key string) (*models.Product, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	row, err := s.db.Gen(ctx).GetProductByKey(ctx, gen.GetProductByKeyParams{MerchantID: queryMerchant.UUID(), Key: key})
	if err != nil {
		return nil, err
	}
	return s.db.ProductFromGen(ctx, row)
}

// Deactivate archives a product so it won't appear in product listings and
// cannot be purchased. Existing subscriptions referencing this product's
// prices are grandfathered and keep billing.
func (s *ProductService) Deactivate(ctx context.Context, id uuid.UUID) error {
	return s.SetArchived(ctx, id, true)
}

// Activate un-archives a product so it appears in product listings.
func (s *ProductService) Activate(ctx context.Context, id uuid.UUID) error {
	return s.SetArchived(ctx, id, false)
}

// SetArchived sets the archived lifecycle flag on a product.
func (s *ProductService) SetArchived(ctx context.Context, id uuid.UUID, archived bool) error {
	_, _, err := s.UpdateDefinition(ctx, id, ProductDefinitionUpdateParams{Archived: &archived})
	return err
}

type ProductDefinitionUpdateParams struct {
	CreditGrant     *catalogwire.CreditGrantSpec
	SetCreditGrant  bool
	DisplayName     *string
	Description     *string
	Entitlements    []string
	SetEntitlements bool
	TierGroup       *string
	SetTierGroup    bool
	TierRank        *int
	Ownership       catalogwire.Ownership
	SetOwnership    bool
	// RequiredEntitlements replaces the keys a buyer must hold when set.
	RequiredEntitlements    []string
	SetRequiredEntitlements bool
	Archived                *bool
	// KeyEdit attributes a change of Entitlements.
	KeyEdit KeyEdit
}

// UpdateDefinition atomically applies only the supplied fields. Set flags
// distinguish omission from clearing nullable definitions; nil scalar pointers
// leave their columns unchanged. A description of "" clears it. Setting
// Entitlements closes the keys it omits and opens the ones it adds; the
// returned change says which.
func (s *ProductService) UpdateDefinition(ctx context.Context, id uuid.UUID, params ProductDefinitionUpdateParams) (*models.Product, KeyChange, error) {
	var change KeyChange
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, change, queryScopeErr
	}
	if params.SetEntitlements {
		if params.Entitlements == nil {
			return nil, change, apperr.Invalidf("entitlements must be a string list, not null; use [] for none")
		}
		keys, err := syntax.NormalizeProductEntitlements(params.Entitlements)
		if err != nil {
			return nil, change, apperr.Invalidf("%v", err)
		}
		if err := params.KeyEdit.validate(); err != nil {
			return nil, change, err
		}
		if _, err := s.db.Gen(ctx).GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: queryMerchant.UUID(), ID: id}); err != nil {
			return nil, change, err
		}
		if change, err = s.setEntitlements(ctx, queryMerchant.UUID(), id, keys, params.KeyEdit); err != nil {
			return nil, change, err
		}
	}
	var required []string
	if params.SetRequiredEntitlements {
		if params.RequiredEntitlements == nil {
			return nil, change, apperr.Invalidf("required_entitlements must be a string list, not null; use [] for none")
		}
		keys, err := syntax.NormalizeRequiredEntitlements(params.RequiredEntitlements)
		if err != nil {
			return nil, change, apperr.Invalidf("%v", err)
		}
		required = keys
	}
	credit, err := models.PointerToJSONB(params.CreditGrant)
	if err != nil {
		return nil, change, err
	}
	if err := params.Ownership.Validate(); err != nil {
		return nil, change, apperr.Invalidf("%v", err)
	}
	var rank *int32
	if params.TierRank != nil {
		value, err := productTierRankInt32(*params.TierRank)
		if err != nil {
			return nil, change, err
		}
		rank = &value
	}
	var row gen.BillingProduct
	err = db.Atomic(ctx, s.db.Gen(ctx), func(q *gen.Queries) error {
		var before gen.BillingProduct
		if params.SetTierGroup {
			if before, err = q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: queryMerchant.UUID(), ID: id}); err != nil {
				return err
			}
		}
		if row, err = q.PatchProduct(ctx, gen.PatchProductParams{MerchantID: queryMerchant.UUID(),
			ID: id, DisplayName: params.DisplayName,
			Description: params.Description, SetDescription: params.Description != nil,
			CreditGrant: credit, SetCreditGrant: params.SetCreditGrant,
			TierGroup: params.TierGroup, SetTierGroup: params.SetTierGroup,
			TierRank: rank, Ownership: ownershipColumn(params.Ownership), SetOwnership: params.SetOwnership,
			RequiredEntitlements: required, SetRequiredEntitlements: params.SetRequiredEntitlements,
			Archived: params.Archived, KeysChanged: change.Changed(),
		}); err != nil {
			return err
		}
		if err := catalogrev.Authored(ctx, q, queryMerchant.UUID()); err != nil {
			return err
		}
		// The product's row is held by the patch: its subscriptions follow a
		// moved tier group, unless a plan change of one is in flight.
		if params.SetTierGroup && models.DerefStr(before.TierGroup) != models.DerefStr(row.TierGroup) {
			return catalogrev.TierGroupMoved(ctx, q, queryMerchant.UUID(), id, row.TierGroup)
		}
		return nil
	})
	if errors.Is(err, catalogrev.ErrTierGroupInFlight) {
		return nil, change, ErrProductTierGroupInUse
	}
	if errors.Is(err, pgx.ErrNoRows) {
		row, err = s.db.Gen(ctx).GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: queryMerchant.UUID(), ID: id})
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "products_live_subscription_tier_group" {
			return nil, change, ErrProductTierGroupInUse
		}
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "subscriptions_customer_id_tier_group_key" {
			return nil, change, ErrProductTierGroupConflict
		}
		return nil, change, err
	}
	product, err := s.db.ProductFromGen(ctx, row)
	return product, change, err
}

// setEntitlements makes keys the product's live set: it closes the keys
// keys omits and opens the ones it adds. Callers hold the catalog lock.
func (s *ProductService) setEntitlements(ctx context.Context, merchantID, productID uuid.UUID, keys []string, edit KeyEdit) (KeyChange, error) {
	var change KeyChange
	q := s.db.Gen(ctx)
	current, err := q.ListLiveProductEntitlements(ctx, gen.ListLiveProductEntitlementsParams{MerchantID: merchantID, ProductIds: []uuid.UUID{productID}})
	if err != nil {
		return change, err
	}
	live := make(map[string]bool, len(current))
	for _, row := range current {
		live[row.Entitlement] = true
	}
	wanted := make(map[string]bool, len(keys))
	for _, key := range keys {
		wanted[key] = true
		if !live[key] {
			change.Added = append(change.Added, key)
		}
	}
	for _, row := range current {
		if !wanted[row.Entitlement] {
			change.Removed = append(change.Removed, row.Entitlement)
		}
	}
	written := 0
	if len(change.Removed) > 0 {
		removed, err := q.RemoveProductEntitlements(ctx, gen.RemoveProductEntitlementsParams{
			MerchantID: merchantID, ProductID: productID, Entitlements: change.Removed, At: edit.At,
		})
		if err != nil {
			return change, err
		}
		written += len(removed)
	}
	if len(change.Added) > 0 {
		added, err := q.AddProductEntitlements(ctx, gen.AddProductEntitlementsParams{
			MerchantID: merchantID, ProductID: productID, Entitlements: change.Added, At: edit.At, Actor: edit.Actor,
		})
		if err != nil {
			return change, err
		}
		written += len(added)
	}
	if written > 0 {
		return change, catalogrev.Authored(ctx, q, merchantID)
	}
	return change, nil
}
