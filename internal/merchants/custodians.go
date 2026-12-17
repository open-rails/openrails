package merchants

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// ErrCustodianNotDeclared reports that a PSP references a custodian key no
// custodian document carries. It is always fail-closed: a PSP whose custody
// cannot be resolved must not arm, because charging it as though the gateway
// held the card is the wrong charge, not a degraded one.
var ErrCustodianNotDeclared = errors.New("merchants: custodian is not declared")

// CustodianScope is one custodian: its identity joined with its document.
type CustodianScope struct {
	ID uuid.UUID
	// Key is the merchant's name for it (the value a PSP references).
	Key string
	// Kind is the vendor (custodians registry).
	Kind        string
	Environment string
	// AccountID is the custodian-native tenant identity.
	AccountID string
	Settings  map[string]any
	// Archived custodians take no new arrangement; one no document names is
	// archived.
	Archived bool
	Revision int64
	secrets  map[string]string
}

// Secret is the value of credential key, "" when the document holds none.
func (c CustodianScope) Secret(key string) string {
	return strings.TrimSpace(c.secrets[NormalizeCredentialVersionKey(key)])
}

// CustodianIdentity is the routing tuple an inbound custodian webhook resolves
// to: which merchant owns the tenant id the event carries.
type CustodianIdentity struct {
	ID          uuid.UUID
	MerchantID  billing.MerchantID
	Key         string
	Kind        string
	Environment string
	AccountID   string
}

// CustodianScopeByKey resolves a merchant's custodian by its key.
func (s *Service) CustodianScopeByKey(ctx context.Context, id billing.MerchantID, key string) (CustodianScope, bool, error) {
	key = strings.ToLower(strings.TrimSpace(key))
	if s == nil || s.pool == nil || id.IsZero() || key == "" {
		return CustodianScope{}, false, nil
	}
	j, err := s.loadCached(ctx, id)
	if err != nil {
		return CustodianScope{}, false, err
	}
	for _, c := range j.custodians {
		if strings.EqualFold(c.Key, key) {
			return c, true, nil
		}
	}
	return CustodianScope{}, false, nil
}

// CustodianScopeByID resolves a custodian by its identity id.
func (s *Service) CustodianScopeByID(ctx context.Context, id billing.MerchantID, custodianID uuid.UUID) (CustodianScope, bool, error) {
	if s == nil || s.pool == nil || id.IsZero() || custodianID == uuid.Nil {
		return CustodianScope{}, false, nil
	}
	j, err := s.loadCached(ctx, id)
	if err != nil {
		return CustodianScope{}, false, err
	}
	c, ok := j.custodianByID(custodianID)
	return c, ok, nil
}

// CustodianScopeByIdentity resolves a merchant's custodian by its vendor
// identity (kind + tenant id) — the shape a custodian webhook carries once the
// merchant is already known. A merchant's custodians share one money class.
func (s *Service) CustodianScopeByIdentity(ctx context.Context, id billing.MerchantID, kind, accountID string) (CustodianScope, bool, error) {
	kind = custodians.Normalize(kind)
	accountID = strings.TrimSpace(accountID)
	if s == nil || s.pool == nil || id.IsZero() || kind == "" || accountID == "" {
		return CustodianScope{}, false, nil
	}
	j, err := s.loadCached(ctx, id)
	if err != nil {
		return CustodianScope{}, false, err
	}
	for _, c := range j.custodians {
		if c.Kind == kind && c.AccountID == accountID {
			return c, true, nil
		}
	}
	return CustodianScope{}, false, nil
}

// ListCustodians lists a merchant's custodians.
func (s *Service) ListCustodians(ctx context.Context, id billing.MerchantID) ([]CustodianScope, error) {
	if s == nil || s.pool == nil || id.IsZero() {
		return nil, nil
	}
	j, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	return j.custodians, nil
}

// ErrCustodianOwnedByAnotherMerchant reports that the declared (kind,
// environment, account_id) identity already belongs to a different merchant.
// The unique index would reject the write anyway — but the conflicting row
// belongs to another merchant, so without this preflight the operator sees an
// opaque constraint violation instead of "that tenant is not yours".
var ErrCustodianOwnedByAnotherMerchant = errors.New("merchants: custodian tenant is declared by another merchant")

// AssertCustodianUnowned is the custody sibling of AssertPSPUnowned: it reads
// the cross-merchant directory function before an upsert claims an identity.
// A new claim is also refused while another merchant's current custodian
// holds the tenant in the other money class: its webhooks name no class.
func (s *Service) AssertCustodianUnowned(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, kind, environment, accountID string) error {
	accountID = strings.TrimSpace(accountID)
	if q == nil || accountID == "" {
		return nil
	}
	kind = custodians.Normalize(kind)
	environment = normalizeCustodianEnvironment(environment)
	if environment == "" {
		return errors.New("merchants: custodian environment must be live or test")
	}
	owner, found, err := resolveCustodianOwner(ctx, q, kind, environment, accountID)
	if err != nil {
		return err
	}
	if found {
		if uuid.UUID(owner.MerchantID) == merchantID {
			return nil
		}
		return fmt.Errorf("custodian %s tenant %s (%s): %w", kind, accountID, environment, ErrCustodianOwnedByAnotherMerchant)
	}
	otherClass := config.ClassTest
	if environment == config.ClassTest {
		otherClass = config.ClassLive
	}
	other, found, err := resolveCustodianOwner(ctx, q, kind, otherClass, accountID)
	if err != nil || !found {
		return err
	}
	sameOrPaired, err := s.sameOrPairedMerchant(ctx, q, merchantID, other.MerchantID.UUID())
	if err != nil || sameOrPaired {
		return err
	}
	current, err := s.custodianCurrent(ctx, other)
	if err != nil {
		return err
	}
	if current {
		return fmt.Errorf("custodian %s tenant %s (%s): %w", kind, accountID, otherClass, ErrCustodianOwnedByAnotherMerchant)
	}
	return nil
}

// custodianCurrent reports whether another merchant's custodian is named by an
// unarchived document under its key.
func (s *Service) custodianCurrent(ctx context.Context, c CustodianIdentity) (bool, error) {
	set, known, err := s.foreignDocuments(ctx, c.MerchantID)
	if err != nil || !known {
		return !known, err
	}
	doc, ok := set.Custodians[strings.ToLower(c.Key)]
	if !ok || doc.Value.Archived {
		return false, nil
	}
	return custodians.Normalize(doc.Value.Kind) == c.Kind && doc.Value.Environment == c.Environment && strings.TrimSpace(doc.Value.AccountID) == c.AccountID, nil
}

// ResolveCustodiansByIdentity lists the custodians a tenant identity names, in
// either money class, live first. Custody is not a rail, so a Basis
// Theory webhook cannot route through the rail directory — but the problem is
// identical (an inbound event with a global provider-side id and no merchant
// context) and so is the answer: a lookup by the global identity key. It
// resolves the CUSTODIAN, never "the" PSP: one custodian may back several.
// Two are told apart by which class's key verifies the event.
func (s *Service) ResolveCustodiansByIdentity(ctx context.Context, kind, accountID string) ([]CustodianIdentity, error) {
	if s == nil || s.pool == nil || strings.TrimSpace(accountID) == "" {
		return nil, nil
	}
	kind = custodians.Normalize(kind)
	var out []CustodianIdentity
	for _, environment := range []string{config.ClassLive, config.ClassTest} {
		owner, found, err := resolveCustodianOwner(ctx, gen.New(s.pool), kind, environment, strings.TrimSpace(accountID))
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, owner)
		}
	}
	return out, nil
}

func resolveCustodianOwner(ctx context.Context, q *gen.Queries, kind, environment, accountID string) (CustodianIdentity, bool, error) {
	row, err := q.ResolveCustodianOwnerByIdentity(ctx, gen.ResolveCustodianOwnerByIdentityParams{
		Kind:        kind,
		Environment: &environment,
		AccountID:   accountID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return CustodianIdentity{}, false, nil
	}
	if err != nil {
		return CustodianIdentity{}, false, err
	}
	return CustodianIdentity{
		ID:          row.ID,
		MerchantID:  billing.MerchantID(row.MerchantID),
		Key:         models.DerefStr(row.Key),
		Kind:        row.Kind,
		Environment: models.DerefStr(row.Environment),
		AccountID:   models.DerefStr(row.AccountID),
	}, true, nil
}

// CustodianRoutePSPs are the live PSPs of rail, in the custodian's
// environment, that reach the custodian: the PSPs a card it holds can be
// charged through, oldest first. More than one means routing has no single
// answer.
func (s *Service) CustodianRoutePSPs(ctx context.Context, id billing.MerchantID, rail string, custodianID uuid.UUID) ([]uuid.UUID, error) {
	j, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	return j.routePSPs(rail, custodianID), nil
}

func (j joined) routePSPs(rail string, custodianID uuid.UUID) []uuid.UUID {
	custodian, ok := j.custodianByID(custodianID)
	if !ok {
		return nil
	}
	var out []uuid.UUID
	for _, p := range j.psps {
		if !p.Archived && p.Rail == rail && config.EnvironmentClass(p.Rail, p.Environment) == custodian.Environment && p.CustodianID != nil && *p.CustodianID == custodianID {
			out = append(out, p.ID)
		}
	}
	return out
}

// CustodianRouter caches one merchant's PSP and custodian routing snapshot
// across a single request so multi-card views load it at most once.
type CustodianRouter struct {
	svc    *Service
	loaded bool
	id     billing.MerchantID
	j      joined
}

// NewCustodianRouter returns a per-request router backed by s. It loads
// nothing until a neutral-vault card actually queries CustodianRoutePSPs.
func (s *Service) NewCustodianRouter() *CustodianRouter {
	if s == nil {
		return nil
	}
	return &CustodianRouter{svc: s}
}

// CustodianRoutePSPs resolves live PSPs reaching custodianID on rail using the
// cached snapshot for id, loading it once on first call.
func (r *CustodianRouter) CustodianRoutePSPs(ctx context.Context, id billing.MerchantID, rail string, custodianID uuid.UUID) ([]uuid.UUID, error) {
	if r == nil || r.svc == nil {
		return nil, nil
	}
	if !r.loaded || r.id != id {
		j, err := r.svc.load(ctx, id)
		if err != nil {
			return nil, err
		}
		r.j, r.id, r.loaded = j, id, true
	}
	return r.j.routePSPs(rail, custodianID), nil
}
