package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/rails"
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
	return s.configurationState(ctx, mid, set, "")
}

func (s *Service) configurationState(ctx context.Context, mid billing.MerchantID, set merchantdocs.Set, status billing.ConfigurationApplicationStatus) (*billing.MerchantConfigurationState, error) {
	var dirRow gen.GetMerchantDirectoryByIDRow
	err := s.rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		var err error
		dirRow, err = s.rt.DB.Gen(ctx).GetMerchantDirectoryByID(ctx, mid.UUID())
		if errors.Is(err, pgx.ErrNoRows) {
			return billing.ErrMerchantNotFound
		}
		return err
	})
	if err != nil {
		if status == "" {
			return nil, err
		}
		s.rt.Log.WarnContext(ctx, "merchant config: enriching saved configuration failed", "merchant_id", mid.String(), "err", err)
	}
	settings := set.Merchant.Value.MerchantSettings
	if settings.Shipping != nil && settings.Shipping.Webhook != nil && settings.Shipping.Webhook.SigningSecret != "" {
		sc := *settings.Shipping
		wh := *settings.Shipping.Webhook
		wh.SigningSecret = ""
		sc.Webhook = &wh
		settings.Shipping = &sc
	}
	env := billing.MerchantEnvironment(dirRow.Environment)
	if env == "" && err == nil {
		env = billing.MerchantEnvironmentLive
	}
	var paired *billing.MerchantID
	if dirRow.PairedMerchantID != nil {
		id := billing.MerchantID(*dirRow.PairedMerchantID)
		paired = &id
	}
	outboundIPs, outboundIPsSource := resolveOutboundIPs(ctx, s.rt)
	state := &billing.MerchantConfigurationState{
		Revision:          set.Merchant.Revision,
		ApplicationStatus: status,
		Environment:       env,
		PairedMerchantID:  paired,
		DisplayName:       set.Merchant.Value.DisplayName,
		OutboundIPs:       outboundIPs,
		OutboundIPsSource: outboundIPsSource,
		MerchantSettings:  settings,
	}
	if refused, ok := set.RefusedRevisions[merchantdocs.MerchantDoc]; ok {
		state.RefusedRevision = &refused
	}
	return state, nil
}

func resolveOutboundIPs(ctx context.Context, rt *app.Runtime) ([]string, billing.OutboundIPsSource) {
	if eff := rt.EffectiveConfig(); eff != nil {
		if ips := config.SanitizeOutboundIPs(eff.OutboundIPs); len(ips) > 0 {
			return ips, billing.OutboundIPsSourceConfigured
		}
	}
	if rt != nil && rt.OutboundIPDetector != nil {
		if ip := rt.OutboundIPDetector.Detect(ctx); ip != "" {
			return []string{ip}, billing.OutboundIPsSourceDetected
		}
	}
	return nil, ""
}

// UpdateMerchantConfiguration merges params into the merchant document at the
// revision it names; without one, a concurrent edit is merged over. While the
// document's newest revision is refused, only an update naming that revision
// is written: it replaces it with the served document and params.
func (s *Service) UpdateMerchantConfiguration(ctx context.Context, params billing.UpdateMerchantConfigurationParams) (*billing.MerchantConfigurationState, error) {
	if params.MerchantSettings != nil && params.MerchantSettings.Profile != nil {
		return nil, apperr.Invalidf("set the profile patch in UpdateMerchantConfigurationParams.Profile").WithParam("profile")
	}
	if params.DisplayName != nil && strings.TrimSpace(*params.DisplayName) == "" {
		return nil, apperr.Invalidf("display_name must not be empty").WithParam("display_name")
	}
	if params.ExpectedRevision != nil && *params.ExpectedRevision < 0 {
		return nil, apperr.Invalidf("expected_revision must not be negative").WithParam("expected_revision")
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
	unlock, err := s.rt.DB.LockMerchantConfiguration(ctx, mid, params.ExpectedRevision != nil)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if params.MerchantSettings != nil && params.MerchantSettings.UsageBilling != nil {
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
		if params.Profile != nil {
			next.MerchantSettings.Profile = mergeMerchantProfile(next.MerchantSettings.Profile, *params.Profile)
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
		pspKeys := set.DeclaredPSPKeys()
		for i, rule := range settings.Config.PSPRouting {
			for j, selector := range rule.Prefer {
				if !slices.Contains(pspKeys, selector) && !rails.SupportsPSPs(models.Rail(selector)) {
					return nil, apperr.Invalidf("unknown PSP routing selector %q: expected a declared PSP key or rail", selector).
						WithParam(fmt.Sprintf("settings.psp_routing[%d].prefer[%d]", i, j))
				}
			}
		}
		if err := merchantconfig.CheckCheckoutFallbackPSPs(settings.Config.CheckoutFallbacks, pspKeys); err != nil {
			return nil, apperr.Invalidf("%s", err.Error()).WithParam("settings.checkout.fallbacks")
		}
		if err := merchantconfig.CheckPaymentFailoverPSPs(settings.Config.PaymentFailover, pspKeys); err != nil {
			return nil, apperr.Invalidf("%s", err.Error()).WithParam("settings.payment_failover")
		}
		if settings.Config.CustomerAccountMode == billing.CustomerAccountModeShared && !s.rt.NetworkEnabled() {
			return nil, apperr.Invalidf("customer_account_mode %q requires deployment network.enabled: true", billing.CustomerAccountModeShared).WithParam("settings.customer_account_mode")
		}
		if err := s.refuseUndeclaredLimitMeters(ctx, mid, settings.Limits); err != nil {
			return nil, err
		}
		if usage := settings.Config.UsageBilling; usage != nil && len(usage.Currencies) > 0 {
			codes := make([]string, 0, len(usage.Currencies))
			byCurrency := make(map[string]models.UsageBillingCurrencyConfiguration, len(usage.Currencies))
			for _, cur := range usage.Currencies {
				code := string(cur.Currency)
				codes = append(codes, code)
				byCurrency[code] = cur
			}
			err := s.rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
				accounts, err := s.rt.DB.Gen(ctx).ListAccountPolicyInputs(ctx, gen.ListAccountPolicyInputsParams{
					MerchantID: mid.UUID(),
					Currencies: codes,
				})
				if err != nil {
					return err
				}
				for _, a := range accounts {
					cur, ok := byCurrency[a.Currency]
					if !ok {
						continue
					}
					limit := cur.CreditLimit
					if a.CreditLimit != nil {
						limit = *a.CreditLimit
					}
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
		put := func(ctx context.Context) (merchantdocs.WriteResult, error) {
			return cache.PutMerchant(ctx, mid, next, cas)
		}
		var saved merchantdocs.WriteResult
		if changed := merchantconfig.ChangedUnits(held.Value.MerchantSettings.PricingUnits, settings.Currencies); len(changed) > 0 {
			saved, err = s.putUnitChange(ctx, mid, changed, put)
		} else {
			saved, err = put(ctx)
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
		if _, kept := saved.Rejected[merchantconfig.UnitsDoc]; kept && saved.Status == billing.ConfigurationApplied {
			saved.Status = billing.ConfigurationRefused
		}
		if saved.Status != billing.ConfigurationApplied {
			saved.Merchant = merchantdocs.Doc[merchantdocs.Merchant]{Value: next, Revision: saved.Revision}
		}
		return s.configurationState(ctx, mid, saved.Set, saved.Status)
	}
}

// refuseUndeclaredLimitMeters refuses a limit on a meter the catalog does
// not declare: it would count nothing.
func (s *Service) refuseUndeclaredLimitMeters(ctx context.Context, mid billing.MerchantID, limits []merchantconfig.Limit) error {
	if len(limits) == 0 {
		return nil
	}
	return s.rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		meters, err := allowances.Meters(ctx, s.rt.DB.Gen(ctx), mid.UUID())
		if err != nil {
			return err
		}
		for _, l := range limits {
			if _, ok := meters[l.Meter]; !ok && l.Meter != catalog.RatedSpendMeter {
				return apperr.Invalidf("limit %q names meter %q, which the catalog does not declare", l.Key, l.Meter).WithParam("settings.limits." + l.Key + ".meter")
			}
		}
		return nil
	})
}

// putUnitChange writes settings that remove or rescale units under the
// units lock every catalog write takes, refusing them while a balance, price,
// credit policy counts one of changed.
func (s *Service) putUnitChange(ctx context.Context, mid billing.MerchantID, changed []string, put func(context.Context) (merchantdocs.WriteResult, error)) (merchantdocs.WriteResult, error) {
	var saved merchantdocs.WriteResult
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
				return apperr.Invalidf("unit %s counts balances, prices or credit: it cannot be removed or rescaled", code).WithParam("settings.pricing_units")
			}
		}
		saved, err = put(ctx)
		return err
	})
	if err != nil && saved.Status != "" {
		s.rt.Log.WarnContext(ctx, "merchant config: releasing pricing unit lock after a save failed", "merchant_id", mid.String(), "err", err)
		return saved, nil
	}
	return saved, err
}

func mergeMerchantProfile(current *billing.MerchantProfile, patch billing.MerchantProfilePatch) *billing.MerchantProfile {
	var profile billing.MerchantProfile
	if current != nil {
		profile = *current
	}
	apply := func(prior string, field catalog.Field[string]) string {
		if !field.Set {
			return prior
		}
		if field.Null {
			return ""
		}
		return field.Value
	}
	profile.LogoURL = apply(profile.LogoURL, patch.LogoURL)
	profile.FromEmail = apply(profile.FromEmail, patch.FromEmail)
	profile.SupportURL = apply(profile.SupportURL, patch.SupportURL)
	profile.SubscribeURL = apply(profile.SubscribeURL, patch.SubscribeURL)
	profile.BillingURL = apply(profile.BillingURL, patch.BillingURL)
	profile.TermsURL = apply(profile.TermsURL, patch.TermsURL)
	profile.PrivacyURL = apply(profile.PrivacyURL, patch.PrivacyURL)
	profile.StatementDescriptor = apply(profile.StatementDescriptor, patch.StatementDescriptor)
	return &profile
}

func mergeMerchantSettings(current, patch billing.MerchantSettings) billing.MerchantSettings {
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
	if patch.PSPRouting != nil {
		current.PSPRouting = patch.PSPRouting
	}
	if patch.PaymentFailover != nil {
		current.PaymentFailover = patch.PaymentFailover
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
	if patch.Limits != nil {
		current.Limits = patch.Limits
	}
	if patch.Accounting != nil {
		current.Accounting = patch.Accounting
	}
	if patch.Tax != nil {
		current.Tax = patch.Tax
	}
	if patch.Shipping != nil {
		nextShipping := *patch.Shipping
		if nextShipping.Webhook != nil {
			wh := *nextShipping.Webhook
			if wh.SigningSecret == "" && current.Shipping != nil && current.Shipping.Webhook != nil &&
				strings.TrimSpace(current.Shipping.Webhook.URL) == strings.TrimSpace(wh.URL) {
				wh.SigningSecret = current.Shipping.Webhook.SigningSecret
			}
			nextShipping.Webhook = &wh
		}
		current.Shipping = &nextShipping
	}
	if patch.BalanceNotices != nil {
		current.BalanceNotices = patch.BalanceNotices
	}
	if patch.PricingUnits != nil {
		current.PricingUnits = patch.PricingUnits
	}
	if patch.CustomerAccountMode != "" {
		current.CustomerAccountMode = patch.CustomerAccountMode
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
