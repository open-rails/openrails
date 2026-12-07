package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/sdktransport"
	"github.com/open-rails/openrails/internal/service"
)

// SDKTransport implements sdktransport.Transport over an in-process *Engine,
// dispatching every SDK route directly to *service.Service inside Engine.Do
// with zero JSON/HTTP overhead.
type SDKTransport struct {
	eng      *Engine
	merchant billing.MerchantID
	invoker  *billingauth.Invoker
	tx       pgx.Tx
}

var _ sdktransport.Transport = (*SDKTransport)(nil)

// NewSDKTransport builds an in-process SDK transport bound to merchant,
// optional invoker (ActingFor), and optional transaction (WithTx).
func (e *Engine) NewSDKTransport(merchant billing.MerchantID, invoker *billingauth.Invoker, tx pgx.Tx) *SDKTransport {
	return &SDKTransport{
		eng:      e,
		merchant: merchant,
		invoker:  invoker,
		tx:       tx,
	}
}

// CheckOpen reports whether the backing engine is still open.
func (t *SDKTransport) CheckOpen() error {
	return t.eng.CheckOpen()
}

// InTx reports whether this transport joins a caller-managed transaction.
func (t *SDKTransport) InTx() bool {
	return t != nil && t.tx != nil
}

// HasInvoker reports whether this transport acts for a host-verified person (ActingFor).
func (t *SDKTransport) HasInvoker() bool {
	return t != nil && t.invoker != nil
}

// Engine returns the backing engine.
func (t *SDKTransport) Engine() *Engine {
	if t == nil {
		return nil
	}
	return t.eng
}

// Merchant returns the bound merchant ID.
func (t *SDKTransport) Merchant() billing.MerchantID {
	if t == nil {
		return billing.MerchantID{}
	}
	return t.merchant
}

// Invoker returns the bound person invoker, or nil.
func (t *SDKTransport) Invoker() *billingauth.Invoker {
	if t == nil {
		return nil
	}
	return t.invoker
}

// WithTx returns a derived SDKTransport joining tx.
func (t *SDKTransport) WithTx(tx pgx.Tx) *SDKTransport {
	return t.eng.NewSDKTransport(t.merchant, t.invoker, tx)
}

// WithInvoker returns a derived SDKTransport acting for invoker.
func (t *SDKTransport) WithInvoker(invoker *billingauth.Invoker) *SDKTransport {
	return t.eng.NewSDKTransport(t.merchant, invoker, t.tx)
}

// Do validates path arguments and transaction bounds, enters the route's host
// gate via Engine.Do, dispatches directly to *service.Service, and writes the
// wire-normalized result into outPtr.
func (t *SDKTransport) Do(ctx context.Context, req sdktransport.Request, outPtr any) error {
	// An id no path carries is refused before any I/O, as over HTTP.
	_, path, _ := strings.Cut(req.Route, " ")
	if _, err := sdktransport.FillPath(path, req.Args); err != nil {
		return err
	}
	if t.tx != nil && !sdktransport.JoinsTx(req.Route) {
		return sdktransport.ErrOutsideTx
	}
	handler, ok := sdkDispatchTable[req.Route]
	if !ok {
		return fmt.Errorf("openrails: unknown in-process SDK route %q", req.Route)
	}
	var result any
	err := t.eng.Do(ctx, Call{
		Route:    req.Route,
		Merchant: t.merchant,
		Invoker:  t.invoker,
		Tx:       t.tx,
		Items:    sdktransport.Items(req.In),
	}, func(ctx context.Context, s *service.Service) error {
		var err error
		result, err = handler(ctx, t, s, req)
		return err
	})
	if err != nil {
		return err
	}
	return sdktransport.WriteResult(outPtr, result)
}

type sdkDispatchFunc func(ctx context.Context, t *SDKTransport, s *service.Service, req sdktransport.Request) (any, error)

// SDKDispatchRoutes returns the sorted list of routes registered in the
// in-process SDK dispatcher.
func SDKDispatchRoutes() []string {
	routes := make([]string, 0, len(sdkDispatchTable))
	for route := range sdkDispatchTable {
		routes = append(routes, route)
	}
	slices.Sort(routes)
	return routes
}

var sdkDispatchTable = map[string]sdkDispatchFunc{
	// Catalog
	"POST /v1/catalog/apply": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		doc, err := sdktransport.DecodeParams[catalog.Application](req.In)
		if err != nil {
			return nil, err
		}
		return s.ApplyCatalogWithKey(ctx, req.IdempotencyKey, doc)
	},
	"GET /v1/catalog/document": func(ctx context.Context, _ *SDKTransport, s *service.Service, _ sdktransport.Request) (any, error) {
		return s.CatalogDocument(ctx)
	},
	"POST /v1/products": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateProductParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreateProduct(ctx, p)
	},
	"GET /v1/products/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseProductID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetProduct(ctx, id)
	},
	sdktransport.RouteProducts: func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.ProductListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListProducts(ctx, p)
	},
	"PATCH /v1/products/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseProductID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.UpdateProductParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdateProduct(ctx, id, p)
	},
	"DELETE /v1/products/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseProductID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.DeleteProductParams](req.In)
		if err != nil {
			return nil, err
		}
		if err := s.DeleteProduct(ctx, id, p); err != nil {
			return nil, err
		}
		return &billing.DeleteResult{ID: id.String(), Deleted: true}, nil
	},
	"POST /v1/prices": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreatePriceParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreatePrice(ctx, p)
	},
	"GET /v1/prices/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		return s.GetPrice(ctx, billing.PriceID(req.Args[0]))
	},
	sdktransport.RoutePrices: func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.PriceListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListPrices(ctx, p)
	},
	"PATCH /v1/prices/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.UpdatePriceParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdatePrice(ctx, billing.PriceID(req.Args[0]), p)
	},
	"POST /v1/price-migrations/preview": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreatePriceMigrationParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.PreviewPriceMigration(ctx, p)
	},
	"POST /v1/price-migrations": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreatePriceMigrationParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreatePriceMigration(ctx, p)
	},
	"GET /v1/price-migrations": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.PriceMigrationListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListPriceMigrations(ctx, p)
	},
	"GET /v1/price-migrations/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParsePriceMigrationID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetPriceMigration(ctx, id)
	},
	"POST /v1/price-migrations/{id}/cancel": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParsePriceMigrationID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.CancelPriceMigration(ctx, id)
	},

	// Entitlements
	sdktransport.RouteCheck: func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CheckEntitlementsParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CheckEntitlements(ctx, p)
	},
	"GET /v1/entitlements": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.EntitlementListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListEntitlements(ctx, p)
	},
	"POST /v1/entitlement-grants": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateEntitlementGrantParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreateProductAccess(ctx, req.IdempotencyKey, p)
	},
	"POST /v1/entitlement-grants/batch": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateEntitlementGrantBatchParams](req.In)
		if err != nil {
			return nil, err
		}
		granted, err := s.GrantProductAccess(ctx, req.IdempotencyKey, p.Items)
		return billing.CreateEntitlementGrantBatchResult{Items: granted}, err
	},
	"POST /v1/entitlement-grants/{id}/revoke": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseEntitlementGrantID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.RevokeEntitlementGrantParams](req.In)
		if err != nil {
			return nil, err
		}
		if err := s.RevokeProductAccess(ctx, id, p); err != nil {
			return nil, err
		}
		return &billing.DeleteResult{ID: id.String(), Deleted: true}, nil
	},
	"GET /v1/entitlement-grants": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.EntitlementGrantListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListProductAccess(ctx, p)
	},

	// Customers & Credit
	"GET /v1/customers": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CustomerListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListCustomers(ctx, p)
	},
	"GET /v1/customers/{customer_id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetCustomer(ctx, id)
	},
	"POST /v1/customers": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateCustomerParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreateCustomer(ctx, p)
	},
	"POST /v1/customers/batch": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.EnsureCustomersParams](req.In)
		if err != nil {
			return nil, err
		}
		if err := s.EnsureCustomers(ctx, p.CustomerIDs); err != nil {
			return billing.EnsureCustomersResult{}, err
		}
		return billing.EnsureCustomersResult{CustomerIDs: p.CustomerIDs}, nil
	},
	"PATCH /v1/customers/{customer_id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.UpdateCustomerParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdateCustomer(ctx, id, p)
	},
	"DELETE /v1/customers/{customer_id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		if err := s.DeleteCustomer(ctx, id); err != nil {
			return nil, err
		}
		return &billing.DeleteResult{ID: id.String(), Deleted: true}, nil
	},
	"POST /v1/customer-sessions": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateCustomerSessionParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreateCustomerSession(ctx, p)
	},
	"DELETE /v1/customer-sessions/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseCustomerSessionID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.RevokeCustomerSession(ctx, id)
	},
	"GET /v1/customers/{customer_id}/addresses": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		cid, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.ListCustomerAddresses(ctx, cid)
	},
	"POST /v1/customers/{customer_id}/addresses": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		cid, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.CreateCustomerAddressParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreateCustomerAddress(ctx, cid, p)
	},
	"GET /v1/customers/{customer_id}/addresses/{address_id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		cid, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		aid, err := billing.ParseAddressID(req.Args[1])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetCustomerAddress(ctx, cid, aid)
	},
	"PATCH /v1/customers/{customer_id}/addresses/{address_id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		cid, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		aid, err := billing.ParseAddressID(req.Args[1])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.UpdateCustomerAddressParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdateCustomerAddress(ctx, cid, aid, p)
	},
	"DELETE /v1/customers/{customer_id}/addresses/{address_id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		cid, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		aid, err := billing.ParseAddressID(req.Args[1])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.DeleteCustomerAddress(ctx, cid, aid)
	},
	"POST /v1/customers/{customer_id}/addresses/{address_id}/default": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		cid, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		aid, err := billing.ParseAddressID(req.Args[1])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.SetDefaultCustomerAddress(ctx, cid, aid)
	},
	"POST /v1/credit-grants": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateCreditGrantParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreateWalletGrant(ctx, p)
	},
	"POST /v1/credit-grants/batch": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateCreditGrantBatchParams](req.In)
		if err != nil {
			return nil, err
		}
		credited, err := s.CreateWalletGrants(ctx, p.Items)
		return billing.CreateCreditGrantBatchResult{Items: credited}, err
	},
	"GET /v1/credit-grants/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseCreditGrantID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetWalletGrant(ctx, id)
	},
	"GET /v1/credit-grants": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreditGrantListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListWalletGrants(ctx, p)
	},
	"GET /v1/customers/{customer_id}/credit-balance": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.GetCreditBalanceParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.GetWallet(ctx, id, string(p.Currency))
	},
	"GET /v1/customers/{customer_id}/credit-transactions": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.CreditTransactionListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListWalletTransactions(ctx, id, p)
	},

	// Subscriptions
	"GET /v1/subscriptions": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.SubscriptionListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListSubscriptions(ctx, p)
	},
	"GET /v1/subscriptions/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseSubscriptionID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetSubscription(ctx, id)
	},
	"POST /v1/subscriptions/{id}/cancel": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseSubscriptionID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.CancelSubscriptionParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CancelSubscription(ctx, id, p)
	},
	"GET /v1/subscriptions/{id}/items": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseSubscriptionID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.ListSubscriptionItems(ctx, id)
	},
	"POST /v1/subscriptions/{id}/items": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseSubscriptionID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.AddSubscriptionItemParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.AddSubscriptionItem(ctx, id, p, req.IdempotencyKey)
	},
	"POST /v1/subscriptions/{id}/items/preview": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseSubscriptionID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.PreviewSubscriptionItemChangeParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.PreviewSubscriptionItemChange(ctx, id, p)
	},
	"PATCH /v1/subscriptions/{id}/items/{item_id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseSubscriptionID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		itemID, err := billing.ParseSubscriptionItemID(req.Args[1])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.UpdateSubscriptionItemParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdateSubscriptionItem(ctx, id, itemID, p, req.IdempotencyKey)
	},
	"DELETE /v1/subscriptions/{id}/items/{item_id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseSubscriptionID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		itemID, err := billing.ParseSubscriptionItemID(req.Args[1])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.RemoveSubscriptionItemParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.RemoveSubscriptionItem(ctx, id, itemID, p, req.IdempotencyKey)
	},

	// Checkouts
	"GET /v1/checkout-sessions": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CheckoutSessionListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListCheckoutSessions(ctx, billing.CustomerID{}, p)
	},
	"POST /v1/checkout-sessions/preview": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.PreviewParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.PreviewMerchantCheckoutSession(ctx, p)
	},
	"POST /v1/checkout-sessions": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateCheckoutSessionParams](req.In)
		if err != nil {
			return nil, err
		}
		out, _, err := s.CreateMerchantCheckoutSession(ctx, p, req.IdempotencyKey)
		return out, err
	},
	"GET /v1/checkout-sessions/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseCheckoutSessionID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetMerchantCheckoutSession(ctx, id)
	},
	"POST /v1/checkout-sessions/{id}/expire": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseCheckoutSessionID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.ExpireCheckoutSession(ctx, id, uuid.Nil)
	},

	// Invoices
	"GET /v1/invoices": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.InvoiceListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListMerchantInvoices(ctx, p)
	},
	"POST /v1/invoices/preview": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.PreviewParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.PreviewMerchantInvoice(ctx, p)
	},
	"POST /v1/invoices": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateInvoiceParams](req.In)
		if err != nil {
			return nil, err
		}
		out, _, err := s.CreateMerchantInvoice(ctx, p, req.IdempotencyKey)
		return out, err
	},
	"GET /v1/invoices/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseInvoiceID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetMerchantInvoice(ctx, id)
	},
	"PATCH /v1/invoices/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseInvoiceID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.UpdateInvoiceParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdateDraftInvoice(ctx, id, p)
	},
	"DELETE /v1/invoices/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseInvoiceID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return struct{}{}, s.DeleteDraftInvoice(ctx, id)
	},
	"POST /v1/invoices/{id}/finalize": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseInvoiceID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		var p billing.FinalizeInvoiceParams
		if req.In != nil {
			p, err = sdktransport.DecodeParams[billing.FinalizeInvoiceParams](req.In)
			if err != nil {
				return nil, err
			}
		}
		return s.FinalizeInvoice(ctx, id, p)
	},
	"POST /v1/invoices/{id}/void": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseInvoiceID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.VoidMerchantInvoice(ctx, id)
	},

	// Credit notes
	"POST /v1/credit-notes": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateCreditNoteParams](req.In)
		if err != nil {
			return nil, err
		}
		out, _, err := s.CreateCreditNote(ctx, req.IdempotencyKey, p)
		return out, err
	},
	"POST /v1/credit-notes/preview": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateCreditNoteParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.PreviewCreditNote(ctx, p)
	},
	"GET /v1/credit-notes": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreditNoteListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListCreditNotes(ctx, p)
	},
	"GET /v1/credit-notes/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseCreditNoteID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetCreditNote(ctx, id)
	},

	// Payments
	"GET /v1/payments": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.PaymentListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListPayments(ctx, p)
	},
	"POST /v1/payments": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.RecordExternalPaymentParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.RecordExternalPaymentView(ctx, p)
	},
	"GET /v1/payments/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParsePaymentID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetPayment(ctx, id)
	},
	"POST /v1/payments/{id}/refunds": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParsePaymentID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.RefundPaymentParams](req.In)
		if err != nil {
			return nil, err
		}
		out, _, err := s.RefundPayment(ctx, req.IdempotencyKey, id, p)
		return out, err
	},

	// Usage sessions
	sdktransport.RouteStartCharge: func(ctx context.Context, t *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.StartUsageSessionParams](req.In)
		if err != nil {
			return nil, err
		}
		var out *billing.UsageSession
		if t.tx != nil {
			out, _, err = s.StartRunningChargeTx(ctx, t.tx, p)
		} else {
			out, _, err = s.StartRunningCharge(ctx, p)
		}
		return out, err
	},
	sdktransport.RouteStopCharge: func(ctx context.Context, t *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.StopUsageSessionParams](req.In)
		if err != nil {
			return nil, err
		}
		if t.tx != nil {
			return s.StopRunningChargeTx(ctx, t.tx, req.Args[0], p)
		}
		return s.StopRunningCharge(ctx, req.Args[0], p)
	},
	"GET /v1/usage-sessions/{reference}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		return s.GetRunningCharge(ctx, req.Args[0])
	},
	"GET /v1/usage-sessions": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.UsageSessionListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListRunningCharges(ctx, p)
	},

	// Usage
	"POST /v1/usage/events": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateUsageEventsParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreateUsageEvents(ctx, p, func(billing.CustomerID) bool { return true })
	},
	"POST /v1/usage/raw": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.IngestRawUsageParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.IngestRawUsage(ctx, p, func(billing.CustomerID) bool { return true })
	},
	"GET /v1/usage/rating-failures": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.UsageRatingFailureListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListUsageRatingFailures(ctx, p)
	},
	"PUT /v1/usage/events/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.AmendUsageEventParams](req.In)
		if err != nil {
			return nil, err
		}
		out, _, err := s.AmendUsageEvent(ctx, req.IdempotencyKey, req.Args[0], p, func(billing.CustomerID) bool { return true })
		return out, err
	},
	"POST /v1/usage/events/{id}/void": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.VoidUsageEventParams](req.In)
		if err != nil {
			return nil, err
		}
		out, _, err := s.VoidUsageEvent(ctx, req.IdempotencyKey, req.Args[0], p, func(billing.CustomerID) bool { return true })
		return out, err
	},
	"POST /v1/usage/backfills": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateUsageBackfillParams](req.In)
		if err != nil {
			return nil, err
		}
		out, _, err := s.CreateUsageBackfill(ctx, req.IdempotencyKey, p, func(billing.CustomerID) bool { return true })
		return out, err
	},
	"GET /v1/usage/backfills/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseUsageBackfillID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetUsageBackfill(ctx, id)
	},
	"POST /v1/meters/{key}/query": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.QueryMeterParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.QueryMeter(ctx, req.Args[0], p)
	},

	// Merchant & Operator controls
	sdktransport.RouteConfiguration: func(ctx context.Context, _ *SDKTransport, s *service.Service, _ sdktransport.Request) (any, error) {
		return s.GetMerchantConfigurationState(ctx)
	},
	"PATCH /v1/configuration": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.UpdateMerchantConfigurationParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdateMerchantConfiguration(ctx, p)
	},
	"GET /v1/controls": func(ctx context.Context, _ *SDKTransport, s *service.Service, _ sdktransport.Request) (any, error) {
		return s.MerchantControls(ctx)
	},
	"PATCH /v1/controls": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[ops.UpdateMerchantControlsParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdateMerchantControls(ctx, p)
	},
	"GET /v1/pending-actions": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.PendingActionsParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListPendingActions(ctx, p)
	},
	"POST /v1/pending-actions/approve": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.ApprovePendingActionsParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ApprovePendingActions(ctx, p)
	},
	"POST /v1/pending-actions/discard": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.DiscardPendingActionsParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.DiscardPendingActions(ctx, p)
	},
	"POST /v1/billing-import": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.DeclaredBilling](req.In)
		if err != nil {
			return nil, err
		}
		return s.ImportBilling(ctx, p, false)
	},

	// Webhook endpoints
	"POST /v1/webhook-endpoints": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateWebhookEndpointParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreateWebhookEndpoint(ctx, p)
	},
	"GET /v1/webhook-endpoints": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.WebhookEndpointListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListWebhookEndpoints(ctx, p)
	},
	"GET /v1/webhook-endpoints/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseWebhookEndpointID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetWebhookEndpoint(ctx, id)
	},
	"PATCH /v1/webhook-endpoints/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseWebhookEndpointID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.UpdateWebhookEndpointParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdateWebhookEndpoint(ctx, id, p)
	},
	"DELETE /v1/webhook-endpoints/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseWebhookEndpointID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.DeleteWebhookEndpoint(ctx, id)
	},
	"POST /v1/webhook-endpoints/{id}/rotate-secret": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseWebhookEndpointID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.RotateWebhookSecretParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.RotateWebhookSecret(ctx, id, p)
	},
	"POST /v1/webhook-endpoints/{id}/test": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseWebhookEndpointID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.TestWebhookEndpoint(ctx, id)
	},
	"GET /v1/webhook-endpoints/{id}/deliveries": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseWebhookEndpointID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.WebhookDeliveryListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListWebhookEndpointDeliveries(ctx, id, p)
	},
	"POST /v1/webhook-endpoints/{id}/deliveries/{delivery_id}/replay": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseWebhookEndpointID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		deliveryID, err := billing.ParseWebhookDeliveryID(req.Args[1])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.ReplayWebhookDelivery(ctx, id, deliveryID)
	},

	// Discounts
	"POST /v1/discounts": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateDiscountParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreateDiscount(ctx, p)
	},
	"GET /v1/discounts/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseDiscountID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetDiscount(ctx, id)
	},
	"GET /v1/discounts": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.DiscountListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListDiscounts(ctx, p)
	},
	"PATCH /v1/discounts/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseDiscountID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.UpdateDiscountParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdateDiscount(ctx, id, p)
	},
	"POST /v1/discount-codes": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateDiscountCodeParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreateDiscountCode(ctx, p)
	},
	"GET /v1/discount-codes/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseDiscountCodeID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetDiscountCode(ctx, id)
	},
	"GET /v1/discount-codes": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.DiscountCodeListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListDiscountCodes(ctx, p)
	},
	"PATCH /v1/discount-codes/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseDiscountCodeID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.UpdateDiscountCodeParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdateDiscountCode(ctx, id, p)
	},

	// Tax rates
	"POST /v1/tax-rates": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.CreateTaxRateParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.CreateTaxRate(ctx, p)
	},
	"GET /v1/tax-rates/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseTaxRateID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.GetTaxRate(ctx, id)
	},
	"GET /v1/tax-rates": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.TaxRateListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListTaxRates(ctx, p)
	},
	"PATCH /v1/tax-rates/{id}": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseTaxRateID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		p, err := sdktransport.DecodeParams[billing.UpdateTaxRateParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.UpdateTaxRate(ctx, id, p)
	},

	// Events
	"GET /v1/events": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.EventListParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.ListEvents(ctx, p)
	},

	// Gate
	"POST /v1/usage/sync": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.SyncUsageParams](req.In)
		if err != nil {
			return nil, err
		}
		return s.SyncUsage(ctx, p, func(billing.CustomerID) bool { return true })
	},
	"GET /v1/customers/{customer_id}/allowances": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseCustomerID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.ListCustomerAllowances(ctx, id)
	},
	"POST /v1/reservations": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		p, err := sdktransport.DecodeParams[billing.AdmitParams](req.In)
		if err != nil {
			return nil, err
		}
		out, _, err := s.Consume(ctx, req.IdempotencyKey, p)
		return out, err
	},
	"POST /v1/reservations/{id}/reverse": func(ctx context.Context, _ *SDKTransport, s *service.Service, req sdktransport.Request) (any, error) {
		id, err := billing.ParseReservationID(req.Args[0])
		if err != nil {
			return nil, sdktransport.InvalidErr(err.Error())
		}
		return s.ReverseConsumption(ctx, id)
	},
}
