package merchantconfig

import (
	"fmt"
	"net/mail"
	"net/url"
	"strings"
	"time"

	// Zone names validate the same wherever the binary runs.
	_ "time/tzdata"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// maxSettingDays bounds every day count in a merchant's settings: ten years,
// far inside what a time.Duration holds.
const maxSettingDays = 3650

// Billing period boundaries a merchant's settings may name.
const (
	BillingBoundaryCalendarMonth = "calendar_month"
	BillingBoundaryFixedInterval = "fixed_interval"
	BillingBoundaryAnniversary   = "anniversary"
)

// NormalizeBillingBoundary canonicalizes a billing_period_boundary; "" is
// fixed_interval and an unknown value "".
func NormalizeBillingBoundary(boundary string) string {
	switch strings.ToLower(strings.TrimSpace(boundary)) {
	case "", BillingBoundaryFixedInterval:
		return BillingBoundaryFixedInterval
	case BillingBoundaryCalendarMonth:
		return BillingBoundaryCalendarMonth
	case BillingBoundaryAnniversary:
		return BillingBoundaryAnniversary
	default:
		return ""
	}
}

// mailbox is the address of s, one mailbox, named ("Ops <ops@x.example>")
// or bare; false for a list or anything else.
func mailbox(s string) (string, bool) {
	a, err := mail.ParseAddress(s)
	if err != nil || len(a.Address) > 320 {
		return "", false
	}
	return a.Address, true
}

// DefaultAccountingTimezone dates a merchant's books that names no zone.
const DefaultAccountingTimezone = "UTC"

// NormalizeAccountingTimezone validates accounting.timezone: an IANA zone
// name; empty is UTC.
func NormalizeAccountingTimezone(zone string) (string, error) {
	zone = strings.TrimSpace(zone)
	if zone == "" {
		return DefaultAccountingTimezone, nil
	}
	// Local is the host's zone, not a merchant's.
	if zone == "Local" {
		return "", fmt.Errorf("accounting.timezone must be an IANA zone name, not Local")
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return "", fmt.Errorf("accounting.timezone %q is not an IANA zone", zone)
	}
	return zone, nil
}

// Settings is a merchant's settings, validated: the configuration readers
// use and its currency registry.
type Settings struct {
	Config models.MerchantConfiguration
	// Currencies is the merchant's currency registry: OpenRails' and the
	// merchant's own units.
	Currencies currency.Registry
	// Limits are the merchant's abuse limits, by key.
	Limits []Limit
}

// Normalize validates a merchant's settings document as every writer and
// reader sees it. displayName is the merchant document's own name.
func Normalize(displayName string, in billing.MerchantSettings) (Settings, error) {
	out := Settings{}
	cfg := &out.Config
	units, err := NormalizeCurrencies(in.PricingUnits)
	if err != nil {
		return Settings{}, err
	}
	if err := refuseUnits(in, units); err != nil {
		return Settings{}, err
	}
	out.Currencies = units
	if out.Limits, err = NormalizeLimits(in.Limits); err != nil {
		return Settings{}, err
	}
	if in.UsageBilling != nil {
		usage, err := NormalizeUsageBilling(*in.UsageBilling)
		if err != nil {
			return Settings{}, err
		}
		cfg.UsageBilling = &usage
	}
	cfg.Profile.DisplayName = strings.TrimSpace(displayName)
	if p := in.Profile; p != nil {
		for field, raw := range map[string]string{"logo_url": p.LogoURL, "support_url": p.SupportURL, "subscribe_url": p.SubscribeURL, "billing_url": p.BillingURL, "terms_url": p.TermsURL, "privacy_url": p.PrivacyURL} {
			if raw = strings.TrimSpace(raw); raw != "" && !httpURL(raw) {
				return Settings{}, fmt.Errorf("profile.%s must be an http or https URL", field)
			}
		}
		cfg.Profile.LogoURL = strings.TrimSpace(p.LogoURL)
		if from := strings.TrimSpace(p.FromEmail); from != "" {
			address, ok := mailbox(from)
			if !ok {
				return Settings{}, fmt.Errorf("profile.from_email must be one email address")
			}
			cfg.Profile.FromEmail = address
		}
		cfg.Profile.SupportURL, cfg.Profile.SubscribeURL = strings.TrimSpace(p.SupportURL), strings.TrimSpace(p.SubscribeURL)
		cfg.Profile.BillingURL = strings.TrimSpace(p.BillingURL)
		cfg.Profile.TermsURL, cfg.Profile.PrivacyURL = strings.TrimSpace(p.TermsURL), strings.TrimSpace(p.PrivacyURL)
		cfg.Profile.StatementDescriptor = strings.TrimSpace(p.StatementDescriptor)
		if len(cfg.Profile.StatementDescriptor) > 64 {
			return Settings{}, fmt.Errorf("profile.statement_descriptor must be at most 64 characters")
		}
	}
	if v := in.RepriceNoticeWindowDays; v != nil && (*v < 0 || *v > maxSettingDays) {
		return Settings{}, fmt.Errorf("reprice_notice_window_days must be 0 to %d days", maxSettingDays)
	}
	cfg.AccountingTimezone, cfg.AccountingBasis = DefaultAccountingTimezone, billing.AccountingAccrual
	if in.Accounting != nil {
		zone, err := NormalizeAccountingTimezone(in.Accounting.Timezone)
		if err != nil {
			return Settings{}, err
		}
		cfg.AccountingTimezone = zone
		switch basis := billing.AccountingBasis(strings.TrimSpace(string(in.Accounting.Basis))); basis {
		case "":
		case billing.AccountingAccrual, billing.AccountingCash:
			cfg.AccountingBasis = basis
		default:
			return Settings{}, fmt.Errorf("accounting.basis must be %q or %q", billing.AccountingAccrual, billing.AccountingCash)
		}
	}
	cfg.RepriceNoticeWindowDays = in.RepriceNoticeWindowDays
	if in.BillingPeriodBoundary != "" {
		if NormalizeBillingBoundary(in.BillingPeriodBoundary) == "" {
			return Settings{}, fmt.Errorf("invalid billing_period_boundary %q", in.BillingPeriodBoundary)
		}
		cfg.BillingPeriodBoundary = in.BillingPeriodBoundary
	}
	if in.ProviderRefundAccess != nil {
		policy, err := NormalizeProviderRefundAccess(billing.ProviderRefundAccess(strings.TrimSpace(string(*in.ProviderRefundAccess))))
		if err != nil {
			return Settings{}, err
		}
		cfg.ProviderRefundAccess = policy
	}
	if in.FraudWarningRefund != nil {
		switch policy := billing.FraudWarningRefund(strings.TrimSpace(string(*in.FraudWarningRefund))); policy {
		case "", billing.FraudWarningRefundCharge, billing.FraudWarningRecord:
			cfg.FraudWarningRefund = policy
		default:
			return Settings{}, fmt.Errorf("fraud_warning_refund must be %q or %q", billing.FraudWarningRefundCharge, billing.FraudWarningRecord)
		}
	}
	if in.DunningPolicy != nil {
		if _, err := collection.PolicyOf(in.DunningPolicy); err != nil {
			return Settings{}, err
		}
		cfg.DunningPolicy = in.DunningPolicy
	}
	if v := in.ResumedAttemptsPerDay; v != nil && (*v < 0 || *v > collection.MaxResumedAttemptsPerDay) {
		return Settings{}, fmt.Errorf("resumed_attempts_per_day must be between 0 and %d", collection.MaxResumedAttemptsPerDay)
	}
	cfg.ResumedAttemptsPerDay = in.ResumedAttemptsPerDay
	cfg.BillingFields = DefaultBillingFields
	if in.Checkout != nil {
		if _, err := NormalizeEmbedOrigins(in.Checkout.EmbedOrigins); err != nil {
			return Settings{}, err
		}
		if cfg.BillingFields, err = NormalizeBillingFields(in.Checkout.BillingFields); err != nil {
			return Settings{}, err
		}
		if cfg.CheckoutFallbacks, err = NormalizeCheckoutFallbacks(in.Checkout.Fallbacks); err != nil {
			return Settings{}, err
		}
	}
	if in.BalanceNotices != nil {
		notices, err := NormalizeBalanceNotices(*in.BalanceNotices, units)
		if err != nil {
			return Settings{}, err
		}
		cfg.BalanceNotices = notices
	}
	if in.PSPRouting != nil {
		routing, err := NormalizePSPRouting(*in.PSPRouting)
		if err != nil {
			return Settings{}, err
		}
		cfg.PSPRouting = routing
	}
	if in.PaymentFailover != nil {
		failover, err := NormalizePaymentFailover(in.PaymentFailover)
		if err != nil {
			return Settings{}, err
		}
		cfg.PaymentFailover = failover
	}
	cfg.Tax = billing.TaxSettings{
		Mode:            billing.TaxModeNone,
		DefaultBehavior: billing.TaxBehaviorExclusive,
		FallbackOnError: billing.TaxFallbackFailClosed,
	}
	if in.Tax != nil {
		mode := billing.TaxMode(strings.ToLower(strings.TrimSpace(string(in.Tax.Mode))))
		if mode == "manual" {
			return Settings{}, fmt.Errorf("tax.mode %q was retired; OpenRails no longer supports built-in manual tax rates — configure %q or %q with an external tax provider", mode, billing.TaxModeNone, billing.TaxModeExternal)
		}
		if mode != "" {
			if !mode.Valid() {
				return Settings{}, fmt.Errorf("tax.mode must be %q or %q", billing.TaxModeNone, billing.TaxModeExternal)
			}
			cfg.Tax.Mode = mode
		}
		behavior := billing.TaxBehavior(strings.ToLower(strings.TrimSpace(string(in.Tax.DefaultBehavior))))
		if behavior != "" {
			if !behavior.Valid() {
				return Settings{}, fmt.Errorf("tax.default_behavior must be %q or %q", billing.TaxBehaviorExclusive, billing.TaxBehaviorInclusive)
			}
			cfg.Tax.DefaultBehavior = behavior
		}
		fallback := billing.TaxFallback(strings.ToLower(strings.TrimSpace(string(in.Tax.FallbackOnError))))
		if fallback != "" {
			if !fallback.Valid() {
				return Settings{}, fmt.Errorf("tax.fallback_on_error must be %q or %q", billing.TaxFallbackFailClosed, billing.TaxFallbackZero)
			}
			cfg.Tax.FallbackOnError = fallback
		}
		cfg.Tax.RequireAddress = in.Tax.RequireAddress
		if in.Tax.DefaultTaxCode != "" {
			code, err := tax.NormalizeTaxCode(&in.Tax.DefaultTaxCode, "tax.default_tax_code")
			if err != nil {
				return Settings{}, err
			}
			if code != nil {
				cfg.Tax.DefaultTaxCode = *code
			}
		}
	}
	cfg.Shipping = shipping.DefaultSettings()
	if in.Shipping != nil {
		mode := billing.ShippingMode(strings.ToLower(strings.TrimSpace(string(in.Shipping.Mode))))
		if mode != "" {
			if !mode.Valid() {
				return Settings{}, fmt.Errorf("shipping.mode must be %q, %q, or %q", billing.ShippingModeNone, billing.ShippingModeManual, billing.ShippingModeExternal)
			}
			cfg.Shipping.Mode = mode
		}
		fallback := billing.ShippingFallback(strings.ToLower(strings.TrimSpace(string(in.Shipping.FallbackOnError))))
		if fallback != "" {
			if !fallback.Valid() {
				return Settings{}, fmt.Errorf("shipping.fallback_on_error must be %q or %q", billing.ShippingFallbackFailClosed, billing.ShippingFallbackManual)
			}
			cfg.Shipping.FallbackOnError = fallback
		}
		basis := billing.FreeShippingBasis(strings.ToLower(strings.TrimSpace(string(in.Shipping.FreeShippingBasis))))
		if basis != "" {
			if !basis.Valid() {
				return Settings{}, fmt.Errorf("shipping.free_shipping_basis must be %q or %q", billing.FreeShippingBasisPostDiscount, billing.FreeShippingBasisPreDiscount)
			}
			cfg.Shipping.FreeShippingBasis = basis
		}
		defSel := billing.ShippingDefaultSelection(strings.ToLower(strings.TrimSpace(string(in.Shipping.DefaultSelection))))
		if defSel != "" {
			if !defSel.Valid() {
				return Settings{}, fmt.Errorf("shipping.default_selection must be %q, %q, or %q", billing.ShippingDefaultCheapest, billing.ShippingDefaultFirst, billing.ShippingDefaultNone)
			}
			cfg.Shipping.DefaultSelection = defSel
		}
		cfg.Shipping.Taxable = in.Shipping.Taxable
		if in.Shipping.TaxCode != "" {
			code, err := tax.NormalizeTaxCode(&in.Shipping.TaxCode, "shipping.tax_code")
			if err != nil {
				return Settings{}, err
			}
			if code != nil {
				cfg.Shipping.TaxCode = *code
			}
		}
		if in.Shipping.QuoteTTLSeconds != 0 {
			if in.Shipping.QuoteTTLSeconds < shipping.MinQuoteTTLSeconds || in.Shipping.QuoteTTLSeconds > shipping.MaxQuoteTTLSeconds {
				return Settings{}, fmt.Errorf("shipping.quote_ttl_seconds must be between %d and %d", shipping.MinQuoteTTLSeconds, shipping.MaxQuoteTTLSeconds)
			}
			cfg.Shipping.QuoteTTLSeconds = in.Shipping.QuoteTTLSeconds
		}
		if err := shipping.ValidateDayRange(in.Shipping.DefaultHandlingDaysMin, in.Shipping.DefaultHandlingDaysMax, "shipping.default_handling_days_min", "shipping.default_handling_days_max"); err != nil {
			return Settings{}, err
		}
		cfg.Shipping.DefaultHandlingDaysMin = in.Shipping.DefaultHandlingDaysMin
		cfg.Shipping.DefaultHandlingDaysMax = in.Shipping.DefaultHandlingDaysMax
		if in.Shipping.OriginAddress != nil {
			origin, err := shipping.NormalizeAddress(in.Shipping.OriginAddress, "shipping.origin_address")
			if err != nil {
				return Settings{}, err
			}
			cfg.Shipping.OriginAddress = origin
		}
		if in.Shipping.Webhook != nil {
			wh, err := shipping.ValidateWebhookConfig(in.Shipping.Webhook, "shipping.webhook")
			if err != nil {
				return Settings{}, err
			}
			cfg.Shipping.Webhook = wh
		}
	}
	cfg.CustomerAccountMode = billing.CustomerAccountModeIsolated
	if mode := billing.CustomerAccountMode(strings.ToLower(strings.TrimSpace(string(in.CustomerAccountMode)))); mode != "" {
		if !mode.Valid() {
			return Settings{}, fmt.Errorf("customer_account_mode must be %q or %q", billing.CustomerAccountModeIsolated, billing.CustomerAccountModeShared)
		}
		cfg.CustomerAccountMode = mode
	}
	return out, nil
}

func httpURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// NormalizeBalanceNotices validates a merchant's default low-balance lines
// (each in a registry currency or a merchant's unit) and its amount-due lines
// (each in a registry currency, since only registry currencies are owed).
func NormalizeBalanceNotices(in billing.BalanceNoticeSettings, reg currency.Registry) (models.BalanceNoticeConfiguration, error) {
	var out models.BalanceNoticeConfiguration
	var err error
	if out.LowAmounts, err = noticeAmounts("low_amounts", in.LowAmounts, reg, validateBalanceCurrencyCode); err != nil {
		return out, err
	}
	out.DueAmounts, err = noticeAmounts("due_amounts", in.DueAmounts, currency.Registry{}, moneyutil.ValidateCurrency)
	return out, err
}

// validateBalanceCurrencyCode accepts any registry currency or merchant unit code.
func validateBalanceCurrencyCode(code string) error {
	if _, ok := currency.Lookup(code); ok || currency.IsUnitCode(code) {
		return nil
	}
	return fmt.Errorf("money: %q is neither a registered currency nor a merchant unit", code)
}

// noticeAmounts validates one list of alert lines, at most one a currency.
func noticeAmounts(field string, lines []billing.BalanceNoticeAmount, reg currency.Registry, validate func(string) error) (map[string]int64, error) {
	var out map[string]int64
	for i, line := range lines {
		code := moneyutil.NormalizeCurrency(string(line.Currency))
		if err := validate(code); err != nil {
			return nil, fmt.Errorf("balance_notices.%s[%d].currency: %w", field, i, err)
		}
		if _, dup := out[code]; dup {
			return nil, fmt.Errorf("balance_notices.%s names %s twice", field, code)
		}
		var amount int64
		if line.Amount != "" {
			parsed, err := moneyutil.ParseWire(reg, code, line.Amount)
			if err != nil {
				return nil, fmt.Errorf("balance_notices.%s[%d].amount: %w", field, i, err)
			}
			amount = parsed
		}
		if amount < 0 {
			return nil, fmt.Errorf("balance_notices.%s[%d].amount must be >= 0", field, i)
		}
		if out == nil {
			out = map[string]int64{}
		}
		out[code] = amount
	}
	return out, nil
}
