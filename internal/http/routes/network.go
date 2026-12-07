package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

var (
	networkProfileReadErrors = codes(
		billing.CodeNetworkProfileDeleting,
		billing.CodeResourceNotFound,
		billing.CodeRouteNotFound,
		billing.CodeServiceUnavailable,
	)
	networkProfileWriteErrors = codes(
		billing.CodeInvalidParam,
		billing.CodeNetworkProfileDeleting,
		billing.CodeNetworkProfileUnclaimed,
		billing.CodeResourceConflict,
		billing.CodeResourceNotFound,
		billing.CodeRouteNotFound,
		billing.CodeServiceUnavailable,
	)
	networkProfileDeleteErrors = codes(
		billing.CodeNetworkProfileDeleting,
		billing.CodeNetworkVaultUnavailable,
		billing.CodeResourceNotFound,
		billing.CodeRouteNotFound,
		billing.CodeServiceUnavailable,
	)
	networkAddressReadErrors = codes(
		billing.CodeNetworkProfileDeleting,
		billing.CodeNetworkProfileUnclaimed,
		billing.CodeResourceNotFound,
		billing.CodeRouteNotFound,
		billing.CodeServiceUnavailable,
	)
	networkAddressWriteErrors = codes(
		billing.CodeAddressLimitExceeded,
		billing.CodeInvalidParam,
		billing.CodeNetworkProfileDeleting,
		billing.CodeNetworkProfileUnclaimed,
		billing.CodeResourceNotFound,
		billing.CodeRouteNotFound,
		billing.CodeServiceUnavailable,
	)
	networkPaymentMethodReadErrors = codes(
		billing.CodeNetworkProfileDeleting,
		billing.CodeNetworkProfileUnclaimed,
		billing.CodeResourceNotFound,
		billing.CodeRouteNotFound,
		billing.CodeServiceUnavailable,
	)
	networkPaymentMethodWriteErrors = codes(
		billing.CodeInvalidParam,
		billing.CodeNetworkProfileDeleting,
		billing.CodeNetworkProfileUnclaimed,
		billing.CodeNetworkTermsRequired,
		billing.CodeNetworkVaultUnavailable,
		billing.CodeResourceConflict,
		billing.CodeResourceNotFound,
		billing.CodeRouteNotFound,
		billing.CodeServiceUnavailable,
	)
	networkLinkErrors = codes(
		billing.CodeNetworkProfileDeleting,
		billing.CodeResourceNotFound,
		billing.CodeRouteNotFound,
		billing.CodeServiceUnavailable,
	)
	networkCheckoutPrepareErrors = codes(append(append([]billing.ErrorCode{
		billing.CodeCheckoutSessionNotPayable,
		billing.CodeInvalidParam,
		billing.CodeNetworkCheckoutNotEnabled,
		billing.CodeNetworkProfileDeleting,
		billing.CodeNetworkProfileUnclaimed,
		billing.CodeResourceConflict,
		billing.CodeResourceNotFound,
		billing.CodeRouteNotFound,
		billing.CodeServiceUnavailable,
	}, checkoutTaxErrors...), checkoutShippingErrors...)...)
	networkCheckoutPayErrors = codes(append(append([]billing.ErrorCode{
		billing.CodeIdempotencyKeyRequired,
		billing.CodeNetworkCheckoutNotEnabled,
		billing.CodeNetworkProfileDeleting,
		billing.CodeNetworkProfileUnclaimed,
		billing.CodeNetworkTermsRequired,
		billing.CodeNetworkVaultUnavailable,
		billing.CodeRouteNotFound,
	}, checkoutPayErrors...), checkoutTaxErrors...)...)
)

// networkRoutes is the opt-in deployment-global customer profile surface
// ("Shop Pay" model), mounted ONLY when Config.Network.Enabled is true.
var networkRoutes = []Route{
	{Method: GET, Path: "/v1/network/profile", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:       "Reads (or initializes) the authenticated shopper's claimed deployment-global network profile.",
		Responses: []Reply{{200, handlers.NetworkProfile{}}},
		Errors:    networkProfileReadErrors, Handler: h(handlers.GetNetworkProfile)},
	{Method: PATCH, Path: "/v1/network/profile", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:     "Updates contact fields and/or default address and payment method pointers on the shopper's network profile.",
		Request: handlers.UpdateNetworkProfileParams{}, Responses: []Reply{{200, handlers.NetworkProfile{}}},
		Errors: networkProfileWriteErrors, Handler: h(handlers.UpdateNetworkProfile)},
	{Method: DELETE, Path: "/v1/network/profile", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true, Sensitive: true,
		Doc:       "Performs an idempotent GDPR purge of the shopper's network profile, saved addresses, saved cards, and merchant links.",
		Responses: []Reply{{200, billing.DeleteResult{}}},
		Errors:    networkProfileDeleteErrors, Handler: h(handlers.DeleteNetworkProfile)},

	{Method: GET, Path: "/v1/network/addresses", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:       "Lists the claimed network profile's saved addresses alongside default_address_id.",
		Responses: []Reply{{200, handlers.NetworkAddressList{}}},
		Errors:    networkAddressReadErrors, Handler: h(handlers.ListNetworkAddresses)},
	{Method: POST, Path: "/v1/network/addresses", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:     "Saves a new address on the claimed network profile. The first address or one with set_default true becomes default_address_id.",
		Request: handlers.CreateNetworkAddressParams{}, Responses: []Reply{{201, handlers.NetworkAddress{}}},
		Errors: networkAddressWriteErrors, Handler: h(handlers.CreateNetworkAddress)},
	{Method: GET, Path: "/v1/network/addresses/{address_id}", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:       "Reads one saved address on the claimed network profile.",
		Responses: []Reply{{200, handlers.NetworkAddress{}}},
		Errors:    networkAddressReadErrors, Handler: h(handlers.GetNetworkAddress)},
	{Method: PATCH, Path: "/v1/network/addresses/{address_id}", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:     "Updates one saved address on the claimed network profile.",
		Request: handlers.UpdateNetworkAddressParams{}, Responses: []Reply{{200, handlers.NetworkAddress{}}},
		Errors: networkAddressWriteErrors, Handler: h(handlers.UpdateNetworkAddress)},
	{Method: DELETE, Path: "/v1/network/addresses/{address_id}", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:       "Deletes one saved address from the claimed network profile.",
		Responses: []Reply{{200, billing.DeleteResult{}}},
		Errors:    networkAddressWriteErrors, Handler: h(handlers.DeleteNetworkAddress)},
	{Method: PUT, Path: "/v1/network/addresses/{address_id}/default", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:       "Promotes an existing saved address to default_address_id on the claimed network profile.",
		Responses: []Reply{{200, handlers.NetworkAddress{}}},
		Errors:    networkAddressWriteErrors, Handler: h(handlers.SetDefaultNetworkAddress)},

	{Method: GET, Path: "/v1/network/payment-methods", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:       "Lists the claimed network profile's saved network payment methods alongside default_payment_method_id.",
		Responses: []Reply{{200, handlers.NetworkPaymentMethodList{}}},
		Errors:    networkPaymentMethodReadErrors, Handler: h(handlers.ListNetworkPaymentMethods)},
	{Method: POST, Path: "/v1/network/payment-methods", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:     "Saves a vaulted payment method reference on the claimed network profile.",
		Request: handlers.SaveNetworkPaymentMethodParams{}, Responses: []Reply{{201, handlers.NetworkPaymentMethod{}}},
		Errors: networkPaymentMethodWriteErrors, Handler: h(handlers.SaveNetworkPaymentMethod)},
	{Method: DELETE, Path: "/v1/network/payment-methods/{payment_method_id}", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:       "Safely removes a saved network payment method from active merchants and the configured VaultProvider.",
		Responses: []Reply{{200, handlers.NetworkPaymentMethod{}}},
		Errors:    networkPaymentMethodWriteErrors, Handler: h(handlers.DeleteNetworkPaymentMethod)},
	{Method: PUT, Path: "/v1/network/payment-methods/{payment_method_id}/default", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:       "Promotes an active saved network payment method to default_payment_method_id.",
		Responses: []Reply{{200, handlers.NetworkPaymentMethod{}}},
		Errors:    networkPaymentMethodWriteErrors, Handler: h(handlers.SetDefaultNetworkPaymentMethod)},

	{Method: GET, Path: "/v1/network/links", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:       "Lists active per-merchant customer links for the authenticated network profile.",
		Responses: []Reply{{200, handlers.NetworkLinkList{}}},
		Errors:    networkLinkErrors, Handler: h(handlers.ListNetworkLinks)},
	{Method: DELETE, Path: "/v1/network/links/{link_id}", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:       "Revokes customer consent for one merchant link.",
		Responses: []Reply{{200, handlers.NetworkCustomerLink{}}},
		Errors:    networkLinkErrors, Handler: h(handlers.DeleteNetworkLink)},

	{Method: POST, Path: "/v1/network/checkout-sessions/{checkout_session_id}/prepare", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true,
		Doc:     "Prepares a shared merchant's open checkout session for 1-click Shop Pay checkout: quotes shipping and tax from the selected/default network address and returns saved addresses and cards.",
		Request: handlers.PrepareNetworkCheckoutParams{}, Responses: []Reply{{200, handlers.PrepareNetworkCheckoutResponse{}}},
		Errors: networkCheckoutPrepareErrors, Handler: h(handlers.PrepareNetworkCheckout)},
	{Method: POST, Path: "/v1/network/checkout-sessions/{checkout_session_id}/pay", Group: Network, Auth: AuthNetwork, When: FeatureNetwork, NoConn: true, IdempotencyKey: true,
		Doc:     "Completes a shared merchant's open checkout session in 1 click using a saved network card, minting a distinct random merchant customer_id per merchant and settling onto an immutable billing.invoice.",
		Request: handlers.PayNetworkCheckoutParams{}, Responses: []Reply{{200, handlers.PayNetworkCheckoutResponse{}}},
		Errors: networkCheckoutPayErrors, Handler: h(handlers.PayNetworkCheckout)},
}
