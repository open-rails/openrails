package merchants

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/merchantdocs"

	"github.com/open-rails/openrails/billing"
)

// MerchantStatus mirrors billing.merchants.status.
type MerchantStatus string

const (
	StatusActive  MerchantStatus = "active"
	StatusDeleted MerchantStatus = "deleted"
)

// Merchant is the directory view of a row in billing.merchants.
type Merchant struct {
	ID                billing.MerchantID
	Slug              string
	Status            MerchantStatus
	PermissionGroupID string // The merchant's own AuthKit permission-group id (#567).
}

// ProvisionRequest parameterizes merchant provisioning.
type ProvisionRequest struct {
	// ID optionally preallocates the billing identity; zero generates one.
	ID billing.MerchantID
	// Slug is the name the new merchant claims.
	Slug string
	// PermissionGroupID is the merchant's own AuthKit permission-group id (#567).
	// Required for control-plane provisioning; embedded/no-AuthKit registration
	// uses internal/db.RegisterUnboundMerchant.
	PermissionGroupID string
	// ManifestBound records, in the claim's transaction, that the standalone
	// merchant manifest created the merchant (merchants.manifest_bound_at).
	ManifestBound bool
}

// ErrPermissionGroupRequired indicates control-plane merchant provisioning
// tried to create a merchant namespace without its authkit permission-group id.
var ErrPermissionGroupRequired = errors.New("merchants: permission group required")
var ErrMerchantDeleted = errors.New("merchants: billing identity deleted")

// Service is the merchant provisioning + lifecycle service (issue #225). It owns
// the billing.merchants directory rows (billing buckets) and per-merchant
// secrets. Control-plane callers create/resolve the AuthKit permission-group and
// pass its id explicitly; this service never creates AuthKit authority itself.
type Service struct {
	basisTheoryTransport http.RoundTripper
	StripeClients        *stripeapi.Factory
	pool                 *db.Pool
	database             *db.DB
	// Changed hears each committed change to a merchant's directory entry.
	Changed func(billing.MerchantID)
	// config is the merchants' configuration: their documents in a file or
	// Vault.
	config *merchantdocs.Cache
	// fakeProviders are the fake providers wired beside this deployment's
	// PSPs: with any, a live PSP is refused.
	fakeProviders []string
	// nmiWire points credential probes at the runtime's NMI gateway and
	// transport, as every NMI client it builds.
	nmiWire func(*nmi.NMIClient)
	// dataLinkURL is the loopback fake DataLink (Deps.ProviderEndpoints),
	// which CCBill credential probes read as every DataLink client does.
	dataLinkURL string
	// dataLinkPacing keeps CCBill accounts' probe slots, shared by every
	// instance (ccbill.ProbeInterval).
	dataLinkPacing ccbill.Pacing
	// destructive gates the merchant purge; nil denies (the gate fails closed).
	destructive *destructive.Gate
	// jobs queues a purge's secret cleanup and event store deletion with the
	// purge.
	jobs *db.DB
	// clock bounds rotated webhook secrets (SEC-29).
	clock clockwork.Clock
	// fingerprints keys the stored fingerprint of each PSP's account
	// credential; nil compares declared credentials in memory instead.
	fingerprints *CredentialFingerprinter
	// platformVault is the operator's card vault; nil refuses platform
	// card custody.
	platformVault  *billing.CardVaultConfig
	platformKV     *vault.KVv2Adapter
	platformPrefix string
	Log            *slog.Logger
}

// WithDestructivePolicy wires the destructive-action gate the merchant purge
// must clear. Without it, Purge refuses.
func (s *Service) WithDestructivePolicy(p *destructive.Gate) *Service {
	if s != nil && p != nil {
		s.destructive = p
	}
	return s
}

// NewService builds the lifecycle service over the merchants' configuration,
// with the platform vault and fake providers cfg names.
func NewService(logger *slog.Logger, pool *db.Pool, configuration *merchantdocs.Cache, cfg *billing.Config) (*Service, error) {
	if pool == nil {
		return nil, errors.New("merchants: pgx pool is required")
	}
	if configuration == nil {
		return nil, errors.New("merchants: merchant configuration is required")
	}
	if cfg == nil {
		return nil, errors.New("merchants: the engine configuration is required")
	}
	service, err := NewDirectoryService(logger, pool)
	if err != nil {
		return nil, err
	}
	service.config = configuration
	service.fakeProviders = config.FakeProviders(cfg)
	if v := cfg.CardVault; v != (billing.CardVaultConfig{}) {
		service.platformVault = &v
	}
	service.platformPrefix = cfg.Vault.ScopePrefix
	return service, nil
}

// NewDirectoryService builds a directory-only Service: merchant provisioning +
// lookup over billing.merchants, with no secret store (scoped credential
// lookups are unavailable). It is the lifecycle
// slice the control-plane provisioning seam needs (#738).
func NewDirectoryService(logger *slog.Logger, pool *db.Pool) (*Service, error) {
	if pool == nil {
		return nil, errors.New("merchants: pgx pool is required")
	}
	database, err := db.NewWithPGXPool(logger, pool.Raw(), pool.Schema())
	if err != nil {
		return nil, err
	}
	return &Service{pool: pool, database: database, Log: logger}, nil
}

// Config is the merchants' configuration; nil on a directory-only Service.
func (s *Service) Config() *merchantdocs.Cache {
	if s == nil {
		return nil
	}
	return s.config
}

// WithConfig lets a directory-only Service read display names.
func (s *Service) WithConfig(configuration *merchantdocs.Cache) *Service {
	if s != nil {
		s.config = configuration
	}
	return s
}

// Provision claims req.Slug for a new merchant bound to req.PermissionGroupID.
// bind runs first, in the same transaction, and creates that group, so a claim
// that fails leaves no group behind. A name held by another merchant is
// ErrMerchantNameTaken.
func (s *Service) Provision(ctx context.Context, req ProvisionRequest, bind func(context.Context, pgx.Tx) error) (*Merchant, error) {
	slug := normalizeSlug(req.Slug)
	if err := billing.ValidateMerchantSlug(slug); err != nil {
		return nil, err
	}
	groupID := strings.TrimSpace(req.PermissionGroupID)
	if groupID == "" {
		return nil, ErrPermissionGroupRequired
	}
	id := req.ID.UUID()
	if req.ID.IsZero() {
		var err error
		if id, err = uuid.NewV7(); err != nil {
			return nil, err
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if bind != nil {
		if err := bind(ctx, tx); err != nil {
			return nil, err
		}
	}
	if err := gen.New(tx).InsertMerchant(ctx, gen.InsertMerchantParams{ID: id, Slug: slug, GroupID: groupID}); err != nil {
		return nil, fmt.Errorf("merchants: provision %q: %w", slug, nameClaimError(err))
	}
	if req.ManifestBound {
		if err := gen.New(tx).MarkMerchantManifestBound(ctx, id); err != nil {
			return nil, fmt.Errorf("merchants: provision %q: %w", slug, err)
		}
	}
	if err := eventlog.EnsureStream(ctx, gen.New(tx), id); err != nil {
		return nil, fmt.Errorf("merchants: provision %q: %w", slug, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.merchantByGroupID(ctx, groupID)
}

// merchantByGroupID includes deleted rows so the same group cannot silently
// acquire a new billing identity after deletion.
func (s *Service) merchantByGroupID(ctx context.Context, groupID string) (*Merchant, error) {
	row, err := s.database.Gen(ctx).GetMerchantByGroupID(ctx, groupID)
	m, err := toMerchant(row.ID, row.Slug, row.Status, row.PermissionGroupID, err)
	if err == nil && m.Status != StatusActive {
		return nil, ErrMerchantDeleted
	}
	return m, err
}

func (s *Service) changed(id billing.MerchantID) {
	if s.Changed != nil {
		s.Changed(id)
	}
}

// Get returns the merchant directory row by id.
func (s *Service) Get(ctx context.Context, id billing.MerchantID) (*Merchant, error) {
	return s.merchantByID(ctx, id)
}

// GetByGroupID selects the billing identity already authorized by the caller.
func (s *Service) GetByGroupID(ctx context.Context, groupID string) (*Merchant, error) {
	if strings.TrimSpace(groupID) == "" {
		return nil, ErrPermissionGroupRequired
	}
	return s.merchantByGroupID(ctx, groupID)
}

// DirectoryRef is a merchant's public-facing directory identity: its name, the
// human-readable name an operator gave it, and its AuthKit group.
type DirectoryRef struct {
	ID          billing.MerchantID
	Slug        string
	DisplayName string
	GroupID     string
}

func normalizeSlug(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// toMerchant maps a directory row read with err; no row is billing.ErrMerchantNotFound.
func toMerchant(id uuid.UUID, slug, status string, groupID *string, err error) (*Merchant, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, billing.ErrMerchantNotFound
	}
	if err != nil {
		return nil, err
	}
	m := &Merchant{ID: billing.MerchantID(id), Slug: slug, Status: MerchantStatus(status)}
	if groupID != nil {
		m.PermissionGroupID = *groupID
	}
	return m, nil
}

func (s *Service) merchantByID(ctx context.Context, id billing.MerchantID) (*Merchant, error) {
	row, err := s.database.Gen(ctx).GetMerchantDirectoryByID(ctx, id.UUID())
	return toMerchant(row.ID, row.Slug, row.Status, row.PermissionGroupID, err)
}

// WithDataLinkPacing keeps CCBill credential probes' slots where every
// DataLink client keeps its own.
func (s *Service) WithDataLinkPacing(p ccbill.Pacing) *Service {
	if s != nil {
		s.dataLinkPacing = p
	}
	return s
}

// WithNMIWire points credential probes at the runtime's NMI gateway.
func (s *Service) WithNMIWire(wire func(*nmi.NMIClient)) *Service {
	if s != nil {
		s.nmiWire = wire
	}
	return s
}

// WithDataLinkURL points CCBill credential probes at a loopback fake DataLink
// (Deps.ProviderEndpoints); "" is CCBill's.
func (s *Service) WithDataLinkURL(url string) *Service {
	if s != nil {
		s.dataLinkURL = url
	}
	return s
}
