package app

import (
	"context"
	"reflect"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/modules/delinquency"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// followMoneyPolicy follows a change to a merchant's settings: the
// delinquency transitions the new policy made are announced, and its usage
// accounts the new terms put due to bill are checked. A first load counts as
// a change for billing, since the settings may have changed while no process
// served the merchant. It runs once the cache serves the new settings.
func (r *Runtime) followMoneyPolicy(mid billing.MerchantID, previous, current merchantdocs.Set) {
	if r.DB == nil || !current.HasMerchant {
		return
	}
	if _, rejected := current.Rejected[merchantdocs.MerchantDoc]; rejected {
		return
	}
	if previous.HasMerchant && reflect.DeepEqual(previous.Merchant.Value.MerchantSettings, current.Merchant.Value.MerchantSettings) {
		return
	}
	r.Go("money policy follow", func(ctx context.Context) {
		// The hook runs before the cache serves current; marking first would let a
		// billing check read the previous settings and put the account off again.
		if err := r.MerchantConfig.Settled(ctx, mid); err != nil {
			return
		}
		err := r.DB.RunInMerchantScope(ctx, mid, "money policy follow", func(ctx context.Context) error {
			// The cache serves current only after this hook returns: the
			// settings come from it, not from the cache.
			settings, err := merchantconfig.Normalize(current.Merchant.Value.DisplayName, current.Merchant.Value.MerchantSettings)
			if err != nil {
				return err
			}
			if previous.HasMerchant {
				if before, err := merchantconfig.Normalize(previous.Merchant.Value.DisplayName, previous.Merchant.Value.MerchantSettings); err == nil {
					if err := delinquency.MerchantPolicyChange(ctx, r.DB, before, settings, r.Clock.Now().UTC()); err != nil {
						return err
					}
				}
			}
			if r.MoneyService == nil {
				return nil
			}
			return r.MoneyService.MarkUsageAccountsDue(ctx, settings)
		})
		if err != nil && ctx.Err() == nil {
			r.Log.WarnContext(ctx, "money policy: cannot mark the merchant's due work", logx.Err(err), "merchant_id", mid.String())
		}
	})
}
