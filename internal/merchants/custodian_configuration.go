package merchants

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// CardVaultStats summarizes active vaulted cards and distinct customers for
// every card vault of the merchant: declared external vaults, the hosted
// platform vault when registered, and each direct-card PSP's built-in
// self-scoped vault (never CCBill or Solana).
func (s *Service) CardVaultStats(ctx context.Context, mid billing.MerchantID) ([]billing.CardVaultStats, error) {
	j, err := s.load(ctx, mid)
	if err != nil {
		return nil, err
	}
	var usageRows []gen.ListActiveCardVaultUsageRow
	if err := s.database.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		var err error
		usageRows, err = s.database.Gen(ctx).ListActiveCardVaultUsage(ctx, mid.UUID())
		return err
	}); err != nil {
		return nil, err
	}
	byCustodian := make(map[uuid.UUID]gen.ListActiveCardVaultUsageRow, len(usageRows))
	byPSP := make(map[uuid.UUID]gen.ListActiveCardVaultUsageRow, len(usageRows))
	for _, row := range usageRows {
		byCustodian[row.CardVaultID] = row
		if row.PspID != nil {
			byPSP[*row.PspID] = row
		}
	}
	out := make([]billing.CardVaultStats, 0, len(j.custodians)+len(j.psps))
	for _, c := range j.custodians {
		u := byCustodian[c.ID]
		accountID := c.AccountID
		if desc, ok := custodians.DescriptorOf(c.Kind); ok && desc.Hosted {
			accountID = ""
		}
		out = append(out, billing.CardVaultStats{
			Key:                  c.Key,
			Kind:                 billing.CardVaultStatsKind(c.Kind),
			BuiltIn:              false,
			Environment:          billing.Environment(c.Environment),
			AccountID:            accountID,
			Archived:             c.Archived,
			PaymentMethodsCount:  u.PaymentMethodsCount,
			UniqueCustomersCount: u.UniqueCustomersCount,
		})
	}
	for _, p := range j.psps {
		if !storesCards(p.Rail) {
			continue
		}
		u := byPSP[p.ID]
		pspID := billing.PSPID(p.ID)
		out = append(out, billing.CardVaultStats{
			Key:                  p.Key,
			Kind:                 billing.CardVaultStatsKind(p.Rail),
			BuiltIn:              true,
			PSPID:                &pspID,
			Rail:                 billing.Rail(p.Rail),
			Environment:          billing.Environment(p.Environment),
			AccountID:            p.AccountID,
			Archived:             p.Archived,
			PaymentMethodsCount:  u.PaymentMethodsCount,
			UniqueCustomersCount: u.UniqueCustomersCount,
		})
	}
	slices.SortFunc(out, func(a, b billing.CardVaultStats) int {
		if a.BuiltIn != b.BuiltIn {
			if !a.BuiltIn {
				return -1
			}
			return 1
		}
		if c := strings.Compare(a.Key, b.Key); c != 0 {
			return c
		}
		if c := strings.Compare(string(a.Kind), string(b.Kind)); c != 0 {
			return c
		}
		return strings.Compare(a.AccountID, b.AccountID)
	})
	return out, nil
}

func projectCustodianCredentials(kind string, hasSecret func(string) bool) map[string]billing.PSPCredential {
	credentials := map[string]billing.PSPCredential{}
	if descriptor, ok := custodians.Get(kind); ok {
		for _, slot := range descriptor.Secrets {
			if slot.MerchantWritable {
				credentials[slot.Name] = billing.PSPCredential{
					Configured: hasSecret(slot.Name),
					Required:   slot.Required,
				}
			}
		}
	}
	return credentials
}

func projectCustodianDoc(key string, doc merchantdocs.Doc[merchantdocs.Custodian]) billing.CardVault {
	c := doc.Value
	return billing.CardVault{
		Key:         key,
		Kind:        billing.CardVaultKind(c.Kind),
		Environment: billing.Environment(c.Environment),
		AccountID:   c.AccountID,
		Settings:    maps.Clone(c.Settings),
		Credentials: projectCustodianCredentials(c.Kind, func(name string) bool {
			return strings.TrimSpace(c.Secrets[name]) != ""
		}),
		Archived: c.Archived,
		Revision: doc.Revision,
	}
}

// CustodianConfigurations projects only the selected merchant's own vaults;
// platform custody has a separate deployment-owned configuration boundary.
func (s *Service) CustodianConfigurations(ctx context.Context, merchant billing.MerchantID) ([]billing.CardVault, error) {
	scopes, err := s.ListCustodians(ctx, merchant)
	if err != nil {
		return nil, err
	}
	out := make([]billing.CardVault, 0, len(scopes))
	for _, scope := range scopes {
		if desc, ok := custodians.DescriptorOf(scope.Kind); ok && desc.Hosted {
			continue
		}
		out = append(out, billing.CardVault{
			Key:         scope.Key,
			Kind:        billing.CardVaultKind(scope.Kind),
			Environment: billing.Environment(scope.Environment),
			AccountID:   scope.AccountID,
			Settings:    maps.Clone(scope.Settings),
			Credentials: projectCustodianCredentials(scope.Kind, func(name string) bool { return scope.Secret(name) != "" }),
			Archived:    scope.Archived,
			Revision:    scope.Revision,
		})
	}
	slices.SortFunc(out, func(a, b billing.CardVault) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

func (s *Service) validatePSPCustodian(ctx context.Context, mid billing.MerchantID, rail, environment, key string) error {
	if key == "" {
		return nil
	}
	if !storesCards(rail) {
		return apperr.Invalidf("a %s PSP stores no cards", rail).WithParam("card_vault")
	}
	if key == config.PlatformCustodianKey {
		proxy, _ := custodians.DescriptorOf(models.CustodianPlatform)
		pv, _ := s.currentPlatformVault()
		if pv == nil {
			return ErrPlatformVaultUnavailable
		}
		if !proxy.SupportsRail(models.Rail(rail)) {
			return apperr.Invalidf("the hosted vault cannot present cards to a %s account", rail).WithParam("card_vault")
		}
		return nil
	}
	if !merchantdocs.KeyShape.MatchString(key) {
		return apperr.Invalidf("card_vault must name this merchant's declared vault").WithParam("card_vault")
	}
	scope, found, err := s.CustodianScopeByKey(ctx, mid, key)
	if err != nil {
		return err
	}
	if !found || scope.Archived || scope.Environment != config.EnvironmentClass(rail, environment) {
		return apperr.Invalidf("card_vault must be active in the PSP's environment").WithParam("card_vault")
	}
	descriptor, ok := custodians.Get(scope.Kind)
	if !ok || !descriptor.SupportsRail(models.Rail(rail)) {
		return apperr.Invalidf("card_vault cannot charge through this PSP rail").WithParam("card_vault")
	}
	return nil
}

func (s *Service) SetCustodianConfiguration(ctx context.Context, mid billing.MerchantID, key string, request billing.SetCardVaultParams) (billing.CardVault, error) {
	var zero billing.CardVault
	if !s.config.Writable() {
		return zero, ErrConfigReadOnly
	}
	if !merchantdocs.KeyShape.MatchString(key) || key == config.PlatformCustodianKey {
		return zero, apperr.Invalidf("a merchant custodian key is required").WithParam("key")
	}
	if request.ExpectedRevision < 0 {
		return zero, apperr.Invalidf("expected_revision must not be negative").WithParam("expected_revision")
	}
	descriptor, ok := custodians.Get(string(request.Kind))
	if !ok {
		return zero, apperr.Invalidf("self-service custody requires a supported custodian").WithParam("kind")
	}
	verifier, ok := custodians.As[custodians.CredentialVerifier](s.custodiansRegistry(), descriptor.Kind)
	if !ok {
		return zero, apperr.Invalidf("self-service custody requires a custodian that supports credential verification").WithParam("kind")
	}
	if request.Environment != config.ClassLive && request.Environment != config.ClassTest {
		return zero, apperr.Invalidf("environment must be live or test").WithParam("environment")
	}
	if request.AccountID == "" || strings.TrimSpace(request.AccountID) != request.AccountID {
		return zero, apperr.Invalidf("account_id is required").WithParam("account_id")
	}
	set, err := s.config.Reload(ctx, mid)
	if err != nil {
		return zero, err
	}
	held := set.Custodians[key]
	if held.Revision != request.ExpectedRevision {
		return zero, RevisionMismatch("custodian", request.ExpectedRevision, held.Revision)
	}
	if scope, found, err := s.CustodianScopeByKey(ctx, mid, key); err != nil {
		return zero, err
	} else if found && (scope.Kind != string(request.Kind) || scope.Environment != string(request.Environment) || scope.AccountID != request.AccountID) {
		return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "custodian identity is immutable; configure another key")
	}
	next := merchantdocs.Custodian{Kind: descriptor.Kind, Environment: string(request.Environment), AccountID: request.AccountID, Settings: maps.Clone(held.Value.Settings), Secrets: maps.Clone(held.Value.Secrets), Archived: held.Value.Archived}
	if next.Archived {
		return zero, apperr.Invalidf("an archived custodian cannot be changed")
	}
	if request.Settings != nil {
		next.Settings = maps.Clone(request.Settings)
	}
	if next.Secrets == nil {
		next.Secrets = map[string]string{}
	}
	for name, value := range request.Credentials {
		slot, ok := descriptor.Secret(name)
		if !ok || !slot.MerchantWritable || strings.TrimSpace(value) == "" {
			return zero, apperr.Invalidf("invalid custodian credential slot").WithParam("credentials")
		}
		next.Secrets[name] = strings.TrimSpace(value)
	}
	if err := config.ValidateCustodianEntry(config.CustodianEntry{Key: key, Kind: next.Kind, AccountID: next.AccountID, Settings: next.Settings, SecretKeys: slices.Collect(maps.Keys(next.Secrets))}); err != nil {
		return zero, apperr.Invalidf("custodian settings and required credentials must be complete").WithParam("settings")
	}
	public, _ := next.Settings[custodians.SettingPublicAPIKey].(string)
	if public != "" && (public == next.Secrets[custodians.SecretAPIKey] || public == held.Value.Secrets[custodians.SecretAPIKey]) {
		return zero, apperr.Invalidf("the public collection key must differ from the private credential").WithParam("settings.public_api_key")
	}
	err = verifier.VerifyCredentials(ctx, custodians.Credentials{
		Kind:        next.Kind,
		Environment: next.Environment,
		AccountID:   next.AccountID,
		Settings:    next.Settings,
		Secrets:     next.Secrets,
		Transport:   s.custodianTransport(next.Kind),
		ReadOnly:    true,
	})
	if err != nil {
		switch {
		case errors.Is(err, custodians.ErrTestWireLiveRefused):
			return zero, apperr.Invalidf("a live custodian cannot use a test credential wire").WithParam("environment")
		case errors.Is(err, custodians.ErrAccountMismatch):
			return zero, apperr.Invalidf("the custodian credential belongs to another account").WithParam("account_id")
		case errors.Is(err, custodians.ErrCredentialRefused):
			return zero, apperr.Invalidf("the custodian credential cannot prove control of its account").WithParam("credentials")
		default:
			return zero, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "custodian account verification unavailable")
		}
	}
	err = s.database.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		return s.AssertCustodianUnowned(ctx, s.database.Gen(ctx), mid.UUID(), next.Kind, next.Environment, next.AccountID)
	})
	if errors.Is(err, ErrCustodianOwnedByAnotherMerchant) {
		return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "custodian account is already owned by another merchant")
	}
	if err != nil {
		return zero, err
	}
	written, err := s.config.PutCustodian(ctx, mid, key, next, request.ExpectedRevision)
	if errors.Is(err, merchantdocs.ErrRevisionMismatch) {
		return zero, ErrRevisionMismatch
	}
	if err != nil {
		return zero, err
	}
	if _, rejected := written.Rejected[merchantdocs.CustodianDoc(key)]; rejected {
		return zero, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "custodian configuration could not be applied")
	}
	doc, ok := written.Custodians[key]
	if !ok {
		return zero, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "custodian configuration unavailable")
	}
	return projectCustodianDoc(key, doc), nil
}
