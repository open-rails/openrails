package app

import (
	"context"
	"reflect"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/logx"
)

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Func, reflect.Interface, reflect.Slice, reflect.Chan:
		return rv.IsNil()
	}
	return false
}

// NetworkEnabled reports whether the opt-in deployment-global customer profile
// layer is configured and initialized on this runtime.
func (r *Runtime) NetworkEnabled() bool {
	return r != nil && r.Config != nil && r.Config.Network.Enabled && r.Network != nil
}

// OnMerchantRetired propagates a merchant retirement/deletion to the opt-in
// network layer so all links for merchantID are revoked (revoked_by='merchant_left')
// and all provisioned_methods rows for merchantID are marked removed=true.
// No-op when Network is disabled.
func (r *Runtime) OnMerchantRetired(ctx context.Context, merchantID billing.MerchantID) error {
	if !r.NetworkEnabled() || merchantID.IsZero() {
		return nil
	}
	res, err := r.Network.HandleMerchantRetired(ctx, merchantID)
	if err != nil {
		r.Log.ErrorContext(ctx, "network: merchant retirement cleanup failed", logx.Err(err), "merchant_id", merchantID.String())
		return err
	}
	if res.LinksRevoked > 0 || res.ProvisionedMethodsMarkedRemoved > 0 {
		r.Log.InfoContext(ctx, "network: cleaned up retired merchant",
			"merchant_id", merchantID.String(),
			"links_revoked", res.LinksRevoked,
			"provisioned_methods_marked_removed", res.ProvisionedMethodsMarkedRemoved,
		)
	}
	return nil
}

// OnCustomerErased propagates a merchant customer erasure (customer.erased) to
// the opt-in network layer so that merchant's customer_links row is revoked
// (revoked_by='merchant_erased') and its provisioned_methods rows are marked
// removed=true without affecting any other merchant. No-op when Network is disabled.
func (r *Runtime) OnCustomerErased(ctx context.Context, merchantID billing.MerchantID, customerID billing.CustomerID) error {
	if !r.NetworkEnabled() || merchantID.IsZero() || customerID.IsZero() {
		return nil
	}
	res, err := r.Network.HandleMerchantCustomerErased(ctx, merchantID, customerID)
	if err != nil {
		r.Log.ErrorContext(ctx, "network: customer erasure cleanup failed", logx.Err(err), "merchant_id", merchantID.String(), "customer_id", customerID.String())
		return err
	}
	if res.LinksRevoked > 0 || res.ProvisionedMethodsMarkedRemoved > 0 {
		r.Log.InfoContext(ctx, "network: cleaned up erased merchant customer",
			"merchant_id", merchantID.String(),
			"customer_id", customerID.String(),
			"links_revoked", res.LinksRevoked,
			"provisioned_methods_marked_removed", res.ProvisionedMethodsMarkedRemoved,
		)
	}
	return nil
}
