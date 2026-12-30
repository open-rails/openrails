package app

import (
	"context"
	"errors"
	"reflect"
	"slices"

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

// AddCustomerErasedHook registers idempotent cleanup to run after erasure commits.
// Register the same hooks on each worker replica before starting workers.
func (r *Runtime) AddCustomerErasedHook(fn func(context.Context, billing.MerchantID, billing.CustomerID) error) {
	if r == nil || fn == nil {
		return
	}
	r.customerErasureMu.Lock()
	defer r.customerErasureMu.Unlock()
	r.customerErasureHooks = append(r.customerErasureHooks, fn)
}

// OnCustomerErased propagates a merchant customer erasure (customer.erased) to
// the opt-in network layer and any registered host erasure hooks.
func (r *Runtime) OnCustomerErased(ctx context.Context, merchantID billing.MerchantID, customerID billing.CustomerID) error {
	if r == nil || merchantID.IsZero() || customerID.IsZero() {
		return nil
	}
	var errs []error
	if r.NetworkEnabled() {
		res, err := r.Network.HandleMerchantCustomerErased(ctx, merchantID, customerID)
		if err != nil {
			r.Log.ErrorContext(ctx, "network: customer erasure cleanup failed", logx.Err(err), "merchant_id", merchantID.String(), "customer_id", customerID.String())
			errs = append(errs, err)
		} else if res.LinksRevoked > 0 || res.ProvisionedMethodsMarkedRemoved > 0 {
			r.Log.InfoContext(ctx, "network: cleaned up erased merchant customer",
				"merchant_id", merchantID.String(),
				"customer_id", customerID.String(),
				"links_revoked", res.LinksRevoked,
				"provisioned_methods_marked_removed", res.ProvisionedMethodsMarkedRemoved,
			)
		}
	}
	r.customerErasureMu.RLock()
	hooks := slices.Clone(r.customerErasureHooks)
	r.customerErasureMu.RUnlock()
	for _, fn := range hooks {
		if err := fn(ctx, merchantID, customerID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// SetHeldMailCounter registers a hook that reports how many customer emails
// remain held for a merchant in an external delivery outbox.
func (r *Runtime) SetHeldMailCounter(fn func(context.Context, billing.MerchantID) (int64, error)) {
	if r == nil {
		return
	}
	r.heldMailCounterMu.Lock()
	r.heldMailCounter = fn
	r.heldMailCounterMu.Unlock()
}

// HeldMailCount reports how many customer emails remain held for merchantID,
// returning 0 when no counter is registered.
func (r *Runtime) HeldMailCount(ctx context.Context, merchantID billing.MerchantID) (int64, error) {
	if r == nil || merchantID.IsZero() {
		return 0, nil
	}
	r.heldMailCounterMu.RLock()
	fn := r.heldMailCounter
	r.heldMailCounterMu.RUnlock()
	if fn == nil {
		return 0, nil
	}
	return fn(ctx, merchantID)
}
