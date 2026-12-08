package hosttools

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	boot "github.com/open-rails/openrails/internal/merchantbootstrap"
	"github.com/open-rails/openrails/internal/merchants"
	catalogmodule "github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/ledger"
	solanamodule "github.com/open-rails/openrails/internal/modules/solana"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/service"
)

func catalogRuntime(ctx context.Context, logger *slog.Logger, opts CatalogApplyOptions) (*app.Runtime, *service.Service, func(), error) {
	cfg := opts.Config
	if cfg == nil {
		return nil, nil, nil, fmt.Errorf("catalog runtime configuration is required")
	}
	ctx, cancel := context.WithCancel(ctx)
	database, err := openEmbeddedDB(logger, cfg, opts.PGXPool)
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	// A mapped provider price wakes the subscriptions parked on it, and a
	// billing fact queues its customer message, each in the change's
	// transaction.
	if err := bindRiverProducer(ctx, cfg, database); err != nil {
		cancel()
		return nil, nil, nil, err
	}
	collector := checkout.NewCollector(checkout.Deps{DB: database})
	rt := &app.Runtime{DB: database, Config: cfg, EventStore: opts.EventStore, ProductService: catalogmodule.NewProductService(database), PriceService: catalogmodule.NewPriceService(database), LedgerService: ledger.NewService(database, collector.CanCollectUsage), Collector: collector, EntitlementService: entitlements.NewEntitlementService(database), Log: logger}
	cleanup := func() {
		cancel()
		if err := rt.Close(context.Background()); err != nil {
			logger.ErrorContext(ctx, "catalog runtime cleanup failed", logx.Err(err))
		}
	}
	fail := func(err error) (*app.Runtime, *service.Service, func(), error) { cleanup(); return nil, nil, nil, err }
	directory, err := merchants.NewDirectoryService(logger, database.DataPool())
	if err != nil {
		return fail(err)
	}
	selected, err := directory.GetBySlug(ctx, opts.Merchant)
	if err != nil {
		return fail(fmt.Errorf("resolve catalog merchant %q: %w", opts.Merchant, err))
	}
	opened, err := boot.OneOffMerchants(ctx, cfg, database, opts.Vault, opts.StripeTransport, selected.ID, opts.MerchantManifest, opts.MerchantManifestPath)
	if err != nil {
		return fail(fmt.Errorf("catalog runtime merchant configuration: %w", err))
	}
	previous := cleanup
	cleanup = func() { opened.Close(); previous() }
	rt.Merchants, rt.MerchantConfig = opened.Service, opened.Service.Config()
	rt.StripeClients = opened.StripeClients // the one its load registered Stripe posture with
	rt.RailConfigs = railresolve.NewMerchantsSource(func() *merchants.Service { return rt.Merchants })
	rt.SolanaRPCResolver = &solanamodule.MerchantRPCBuilder{MerchantsFn: func() *merchants.Service { return rt.Merchants }, Postures: controls.View{DB: database}, Log: logger}
	// Provider prices read the PSP's catalog through its rail.
	rt.WireRails()
	if err := rt.WireOneOffDestructiveAdmissions(ctx); err != nil {
		return fail(err)
	}
	svc, err := service.New(logger, rt)
	if err != nil {
		return fail(err)
	}
	return rt, svc, cleanup, nil
}

func catalogMerchantContext(ctx context.Context, directory *merchants.Service, name string) (context.Context, string, error) {
	if directory == nil {
		return nil, "", fmt.Errorf("merchant directory is required")
	}
	selected, err := directory.GetBySlug(ctx, name)
	if err != nil {
		return nil, "", fmt.Errorf("resolve catalog merchant %q: %w", name, err)
	}
	return merchant.WithID(ctx, selected.ID), selected.Slug, nil
}
