package merchantbootstrap

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	vaultapi "github.com/hashicorp/vault/api"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/configdocument"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/history"
	solana "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/rails"
	ccbillrail "github.com/open-rails/openrails/internal/rails/ccbill"
	nmirail "github.com/open-rails/openrails/internal/rails/nmi"
	solanarail "github.com/open-rails/openrails/internal/rails/solana"
	striperail "github.com/open-rails/openrails/internal/rails/stripe"
	"github.com/open-rails/openrails/internal/vaultconn"
)

// Merchants is a one-off process's merchant configuration: the merchants
// service over it, Vault Transit (the cranker's, when it signs there) and the
// cleanup.
type Merchants struct {
	Service       *merchants.Service
	StripeClients *stripeapi.Factory
	SolanaTransit solana.TransitClient
	Close         func()
}

// OpenMerchants builds the merchant configuration a one-off process reads:
// Vault, over client, when a KV mount is named, else an empty file source the
// caller fills. The database handle reads settings through it. stripe carries
// its Stripe requests to a fake Stripe (a test seam, as Deps.StripeTransport);
// nil is Stripe itself.
func OpenMerchants(ctx context.Context, cfg *billing.Config, database *db.DB, client *vaultapi.Client, stripe http.RoundTripper) (*Merchants, error) {
	conn, err := vaultconn.Open(ctx, database.Log, cfg, client)
	if err != nil {
		return nil, err
	}
	if err := conn.State(); err != nil && conn.KV != nil {
		conn.Close()
		return nil, fmt.Errorf("vault holds merchant configuration: %w", err)
	}
	var source merchantdocs.Source = merchantdocs.NewFileSource()
	if conn.KV != nil {
		if source, err = merchantdocs.NewVaultSource(database.Log, conn.KV, cfg.Vault.ScopePrefix); err != nil {
			conn.Close()
			return nil, err
		}
	}
	cache := merchantdocs.NewCache(database.Log, source)
	closeAll := func() { cache.Close(); conn.Close() }
	svc, err := merchants.NewService(database.Log, database.DataPool(), cache, cfg)
	if err != nil {
		closeAll()
		return nil, err
	}
	svc.WithPlatformVaultStore(conn.PlatformKV)
	// A settings change queues its follow-up with its history entry, for the fleet.
	if err := database.BindInsertOnlyRiver(ctx, config.RiverSchemaName(cfg)); err != nil {
		closeAll()
		return nil, err
	}
	svc.WithJobs(database)
	stripeClients := stripeapi.NewFactory(stripe, controls.View{DB: database})
	if stripe != nil {
		svc.WithFakeProviders("StripeTransport")
	}
	merchantsFn := func() *merchants.Service { return svc }
	svc.WithRails(rails.NewRegistry(
		nmirail.New(nmirail.Deps{DB: database, MerchantsFn: merchantsFn, Log: database.Log}),
		ccbillrail.New(ccbillrail.Deps{MerchantsFn: merchantsFn, Log: database.Log}),
		striperail.New(striperail.Deps{MerchantsFn: merchantsFn, StripeClients: stripeClients, Log: database.Log}),
		solanarail.New(solanarail.Deps{}),
	))
	if vault, ok := source.(*merchantdocs.VaultSource); ok {
		key, err := vault.FingerprintKey(ctx)
		if err == nil {
			var fingerprints *merchants.CredentialFingerprinter
			if fingerprints, err = merchants.NewCredentialFingerprinter(key); err == nil {
				svc.WithCredentialFingerprinter(fingerprints)
			}
		}
		if err != nil {
			closeAll()
			return nil, err
		}
	}
	cache.SetSync(oneOffSync(svc))
	// A one-off process's writes are an operator's, through the CLI; running
	// engines reload them at once.
	cache.SetRecord(func(ctx context.Context, id billing.MerchantID, name string, before merchantdocs.Set, next any, put func() (int64, error)) error {
		return svc.RecordConfigWrite(history.WithSource(ctx, billing.LogSourceCLI), id, name, before, next, put)
	})
	cache.SetAnnounce(merchantdocs.Announcer(database))
	database.SetMerchantConfig(svc)
	return &Merchants{Service: svc, StripeClients: stripeClients, SolanaTransit: conn.SolanaTransit, Close: closeAll}, nil
}

// oneOffSync reconciles a loaded configuration and registers its PSPs'
// posture as a server does, so a one-off tool's write waits only for its PSP's
// first check.
func oneOffSync(svc *merchants.Service) merchantdocs.SyncFunc {
	return func(ctx context.Context, id billing.MerchantID, previous, loaded merchantdocs.Set) (merchantdocs.Set, error) {
		set, err := svc.SyncConfig(ctx, id, previous, loaded)
		if err == nil {
			svc.SyncConfigPosture(id, previous, set)
		}
		return set, err
	}
}

// OneOffMerchants builds the merchant configuration a one-off process reads PSPs
// through: Vault when a KV mount is named; else the merchant's entry in the
// manifest on disk fills a file source. No manifest and none at the
// conventional path leaves the merchant without configuration: nothing arms.
func OneOffMerchants(ctx context.Context, cfg *billing.Config, database *db.DB, client *vaultapi.Client, stripe http.RoundTripper, merchantID billing.MerchantID, manifest *BillingConfig, manifestPath string) (*Merchants, error) {
	opened, err := OpenMerchants(ctx, cfg, database, client, stripe)
	if err != nil {
		return nil, err
	}
	svc := opened.Service
	if _, ok := svc.Config().Source().(*merchantdocs.FileSource); ok {
		declaration, ignored, err := manifestEntry(ctx, database, svc, merchantID, manifest, manifestPath)
		if err != nil {
			opened.Close()
			return nil, err
		}
		if declaration != nil {
			req := ProvisionMerchantParams{Config: cfg, Database: database, Merchants: svc, Slug: declaration.Slug, Ignored: ignored}
			refused, err := PutDeclaration(ctx, req, merchantID, *declaration)
			if err == nil && len(refused) > 0 {
				err = rejected(refused)
			}
			if err != nil {
				opened.Close()
				return nil, fmt.Errorf("merchant %s configuration: %w", merchantID, err)
			}
		}
	}
	return opened, nil
}

// ErrManifestUnbound refuses a manifest entry for a merchant found by its
// name that the manifest neither created nor bound at a server's boot: a
// user may have claimed the name.
var ErrManifestUnbound = errors.New("the manifest has not bound this merchant, so a user may have claimed its name: start the server with this manifest to bind a merchant no user owns, or rename one of them")

// manifestEntry is the merchant's declaration in the manifest: the one given,
// else the file at manifestPath, else the conventional path when it exists.
// It configures only a merchant the manifest created or a boot bound, or one
// no user can own (no permission group).
func manifestEntry(ctx context.Context, database *db.DB, directory *merchants.Service, merchantID billing.MerchantID, manifest *BillingConfig, manifestPath string) (*billing.MerchantDocument, []configdocument.Ignored, error) {
	logger := database.Log
	if manifest == nil {
		path := strings.TrimSpace(manifestPath)
		explicit := path != ""
		if !explicit {
			path = DefaultMerchantConfigManifestPath
		}
		raw, err := os.ReadFile(path) // #nosec G304 -- operator CLI flag or the fixed conventional path
		if errors.Is(err, os.ErrNotExist) && !explicit {
			logger.WarnContext(ctx, "no merchant manifest was supplied or found; the merchant has no configuration and no rail can be armed")
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read merchant manifest %s: %w", path, err)
		}
		if manifest, err = LoadManifest(raw, CheckManifestDeclaration); err != nil {
			return nil, nil, fmt.Errorf("merchant manifest %s: %w", path, err)
		}
	}
	var selected *billing.MerchantDocument
	var holder *merchants.Merchant
	var ignored []configdocument.Ignored
	for name, mt := range manifest.Merchants {
		var (
			owner *merchants.Merchant
			err   error
		)
		if mt.Environment != "" {
			env, normErr := billing.NormalizeMerchantEnvironment(mt.Environment)
			if normErr != nil {
				return nil, nil, fmt.Errorf("resolve manifest merchant %q: %w", name, normErr)
			}
			owner, err = directory.GetBySlugAndEnvironment(ctx, name, env)
		} else {
			owner, err = directory.GetBySlug(ctx, name)
		}
		if errors.Is(err, billing.ErrMerchantNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("resolve manifest merchant %q: %w", name, err)
		}
		if owner.ID != merchantID {
			continue
		}
		if selected != nil {
			return nil, nil, fmt.Errorf("multiple manifest names resolve to merchant %s", merchantID)
		}
		mt.Slug = name
		selected, holder, ignored = &mt, owner, manifest.Ignored[name]
	}
	if selected == nil {
		return nil, nil, fmt.Errorf("the merchant manifest has no entry for merchant %s", merchantID)
	}
	if holder.PermissionGroupID != "" {
		bound, err := gen.New(database.Qx(ctx)).MerchantManifestBound(ctx, holder.ID.UUID())
		if err != nil {
			return nil, nil, fmt.Errorf("read merchant %q manifest binding: %w", selected.Slug, err)
		}
		if bound == nil || !*bound {
			return nil, nil, fmt.Errorf("merchant manifest entry %q: %w", selected.Slug, ErrManifestUnbound)
		}
	}
	return selected, ignored, nil
}
