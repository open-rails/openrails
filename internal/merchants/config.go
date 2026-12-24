package merchants

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/open-rails/openrails/internal/booktag"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

// joined is one merchant's identities joined with its documents.
type joined struct {
	set        merchantdocs.Set
	psps       []PSPScope // oldest first
	custodians []CustodianScope
}

// load joins the merchant's PSP and custodian identities with its documents,
// reading identity rows fresh from PostgreSQL.
func (s *Service) load(ctx context.Context, id billing.MerchantID) (joined, error) {
	if s == nil || s.pool == nil || s.config == nil {
		return joined{}, errors.New("merchants: merchant configuration unavailable")
	}
	if id.IsZero() {
		return joined{}, errors.New("merchants: a merchant is required")
	}
	set, err := s.config.Get(ctx, id)
	if err != nil {
		return joined{}, err
	}
	return s.join(ctx, id, set)
}

// loadCached joins the merchant's PSP and custodian identities with its
// documents using any request-scoped snapshot first, then the write-invalidated
// identity cache before falling back to PostgreSQL.
func (s *Service) loadCached(ctx context.Context, id billing.MerchantID) (joined, error) {
	if snap, ok := joinedFromContext(ctx, id); ok {
		return snap, nil
	}
	if s == nil || s.pool == nil || s.config == nil {
		return joined{}, errors.New("merchants: merchant configuration unavailable")
	}
	if id.IsZero() {
		return joined{}, errors.New("merchants: a merchant is required")
	}
	set, err := s.config.Get(ctx, id)
	if err != nil {
		return joined{}, err
	}
	if pspRows, custodianRows, ok := s.cache.getIdentities(id); ok {
		return s.assembleJoined(id, set, pspRows, custodianRows), nil
	}
	seen := s.cache.generationOf(id)
	pspRows, custodianRows, err := s.fetchIdentityRows(ctx, id)
	if err != nil {
		return joined{}, err
	}
	s.cache.setIdentities(id, pspRows, custodianRows, seen)
	return s.assembleJoined(id, set, pspRows, custodianRows), nil
}

// join joins the merchant's PSP and custodian identities with set.
func (s *Service) join(ctx context.Context, id billing.MerchantID, set merchantdocs.Set) (joined, error) {
	pspRows, custodianRows, err := s.fetchIdentityRows(ctx, id)
	if err != nil {
		return joined{}, err
	}
	return s.assembleJoined(id, set, pspRows, custodianRows), nil
}

func (s *Service) fetchIdentityRows(ctx context.Context, id billing.MerchantID) ([]gen.BillingPsp, []gen.BillingCardVault, error) {
	// Read once here, with the connection the load already holds, so a provider
	// write never waits on the pool for the book id.
	booktag.Ensure(id.UUID(), s.database.GenDirectory()).Tag(ctx)
	var pspRows []gen.BillingPsp
	var custodianRows []gen.BillingCardVault
	if err := s.database.RunInMerchantConn(merchant.WithID(ctx, id), func(ctx context.Context) error {
		q := s.database.Gen(ctx)
		var err error
		if pspRows, err = q.ListPSPsForMerchant(ctx, id.UUID()); err != nil {
			return err
		}
		custodianRows, err = q.ListCustodiansForMerchant(ctx, id.UUID())
		return err
	}); err != nil {
		return nil, nil, fmt.Errorf("merchants: load PSP identities: %w", err)
	}
	return pspRows, custodianRows, nil
}

func (s *Service) assembleJoined(id billing.MerchantID, set merchantdocs.Set, pspRows []gen.BillingPsp, custodianRows []gen.BillingCardVault) joined {
	out := joined{set: set}
	custodianIDs := map[string]uuid.UUID{}
	pv, _ := s.currentPlatformVault()
	for _, row := range custodianRows {
		scope := CustodianScope{ID: row.ID, Key: models.DerefStr(row.Key), Kind: row.Kind, Environment: models.DerefStr(row.Environment), AccountID: models.DerefStr(row.AccountID), Archived: true}
		if doc, ok := set.Custodians[strings.ToLower(scope.Key)]; ok && custodianDocNames(doc.Value, scope) {
			scope.Settings, scope.Archived, scope.Revision, scope.secrets = doc.Value.Settings, doc.Value.Archived, doc.Revision, normalizedKeys(doc.Value.Secrets)
			custodianIDs[strings.ToLower(scope.Key)] = row.ID
		}
		if desc, ok := custodians.DescriptorOf(row.Kind); ok && desc.Hosted && scope.Key == config.PlatformCustodianKey && pv != nil && scope.AccountID == config.PlatformCustodianAccountID(pv, id.UUID()) {
			scope.Archived = false
			custodianIDs[config.PlatformCustodianKey] = row.ID
		}
		out.custodians = append(out.custodians, scope)
	}
	for _, row := range pspRows {
		scope := PSPScope{
			ID: row.ID, Rail: row.Rail, Environment: row.Environment, AccountID: row.AccountID, Key: row.Key,
			Archived: true, Superseded: row.SupersededAt != nil, DuplicateAccount: row.CredentialDuplicateAt != nil,
			CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, ValidatedAt: row.CredentialsValidatedAt,
		}
		if row.WebhookEndpointID != nil {
			scope.WebhookEndpointID = *row.WebhookEndpointID
		}
		if doc, ok := set.PSPs[strings.ToLower(row.Key)]; ok && row.SupersededAt == nil && pspDocNames(doc.Value, row) {
			scope.applyDocument(doc)
			if cid, ok := custodianIDs[scope.Custodian]; ok {
				scope.CustodianID = &cid
			}
		}
		out.psps = append(out.psps, scope)
	}
	return out
}

func (scope *PSPScope) applyDocument(doc merchantdocs.Doc[merchantdocs.PSP]) {
	p := doc.Value
	scope.Declared = true
	scope.Environment = p.Environment
	scope.Settings, scope.Archived, scope.secrets = p.Settings, p.Archived, normalizedKeys(p.Secrets)
	scope.TakesNewPayments = p.TakesNewPayments && !p.Archived
	scope.Revision = doc.Revision
	if !doc.UpdatedAt.IsZero() {
		scope.UpdatedAt = doc.UpdatedAt
	}
	if !scope.DuplicateAccount {
		scope.WebhookSecretRing = resolveWebhookRing(p, scope.UpdatedAt)
	}
	scope.Custodian = strings.ToLower(strings.TrimSpace(p.Custodian))
}

// pspDocNames reports whether a document names the row's identity: its rail,
// money class and account. Every non-live environment is one class.
func pspDocNames(p merchantdocs.PSP, row gen.BillingPsp) bool {
	return strings.EqualFold(p.Rail, row.Rail) && config.LiveEnvironment(p.Rail, p.Environment) == row.Live && strings.TrimSpace(p.AccountID) == row.AccountID
}

func custodianDocNames(c merchantdocs.Custodian, vault CustodianScope) bool {
	return strings.EqualFold(c.Kind, vault.Kind) && c.Environment == vault.Environment && strings.TrimSpace(c.AccountID) == vault.AccountID
}

func normalizedKeys(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[NormalizeCredentialVersionKey(k)] = v
	}
	return out
}

// live are the PSPs that take new work on rail ("" any), newest first.
func (j joined) live(rail string) []PSPScope {
	var out []PSPScope
	for _, p := range slices.Backward(j.psps) {
		if !p.Archived && (rail == "" || p.Rail == rail) {
			out = append(out, p)
		}
	}
	return out
}

func (j joined) byID(id uuid.UUID) (PSPScope, bool) {
	for _, p := range j.psps {
		if p.ID == id {
			return p, true
		}
	}
	return PSPScope{}, false
}

func (j joined) custodianByID(id uuid.UUID) (CustodianScope, bool) {
	for _, c := range j.custodians {
		if c.ID == id {
			return c, true
		}
	}
	return CustodianScope{}, false
}
