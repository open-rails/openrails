package merchantconfig

import (
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func NormalizeUsageBilling(in billing.UsageBillingSettings) (models.UsageBillingConfiguration, error) {
	out := models.UsageBillingConfiguration{BillingDay: in.BillingDay}
	if out.BillingDay == 0 {
		out.BillingDay = 1
	}
	if out.BillingDay < 1 || out.BillingDay > 31 {
		return out, fmt.Errorf("usage_billing.billing_day must be between 1 and 31")
	}
	out.Currencies = make([]models.UsageBillingCurrencyConfiguration, 0, len(in.Currencies))
	seen := map[string]bool{}
	for i, c := range in.Currencies {
		code := moneyutil.NormalizeCurrency(string(c.Currency))
		if err := moneyutil.ValidateCurrency(code); err != nil {
			return out, fmt.Errorf("usage_billing.currencies[%d].currency: %w", i, err)
		}
		if seen[code] {
			return out, fmt.Errorf("usage_billing.currencies names %s twice", code)
		}
		seen[code] = true
		var creditLimit int64
		if c.CreditLimit != "" {
			v, err := moneyutil.ParseMoney(code, c.CreditLimit)
			if err != nil {
				return out, fmt.Errorf("usage_billing.currencies[%d].credit_limit: %w", i, err)
			}
			creditLimit = v
		}
		var minInvoice int64
		if c.MinimumInvoiceAmount != "" {
			v, err := moneyutil.ParseMoney(code, c.MinimumInvoiceAmount)
			if err != nil {
				return out, fmt.Errorf("usage_billing.currencies[%d].minimum_invoice_amount: %w", i, err)
			}
			minInvoice = v
		}
		var collectionThreshold *int64
		if c.CollectionThreshold != nil {
			v, err := moneyutil.ParseMoney(code, *c.CollectionThreshold)
			if err != nil {
				return out, fmt.Errorf("usage_billing.currencies[%d].collection_threshold: %w", i, err)
			}
			collectionThreshold = &v
		}
		var delinquencyFloor *int64
		if c.DelinquencyFloor != nil {
			v, err := moneyutil.ParseMoney(code, *c.DelinquencyFloor)
			if err != nil {
				return out, fmt.Errorf("usage_billing.currencies[%d].delinquency_floor: %w", i, err)
			}
			delinquencyFloor = &v
		}
		if creditLimit < 0 || minInvoice < 0 || (delinquencyFloor != nil && *delinquencyFloor < 0) || (collectionThreshold != nil && *collectionThreshold < 0) {
			return out, fmt.Errorf("usage_billing amounts must be nonnegative")
		}
		if c.DelinquencyGraceDays != nil && (*c.DelinquencyGraceDays < 0 || *c.DelinquencyGraceDays > maxSettingDays) {
			return out, fmt.Errorf("usage_billing.currencies[%d].delinquency_grace_days must be 0 to %d days", i, maxSettingDays)
		}
		if creditLimit > 0 && minInvoice > creditLimit {
			return out, fmt.Errorf("usage_billing minimum_invoice_amount cannot exceed credit_limit")
		}
		out.Currencies = append(out.Currencies, models.UsageBillingCurrencyConfiguration{
			Currency:             catalog.Currency(code),
			CreditLimit:          creditLimit,
			MinimumInvoiceAmount: minInvoice,
			CollectionThreshold:  collectionThreshold,
			DelinquencyGraceDays: c.DelinquencyGraceDays,
			DelinquencyFloor:     delinquencyFloor,
		})
	}
	return out, nil
}
