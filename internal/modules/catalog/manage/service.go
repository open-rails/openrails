package manage

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// errCurrencyUnsupported refuses a currency outside the supported registry.
var errCurrencyUnsupported = apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, "unknown currency")

// catalogApplyTx holds the transaction-scoped state active during a catalog
// mutation or document application. Stored by value on Service so scoping to a
// nested transaction copies it cleanly.
type catalogApplyTx struct {
	meteredHistory map[string]bool
	meteredSafeAt  time.Time
	tx             *db.DB
	localOnly      bool
	writeLocked    bool
	committedWork  *[]func(context.Context, *Service)
	preparedLinks  map[[2]string]map[string]map[string]string
	// preparedProviders are an application's provider prices, read from their
	// providers.
	preparedProviders map[[2]string]*providerPrice
	// keyChanges collects the key changes of existing products made inside a
	// catalog application, for its receipt.
	keyChanges *[]billing.EntitlementChange
	// before is the catalog as the mutation found it, under its lock.
	before catalogState
	// applying marks a document application, the writer of a merchant whose
	// catalog comes from a file.
	applying bool
	// source is where the merchant's catalog comes from, read under the
	// catalog lock.
	source billing.CatalogSource
	// applicationID is the application's id, for its history.
	applicationID string
	// renames are the key renames the mutation made, which history records as
	// renames, not as a removal and an addition.
	renames []catalogKeyRename
}

// Deps holds the narrow runtime dependencies for catalog management, document
// application, allowances, meters, and public pricing reads.
type Deps struct {
	DB                    *db.DB
	Clock                 clockwork.Clock
	ProductService        *catalog.ProductService
	PriceService          *catalog.PriceService
	DestructiveAdmissions *destructive.Admissions
	EventStore            *eventstore.Store
	Idempotency           *idempotency.Store
	Merchants             *merchants.Service
	CanCollectUsage       ledger.UsageCollectibility
	MerchantChanged       func(billing.MerchantID)
	ProviderCatalogs      func() *providercatalog.Catalogs
	RequireEventStore     func(string) error
}

// Service owns merchant catalog reads, dashboard edits, document applications,
// catalog allowances, usage meters, and public pricing projections.
type Service struct {
	rt            Deps
	catalog       catalogApplyTx
	publicPricing *publicPricingCache
	Log           *slog.Logger
}

// New constructs a catalog management service from its narrow dependencies.
func New(logger *slog.Logger, deps Deps) *Service {
	return &Service{rt: deps, publicPricing: newPublicPricingCache(), Log: logger}
}

func (s *Service) now() time.Time { return timeutil.FirstClock(s.rt.Clock).Now() }

func (s *Service) pin(ctx context.Context) (context.Context, func(), error) {
	if s == nil || (s.catalog.tx == nil && s.rt.DB == nil) {
		return ctx, func() {}, fmt.Errorf("catalog service: not initialized")
	}
	if s.catalog.tx != nil {
		return s.catalog.tx.WithMerchantConn(ctx)
	}
	return s.rt.DB.WithMerchantConn(ctx)
}

func (s *Service) requireProductService() (*catalog.ProductService, error) {
	if s != nil && s.catalog.tx != nil {
		return catalog.NewProductService(s.catalog.tx), nil
	}
	if s == nil || s.rt.ProductService == nil {
		return nil, fmt.Errorf("billing service: product service unavailable")
	}
	return s.rt.ProductService, nil
}

func (s *Service) requireCatalogServices() (*catalog.ProductService, *catalog.PriceService, error) {
	if s != nil && s.catalog.tx != nil {
		return catalog.NewProductService(s.catalog.tx), catalog.NewPriceService(s.catalog.tx), nil
	}
	if s == nil || s.rt.ProductService == nil || s.rt.PriceService == nil {
		return nil, nil, fmt.Errorf("billing service: price/product service unavailable")
	}
	return s.rt.ProductService, s.rt.PriceService, nil
}

func (s *Service) requirePriceService() (*catalog.PriceService, error) {
	if s != nil && s.catalog.tx != nil {
		return catalog.NewPriceService(s.catalog.tx), nil
	}
	if s == nil || s.rt.PriceService == nil {
		return nil, fmt.Errorf("billing service: price service unavailable")
	}
	return s.rt.PriceService, nil
}

// ownUnit refuses (currency_unsupported, naming param) a code spelled as a
// merchant's unit that the merchant in ctx does not declare.
func (s *Service) ownUnit(ctx context.Context, param, code string) error {
	if !currency.IsUnitCode(code) {
		return nil
	}
	registry, err := merchantconfig.NewStore(s.catalogDatabase()).Registry(ctx)
	if err != nil {
		return err
	}
	if _, ok := registry.Unit(code); ok {
		return nil
	}
	return fmt.Errorf("%w: %q", errCurrencyUnsupported.WithParam(param), moneyutil.NormalizeCurrency(code))
}

// checkCatalogUnits refuses (currency_unsupported) a catalog document whose
// prices or wallet grants name a unit the merchant does not declare. Parsing
// it already refused any other unknown currency.
func (s *Service) checkCatalogUnits(ctx context.Context, app catalogwire.Application) error {
	for _, key := range slices.Sorted(maps.Keys(app.Products)) {
		product := app.Products[key]
		if grant := product.CreditGrant; grant.Set && !grant.Null {
			if err := s.ownUnit(ctx, "products."+key+".credit_grant.currency", string(grant.Value.Currency)); err != nil {
				return err
			}
		}
		for _, priceKey := range slices.Sorted(maps.Keys(product.Prices)) {
			price := product.Prices[priceKey]
			at := "products." + key + ".prices." + priceKey
			if price.Currency.Set {
				if err := s.ownUnit(ctx, at+".currency", string(price.Currency.Value)); err != nil {
					return err
				}
			}
			for i, interval := range price.Schedule {
				if err := s.ownUnit(ctx, fmt.Sprintf("%s.schedule[%d].currency", at, i), string(interval.Currency.Value)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
