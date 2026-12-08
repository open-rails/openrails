package routes

import (
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/http/handlers"
)

var (
	myAddressReadErrors = codes(
		billing.CodeResourceNotFound,
		billing.CodeInvalidParam,
		billing.CodeServiceUnavailable,
	)
	myAddressWriteErrors = codes(
		billing.CodeAddressLimitExceeded,
		billing.CodeResourceNotFound,
		billing.CodeInvalidParam,
		billing.CodeServiceUnavailable,
	)
	customerAddressReadErrors = withCustomer(
		billing.CodeResourceNotFound,
		billing.CodeInvalidParam,
		billing.CodeServiceUnavailable,
	)
	customerAddressWriteErrors = withCustomer(
		billing.CodeAddressLimitExceeded,
		billing.CodeResourceNotFound,
		billing.CodeInvalidParam,
		billing.CodeServiceUnavailable,
	)
)

// customerAddressesRoutes manages merchant-scoped saved postal/shipping
// addresses and the customer's default_address_id pointer.
var customerAddressesRoutes = []Route{
	// Self-service customer routes (/v1/me/addresses*).
	{Method: GET, Path: "/v1/me/addresses", Group: Customer, Auth: AuthCustomer,
		Doc:       "Lists the signed-in customer's saved postal/shipping addresses in creation order along with default_address_id.",
		Responses: []Reply{{200, billing.CustomerAddressList{}}},
		Errors:    myAddressReadErrors, Handler: h(handlers.ListMyAddresses)},
	{Method: POST, Path: "/v1/me/addresses", Group: Customer, Auth: AuthCustomer,
		Doc:     "Saves a new postal/shipping address for the signed-in customer. The first saved address or one with set_default true becomes the default.",
		Request: billing.CreateCustomerAddressParams{}, Responses: []Reply{{201, billing.CustomerAddress{}}},
		Errors: myAddressWriteErrors, Handler: h(handlers.CreateMyAddress)},
	{Method: GET, Path: "/v1/me/addresses/{id}", Group: Customer, Auth: AuthCustomer,
		Doc:       "Reads one saved postal/shipping address of the signed-in customer.",
		Responses: []Reply{{200, billing.CustomerAddress{}}},
		Errors:    myAddressReadErrors, Handler: h(handlers.GetMyAddress)},
	{Method: PATCH, Path: "/v1/me/addresses/{id}", Group: Customer, Auth: AuthCustomer,
		Doc:     "Updates one saved postal/shipping address of the signed-in customer.",
		Request: billing.UpdateCustomerAddressParams{}, Responses: []Reply{{200, billing.CustomerAddress{}}},
		Errors: myAddressWriteErrors, Handler: h(handlers.UpdateMyAddress)},
	{Method: DELETE, Path: "/v1/me/addresses/{id}", Group: Customer, Auth: AuthCustomer,
		Doc:       "Deletes one saved postal/shipping address of the signed-in customer. Deleting the default address clears default_address_id.",
		Responses: []Reply{{200, billing.DeleteResult{}}},
		Errors:    myAddressWriteErrors, Handler: h(handlers.DeleteMyAddress)},
	{Method: PUT, Path: "/v1/me/addresses/{id}/default", Group: Customer, Auth: AuthCustomer,
		Doc:       "Promotes an existing saved address of the signed-in customer to default_address_id.",
		Responses: []Reply{{200, billing.CustomerAddress{}}},
		Errors:    myAddressWriteErrors, Handler: h(handlers.SetMyDefaultAddress)},

	// Merchant staff routes (/v1/customers/{customer_id}/addresses*).
	{Method: GET, Path: "/v1/customers/{customer_id}/addresses", Group: Admin, Auth: AuthMerchant, Name: "ListCustomerAddresses", Level: LevelRead,
		Doc:       "ListCustomerAddresses lists a customer's saved postal/shipping addresses in creation order along with default_address_id.",
		Responses: []Reply{{200, billing.CustomerAddressList{}}},
		Errors:    customerAddressReadErrors, Handler: h(handlers.ListCustomerAddresses)},
	{Method: POST, Path: "/v1/customers/{customer_id}/addresses", Group: Admin, Auth: AuthMerchant, Name: "CreateCustomerAddress", Level: LevelUpdate,
		Doc:     "CreateCustomerAddress saves a new postal/shipping address for a customer. The first saved address or one with set_default true becomes the default.",
		Request: billing.CreateCustomerAddressParams{}, Responses: []Reply{{201, billing.CustomerAddress{}}},
		Errors: customerAddressWriteErrors, Handler: h(handlers.CreateCustomerAddress)},
	{Method: GET, Path: "/v1/customers/{customer_id}/addresses/{address_id}", Group: Admin, Auth: AuthMerchant, Name: "GetCustomerAddress", Level: LevelRead,
		Doc:       "GetCustomerAddress reads one saved postal/shipping address of a customer.",
		Responses: []Reply{{200, billing.CustomerAddress{}}},
		Errors:    customerAddressReadErrors, Handler: h(handlers.GetCustomerAddress)},
	{Method: PATCH, Path: "/v1/customers/{customer_id}/addresses/{address_id}", Group: Admin, Auth: AuthMerchant, Name: "UpdateCustomerAddress", Level: LevelUpdate,
		Doc:     "UpdateCustomerAddress updates one saved postal/shipping address of a customer.",
		Request: billing.UpdateCustomerAddressParams{}, Responses: []Reply{{200, billing.CustomerAddress{}}},
		Errors: customerAddressWriteErrors, Handler: h(handlers.UpdateCustomerAddress)},
	{Method: DELETE, Path: "/v1/customers/{customer_id}/addresses/{address_id}", Group: Admin, Auth: AuthMerchant, Name: "DeleteCustomerAddress", Level: LevelUpdate,
		Doc:       "DeleteCustomerAddress deletes one saved postal/shipping address of a customer. Deleting the default address clears default_address_id.",
		Responses: []Reply{{200, billing.DeleteResult{}}},
		Errors:    customerAddressWriteErrors, Handler: h(handlers.DeleteCustomerAddress)},
	{Method: PUT, Path: "/v1/customers/{customer_id}/addresses/{address_id}/default", Group: Admin, Auth: AuthMerchant, Name: "SetCustomerDefaultAddress", Level: LevelUpdate,
		Doc:       "SetCustomerDefaultAddress promotes an existing saved address of a customer to default_address_id.",
		Responses: []Reply{{200, billing.CustomerAddress{}}},
		Errors:    customerAddressWriteErrors, Handler: h(handlers.SetCustomerDefaultAddress)},
}
