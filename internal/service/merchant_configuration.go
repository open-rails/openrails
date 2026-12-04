package service

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ErrRevisionMismatch refuses an edit naming a revision the configuration has
// moved past.
var ErrRevisionMismatch = merchants.ErrRevisionMismatch

func (s *Service) merchantConfig() (*merchantdocs.Cache, error) {
	if s == nil || s.rt == nil || s.rt.MerchantConfig == nil {
		return nil, errors.New("merchant configuration is not wired")
	}
	return s.rt.MerchantConfig, nil
}

// GetMerchantConfigurationState reads the merchant's configuration document,
// never its credentials.
func (s *Service) GetMerchantConfigurationState(ctx context.Context) (*billing.MerchantConfigurationState, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	cache, err := s.merchantConfig()
	if err != nil {
		return nil, err
	}
	set, err := cache.Get(ctx, mid)
	if err != nil {
		return nil, err
	}
	return s.configurationState(ctx, mid, set)
}

func (s *Service) configurationState(ctx context.Context, mid billing.MerchantID, set merchantdocs.Set) (*billing.MerchantConfigurationState, error) {
	err := s.rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		_, err := s.rt.DB.Gen(ctx).GetMerchantDirectoryByID(ctx, mid.UUID())
		if errors.Is(err, pgx.ErrNoRows) {
			return billing.ErrMerchantNotFound
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	state := &billing.MerchantConfigurationState{
		Revision: set.Merchant.Revision, DisplayName: set.Merchant.Value.DisplayName, MerchantSettings: set.Merchant.Value.MerchantSettings,
	}
	if refused, ok := set.RefusedRevisions[merchantdocs.MerchantDoc]; ok {
		state.RefusedRevision = &refused
	}
	return state, nil
}

// UpdateMerchantConfiguration merges params into the merchant document at the
// revision it names; without one, a concurrent edit is merged over. While the
// document's newest revision is refused, only an update naming that revision
// is written: it replaces it with the served document and params.
func (s *Service) UpdateMerchantConfiguration(ctx context.Context, params billing.UpdateMerchantConfigurationParams) (*billing.MerchantConfigurationState, error) {
	if params.DisplayName != nil && strings.TrimSpace(*params.DisplayName) == "" {
		return nil, apperr.Invalidf("display_name must not be empty").WithParam("display_name")
	}
	if params.ExpectedRevision != nil && *params.ExpectedRevision < 0 {
		return nil, apperr.Invalidf("expected_revision must not be negative").WithParam("expected_revision")
	}
	if err := s.refuseUsageSettings(params.MerchantSettings); err != nil {
		return nil, err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	cache, err := s.merchantConfig()
	if err != nil {
		return nil, err
	}
	if !cache.Writable() {
		return nil, merchants.ErrConfigReadOnly
	}
	if params.ExpectedRevision == nil {
		unlock, err := s.rt.DB.LockMerchantConfiguration(ctx, mid)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	if params.MerchantSettings != nil && (params.MerchantSettings.UsageBilling != nil || params.MerchantSettings.BillingPolicies != nil || params.MerchantSettings.BillingPolicyBindings != nil || params.MerchantSettings.TrustTiers != nil) {
		unlock, err := s.rt.DB.LockUsagePolicy(ctx, mid)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	terms := params
	terms.ExpectedRevision = nil
	ctx, finishEdit, err := cache.BeginEdit(ctx, terms)
	if err != nil {
		return nil, err
	}
	defer finishEdit()
	for attempt := 0; ; attempt++ {
		set, err := cache.Reload(ctx, mid)
		if err != nil {
			return nil, err
		}
		if refused, ok := set.RefusedRevisions[merchantdocs.MerchantDoc]; ok && (params.ExpectedRevision == nil || *params.ExpectedRevision != refused) {
			return nil, merchants.MerchantDocumentRefused(refused)
		}
		held := set.Merchant
		cas := held.Revision
		if params.ExpectedRevision != nil {
			cas = *params.ExpectedRevision
		}
		next := held.Value
		if params.MerchantSettings != nil {
			next.MerchantSettings = mergeMerchantSettings(next.MerchantSettings, *params.MerchantSettings)
		}
		if params.DisplayName != nil {
			next.DisplayName = strings.TrimSpace(*params.DisplayName)
		}
		settings, err := merchantconfig.Normalize(next.DisplayName, next.MerchantSettings)
		var refusal *apperr.Error
		if errors.As(err, &refusal) {
			return nil, err
		}
		if err != nil {
			return nil, apperr.Invalidf("%s", err.Error()).WithParam("settings")
		}
		if err := s.refuseAssignedPolicyRemoval(ctx, mid, settings); err != nil {
			return nil, err
		}
		if err := s.refuseLevelTierRemoval(ctx, mid, settings); err != nil {
			return nil, err
		}
		if usage := settings.Config.UsageBilling; usage != nil {
			for _, cur := range usage.Currencies {
				err := s.rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
					q := s.rt.DB.Gen(ctx)
					accounts, err := q.ListAccountPolicyInputs(ctx, gen.ListAccountPolicyInputsParams{MerchantID: mid.UUID(), Currencies: []string{string(cur.Currency)}})
					if err != nil {
						return err
					}
					keys := make([]merchantconfig.TierAccount, 0, len(accounts))
					for _, a := range accounts {
						keys = append(keys, merchantconfig.TierAccount{CustomerID: a.CustomerID, Currency: a.Currency})
					}
					payments, err := merchantconfig.PaymentTierInputs(ctx, q, mid.UUID(), keys)
					if err != nil {
						return err
					}
					now := s.now()
					for _, a := range accounts {
						in := payments[merchantconfig.TierAccount{CustomerID: a.CustomerID, Currency: a.Currency}]
						policy, bound := settings.AccountPolicy(a.Currency, a.BillingPolicy, a.AssignedTier, in.NetPaidAmount, in.FirstPaidAt, now)
						limit := merchantconfig.UsageCreditLimit(a.Currency, policy, bound, a.CreditLimitAmount, cur.CreditLimit)
						minimum := cur.MinimumInvoiceAmount
						if a.UsageMinimumInvoiceAmount != nil {
							minimum = *a.UsageMinimumInvoiceAmount
						}
						if limit > 0 && minimum > limit {
							return apperr.Invalidf("customer %s has a minimum invoice above its resulting %s credit limit", a.CustomerID, cur.Currency).WithParam("settings.usage_billing")
						}
					}
					return nil
				})
				if err != nil {
					return nil, err
				}
			}
		}
		put := func(ctx context.Context) (merchantdocs.Set, error) { return cache.PutMerchant(ctx, mid, next, cas) }
		if changed := merchantconfig.ChangedUnits(held.Value.MerchantSettings.Currencies, settings.Currencies); len(changed) > 0 {
			set, err = s.putUnitChange(ctx, mid, changed, put)
		} else {
			set, err = put(ctx)
		}
		if errors.Is(err, merchantdocs.ErrRevisionMismatch) {
			if params.ExpectedRevision != nil || attempt >= 2 {
				return nil, ErrRevisionMismatch
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		s.rt.MerchantChanged(mid)
		if why, refused := set.Rejected[merchantdocs.MerchantDoc]; refused {
			return nil, apperr.Conflictf("the configuration was written but is not served: %s", why)
		}
		if why, kept := set.Rejected[merchantconfig.UnitsDoc]; kept {
			return nil, apperr.Conflictf("the configuration was written, but %s", why)
		}
		return s.configurationState(ctx, mid, set)
	}
}

// refuseAssignedPolicyRemoval refuses settings that no longer declare a
// billing policy customers are assigned.
func (s *Service) refuseAssignedPolicyRemoval(ctx context.Context, mid billing.MerchantID, settings merchantconfig.Settings) error {
	names := make([]string, 0, len(settings.Policies))
	for name := range settings.Policies {
		names = append(names, name)
	}
	return s.rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		missing, err := s.rt.DB.Gen(ctx).FindAssignedBillingPolicyOutside(ctx, gen.FindAssignedBillingPolicyOutsideParams{MerchantID: mid.UUID(), Names: names})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return apperr.Invalidf("billing policy %q is assigned to customers; reassign them first", missing).WithParam("settings.billing_policies")
	})
}

// refuseLevelTierRemoval refuses settings that no longer declare a trust
// tier an allowance's level names.
func (s *Service) refuseLevelTierRemoval(ctx context.Context, mid billing.MerchantID, settings merchantconfig.Settings) error {
	return s.rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		why, err := merchantconfig.LevelTierRemoved(ctx, s.rt.DB.Gen(ctx), mid.UUID(), settings.TierOrder)
		if err != nil || why == "" {
			return err
		}
		return apperr.Invalidf("%s", why).WithParam("settings.trust_tiers")
	})
}

// putUnitChange writes settings that remove or rescale units under the
// units lock every catalog write takes, refusing them while a balance, price,
// credit policy counts one of changed.
func (s *Service) putUnitChange(ctx context.Context, mid billing.MerchantID, changed []string, put func(context.Context) (merchantdocs.Set, error)) (merchantdocs.Set, error) {
	var set merchantdocs.Set
	err := s.rt.DB.MerchantTx(ctx, func(txCtx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := q.LockCatalogKey(txCtx, ledger.UnitsLock(mid.UUID())); err != nil {
			return err
		}
		inUse, err := merchantconfig.UnitsInUse(txCtx, q, mid.UUID())
		if err != nil {
			return err
		}
		for _, code := range changed {
			if slices.Contains(inUse, code) {
				return apperr.Invalidf("unit %s counts balances, prices or credit: it cannot be removed or rescaled", code).WithParam("settings.currencies")
			}
		}
		set, err = put(ctx)
		return err
	})
	return set, err
}

func mergeMerchantSettings(current, patch billing.MerchantSettings) billing.MerchantSettings {
	if patch.Profile != nil {
		p := billing.MerchantProfile{}
		if current.Profile != nil {
			p = *current.Profile
		}
		if patch.Profile.LogoURL != "" {
			p.LogoURL = patch.Profile.LogoURL
		}
		if patch.Profile.FromEmail != "" {
			p.FromEmail = patch.Profile.FromEmail
		}
		if patch.Profile.SupportURL != "" {
			p.SupportURL = patch.Profile.SupportURL
		}
		if patch.Profile.SubscribeURL != "" {
			p.SubscribeURL = patch.Profile.SubscribeURL
		}
		if patch.Profile.BillingURL != "" {
			p.BillingURL = patch.Profile.BillingURL
		}
		if patch.Profile.TermsURL != "" {
			p.TermsURL = patch.Profile.TermsURL
		}
		if patch.Profile.PrivacyURL != "" {
			p.PrivacyURL = patch.Profile.PrivacyURL
		}
		if patch.Profile.StatementDescriptor != "" {
			p.StatementDescriptor = patch.Profile.StatementDescriptor
		}
		current.Profile = &p
	}
	if patch.UsageBilling != nil {
		current.UsageBilling = patch.UsageBilling
	}
	if patch.BillingPeriodBoundary != "" {
		current.BillingPeriodBoundary = patch.BillingPeriodBoundary
	}
	if patch.RepriceNoticeWindowDays != nil {
		current.RepriceNoticeWindowDays = patch.RepriceNoticeWindowDays
	}
	if patch.ProviderRefundAccess != nil {
		current.ProviderRefundAccess = patch.ProviderRefundAccess
	}
	if patch.FraudWarningRefund != nil {
		current.FraudWarningRefund = patch.FraudWarningRefund
	}
	if patch.ArrearsGraceDays != nil {
		current.ArrearsGraceDays = patch.ArrearsGraceDays
	}
	if patch.PSPRouting != nil {
		current.PSPRouting = patch.PSPRouting
	}
	if patch.DunningPolicy != nil {
		current.DunningPolicy = patch.DunningPolicy
	}
	if patch.ResumedAttemptsPerDay != nil {
		current.ResumedAttemptsPerDay = patch.ResumedAttemptsPerDay
	}
	if patch.Checkout != nil {
		current.Checkout = patch.Checkout
	}
	if patch.Accounting != nil {
		current.Accounting = patch.Accounting
	}
	if patch.BalanceNotices != nil {
		current.BalanceNotices = patch.BalanceNotices
	}
	if patch.BillingPolicies != nil {
		current.BillingPolicies = patch.BillingPolicies
	}
	if patch.BillingPolicyBindings != nil {
		current.BillingPolicyBindings = patch.BillingPolicyBindings
	}
	if patch.TrustTiers != nil {
		current.TrustTiers = patch.TrustTiers
	}
	if patch.DelegatedInvokerWastedSpendLimits != nil {
		current.DelegatedInvokerWastedSpendLimits = patch.DelegatedInvokerWastedSpendLimits
	}
	if patch.Currencies != nil {
		current.Currencies = patch.Currencies
	}
	return current
}

// ImportBilling lands a book declared from the merchant's legacy billing,
// keyed by its source ids; preview computes the same outcomes and rolls the
// landing back.
func (s *Service) ImportBilling(ctx context.Context, book billing.DeclaredBilling, preview bool) (*billing.BillingImportResult, error) {
	if book.AsOf.IsZero() {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeAsOfRequired, "as_of (RFC3339 evidence horizon) is required")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if s.rt.DB == nil {
		return nil, errors.New("billing import unavailable")
	}
	out, err := billingimport.Import(ctx, s.Log, billingimport.Options{DB: s.rt.DB, Rails: s.rt.Rails, MerchantID: mid, Book: book, Clock: s.rt.Clock, Preview: preview})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
