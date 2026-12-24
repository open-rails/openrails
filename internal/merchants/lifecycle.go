package merchants

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/rails"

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
	Environment       billing.MerchantEnvironment
	PairedMerchantID  *billing.MerchantID
	Status            MerchantStatus
	PermissionGroupID string // The merchant's own AuthKit permission-group id.
}

// ProvisionRequest parameterizes merchant provisioning.
type ProvisionRequest struct {
	// ID optionally preallocates the billing identity; zero generates one.
	ID billing.MerchantID
	// Slug is the name the new merchant claims.
	Slug string
	// Environment is the book environment: live (default) or test.
	Environment billing.MerchantEnvironment
	// PermissionGroupID is the merchant's own AuthKit permission-group id.
	// Required for control-plane provisioning; embedded/no-AuthKit registration
	// uses internal/db.RegisterUnboundMerchant.
	PermissionGroupID string
	// ManifestBound records, in the claim's transaction, that the standalone
	// merchant manifest created the merchant (merchants.manifest_bound_at).
	ManifestBound bool
	// ProvisionClaim records the original claim until its display names are set.
	ProvisionClaim []byte
}

// ErrPermissionGroupRequired indicates control-plane merchant provisioning
// tried to create a merchant namespace without its authkit permission-group id.
var ErrPermissionGroupRequired = errors.New("merchants: permission group required")
var ErrMerchantDeleted = errors.New("merchants: billing identity deleted")

// Service is the merchant provisioning + lifecycle service. It owns
// the billing.merchants directory rows (billing buckets) and per-merchant
// secrets. Control-plane callers create/resolve the AuthKit permission-group and
// pass its id explicitly; this service never creates AuthKit authority itself.
type Service struct {
	custodianTransports custodians.Transports
	pool                *db.Pool
	database            *db.DB
	// Changed hears each committed change to a merchant's directory entry.
	Changed func(billing.MerchantID)
	// Retired hears each committed merchant retirement/deletion (SoftDelete,
	// Purge, DeleteUnused) so opt-in cross-merchant subscribers (such as the
	// network schema) can revoke links and mark provisioned cards removed.
	Retired func(context.Context, billing.MerchantID) error
	// config is the merchants' configuration: their documents in a file or
	// Vault.
	config *merchantdocs.Cache
	// fakeProviders are the static fake providers wired beside this deployment's
	// PSPs (e.g. test transports); bootFakeProviders caches config.FakeProviders
	// from boot when effectiveConfigFn is unset.
	fakeProviders     []string
	bootFakeProviders []string
	effectiveConfigFn func() *billing.Config
	// rails is the runtime-wired rail capability registry; nil falls back to
	// rails.DefaultStatic() for static descriptor capabilities.
	rails *rails.Registry
	// custodians is the runtime-wired custodian capability registry; nil falls
	// back to custodians.DefaultStatic() for static descriptor capabilities.
	custodians *custodians.Registry
	// destructive gates the merchant purge; nil denies (the gate fails closed).
	destructive *destructive.Gate
	// platformEraser queues erasure of platform-held credentials before a
	// merchant purge may delete local rows; merchant-owned vaults stay untouched.
	platformEraser func(context.Context, billing.MerchantID) (int, error)
	// jobs queues a purge's secret cleanup and event store deletion with the
	// purge.
	jobs *db.DB
	// clock bounds rotated webhook secrets (SEC-29).
	clock clockwork.Clock
	// fingerprints keys the stored fingerprint of each PSP's account
	// credential; nil compares declared credentials in memory instead.
	fingerprints *CredentialFingerprinter
	// platformVault is the operator's card vault; nil refuses platform
	// card custody. platformMu guards dynamic updates to platformVault and platformKV.
	platformMu     sync.RWMutex
	platformVault  *billing.CardVaultConfig
	platformKV     *vault.KVv2Adapter
	platformPrefix string
	// directCard is true when deployment pci_compliance is saq_d; directCardFn,
	// when set, reads live deployment configuration.
	directCard   bool
	directCardFn func() bool
	cache        merchantCache
	Log          *slog.Logger
}

// WithDirectCard installs a live reader for deployment pci_compliance: saq_d.
func (s *Service) WithDirectCard(fn func() bool) *Service {
	if s != nil {
		s.directCardFn = fn
	}
	return s
}

func (s *Service) isDirectCardEnabled() bool {
	if s == nil {
		return false
	}
	if s.directCardFn != nil {
		return s.directCardFn()
	}
	return s.directCard
}

// UpdatePlatformVault swaps the operator's hosted card vault configuration and
// Vault KV adapter live after a deployment configuration reload.
func (s *Service) UpdatePlatformVault(cfg *billing.CardVaultConfig, kv *vault.KVv2Adapter) {
	if s == nil {
		return
	}
	s.platformMu.Lock()
	if cfg != nil && *cfg != (billing.CardVaultConfig{}) {
		v := *cfg
		s.platformVault = &v
	} else {
		s.platformVault = nil
	}
	s.platformKV = kv
	s.platformMu.Unlock()
}

func (s *Service) currentPlatformVault() (*billing.CardVaultConfig, *vault.KVv2Adapter) {
	if s == nil {
		return nil, nil
	}
	s.platformMu.RLock()
	defer s.platformMu.RUnlock()
	if s.platformVault == nil {
		return nil, s.platformKV
	}
	v := *s.platformVault
	return &v, s.platformKV
}

// WithDestructivePolicy wires the destructive-action gate the merchant purge
// must clear. Without it, Purge refuses.
func (s *Service) WithDestructivePolicy(p *destructive.Gate) *Service {
	if s != nil && p != nil {
		s.destructive = p
	}
	return s
}

// WithPlatformCredentialEraser wires the platform-vault erasure producer used
// by Purge to erase platform-held credentials before deleting merchant rows.
func (s *Service) WithPlatformCredentialEraser(fn func(context.Context, billing.MerchantID) (int, error)) *Service {
	if s != nil {
		s.platformEraser = fn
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
	service.bootFakeProviders = config.FakeProviders(cfg)
	if v := cfg.CardVault; v != (billing.CardVaultConfig{}) {
		service.platformVault = &v
	}
	service.platformPrefix = cfg.Vault.ScopePrefix
	service.directCard = config.DirectCardEnabled(cfg)
	return service, nil
}

// NewDirectoryService builds a directory-only Service: merchant provisioning +
// lookup over billing.merchants, with no secret store (scoped credential
// lookups are unavailable). It is the lifecycle
// slice the control-plane provisioning seam needs.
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
	env, err := billing.NormalizeMerchantEnvironment(req.Environment)
	if err != nil {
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
	if err := gen.New(tx).InsertMerchant(ctx, gen.InsertMerchantParams{ID: id, Slug: slug, Environment: string(env), GroupID: groupID, ProvisionClaim: req.ProvisionClaim}); err != nil {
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
	s.InvalidateCache(billing.MerchantID(id))
	return s.merchantByGroupID(ctx, groupID)
}

// merchantByGroupID includes deleted rows so the same group cannot silently
// acquire a new billing identity after deletion.
func (s *Service) merchantByGroupID(ctx context.Context, groupID string) (*Merchant, error) {
	row, err := s.database.Gen(ctx).GetMerchantByGroupID(ctx, groupID)
	m, err := toMerchant(row.ID, row.Slug, row.Status, row.PermissionGroupID, row.Environment, row.PairedMerchantID, err)
	if err == nil && m.Status != StatusActive {
		return nil, ErrMerchantDeleted
	}
	return m, err
}

// Pair links a live merchant book and its test twin under one shared slug.
// Pairing is idempotent when the two books are already paired to each other.
func (s *Service) Pair(ctx context.Context, first, second billing.MerchantID) error {
	if first.IsZero() || second.IsZero() || first == second {
		return fmt.Errorf("%w: pairing requires two distinct merchants", billing.ErrInvalid)
	}
	a, b := first.UUID(), second.UUID()
	if strings.Compare(a.String(), b.String()) > 0 {
		a, b = b, a
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := gen.New(tx)
	rowA, err := q.GetMerchantDirectoryByID(ctx, a)
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.ErrMerchantNotFound
	}
	if err != nil {
		return err
	}
	rowB, err := q.GetMerchantDirectoryByID(ctx, b)
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.ErrMerchantNotFound
	}
	if err != nil {
		return err
	}
	if rowA.Slug != rowB.Slug {
		return fmt.Errorf("%w: paired books must share a slug (%q vs %q)", billing.ErrConflict, rowA.Slug, rowB.Slug)
	}
	if rowA.Environment == rowB.Environment {
		return fmt.Errorf("%w: paired books must be live and test, not both %s", billing.ErrConflict, rowA.Environment)
	}
	if rowA.PairedMerchantID != nil && *rowA.PairedMerchantID != b {
		return fmt.Errorf("%w: merchant %s is already paired to another book", billing.ErrConflict, a)
	}
	if rowB.PairedMerchantID != nil && *rowB.PairedMerchantID != a {
		return fmt.Errorf("%w: merchant %s is already paired to another book", billing.ErrConflict, b)
	}
	if rowA.PairedMerchantID != nil && *rowA.PairedMerchantID == b && rowB.PairedMerchantID != nil && *rowB.PairedMerchantID == a {
		return nil
	}
	if err := q.SetMerchantPairedID(ctx, gen.SetMerchantPairedIDParams{ID: a, PairedMerchantID: b}); err != nil {
		return err
	}
	if err := q.SetMerchantPairedID(ctx, gen.SetMerchantPairedIDParams{ID: b, PairedMerchantID: a}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.InvalidateCache(first)
	s.InvalidateCache(second)
	return nil
}

func (s *Service) changed(id billing.MerchantID) {
	s.InvalidateCache(id)
	if s.Changed != nil {
		s.Changed(id)
	}
}

func (s *Service) retired(ctx context.Context, id billing.MerchantID) error {
	s.InvalidateCache(id)
	if s == nil || s.Retired == nil {
		return nil
	}
	return s.Retired(ctx, id)
}

// Get returns the merchant directory row by id.
func (s *Service) Get(ctx context.Context, id billing.MerchantID) (*Merchant, error) {
	return s.merchantByID(ctx, id)
}

// DirectoryRef is a merchant's public-facing directory identity: its name, the
// human-readable name an operator gave it, and its AuthKit group.
type DirectoryRef struct {
	ID               billing.MerchantID
	Slug             string
	Environment      billing.MerchantEnvironment
	PairedMerchantID *billing.MerchantID
	DisplayName      string
	GroupID          string
}

func normalizeSlug(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func pairedMerchantID(raw *uuid.UUID) *billing.MerchantID {
	if raw == nil || *raw == uuid.Nil {
		return nil
	}
	id := billing.MerchantID(*raw)
	return &id
}

// toMerchant maps a directory row read with err; no row is billing.ErrMerchantNotFound.
func toMerchant(id uuid.UUID, slug, status string, groupID *string, environment string, pairedID *uuid.UUID, err error) (*Merchant, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, billing.ErrMerchantNotFound
	}
	if err != nil {
		return nil, err
	}
	env := billing.MerchantEnvironment(environment)
	if env == "" {
		env = billing.MerchantEnvironmentLive
	}
	m := &Merchant{
		ID:               billing.MerchantID(id),
		Slug:             slug,
		Environment:      env,
		PairedMerchantID: pairedMerchantID(pairedID),
		Status:           MerchantStatus(status),
	}
	if groupID != nil {
		m.PermissionGroupID = *groupID
	}
	return m, nil
}

func (s *Service) merchantByID(ctx context.Context, id billing.MerchantID) (*Merchant, error) {
	row, err := s.database.Gen(ctx).GetMerchantDirectoryByID(ctx, id.UUID())
	return toMerchant(row.ID, row.Slug, row.Status, row.PermissionGroupID, row.Environment, row.PairedMerchantID, err)
}

// WithRails wires the rail registry whose adapters probe a PSP's credentials
// with its provider.
func (s *Service) WithRails(reg *rails.Registry) *Service {
	if s != nil {
		s.rails = reg
	}
	return s
}

// errRailsNotWired refuses a credential probe on a service built without a
// rail registry: arming unprobed credentials is never the fallback.
var errRailsNotWired = errors.New("merchants: no rail registry is wired, so credentials cannot be probed")

func (s *Service) railsRegistry() (*rails.Registry, error) {
	if s == nil || s.rails == nil {
		return nil, errRailsNotWired
	}
	return s.rails, nil
}

// WithCustodians wires the runtime custodian capability registry used for
// read-only credential probes and custodian-specific metadata.
func (s *Service) WithCustodians(reg *custodians.Registry) *Service {
	if s != nil {
		s.custodians = reg
	}
	return s
}

// Custodians returns the wired runtime custodian capability registry, or nil if
// none was installed.
func (s *Service) Custodians() *custodians.Registry {
	if s == nil {
		return nil
	}
	return s.custodians
}

func (s *Service) custodiansRegistry() *custodians.Registry {
	if s != nil && s.custodians != nil {
		return s.custodians
	}
	return custodians.DefaultStatic()
}

// WithCustodianTransports installs the map of test HTTP transports keyed by
// custodian kind.
func (s *Service) WithCustodianTransports(transports map[string]http.RoundTripper) *Service {
	if s == nil {
		return nil
	}
	for kind, transport := range transports {
		s.custodianTransports = s.custodianTransports.With(kind, transport)
	}
	return s
}

func (s *Service) custodianTransport(kind string) http.RoundTripper {
	if s == nil {
		return nil
	}
	return s.custodianTransports.TransportFor(kind)
}
