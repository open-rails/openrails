package server

import (
	"context"

	"github.com/open-rails/authkit/auth"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/http/wireform"
	"github.com/open-rails/openrails/internal/service"
)

// A hosted product's operations on one merchant: its PSPs, and the network
// wallet's cards and payments there. Each runs in process as its route
// does, after the route's gate for the host acting on merchant (the merchant
// live, its rules and operation limit), and answers what the route answers;
// a refusal is a *billing.StatusError. No *openrails.Client operation
// offers them. The caller authorizes and audits each call.

// ListPSPs is one page of the merchant's PSPs, as GET /v1/merchant/psps.
func (s *Server) ListPSPs(ctx context.Context, merchant billing.MerchantID, params billing.PSPListParams) (*billing.ListPage[billing.PSP], error) {
	return do(ctx, s, "GET /v1/merchant/psps", merchant, nil, func(ctx context.Context, svc *service.Service) (*billing.ListPage[billing.PSP], error) {
		return svc.ListPSPs(ctx, params)
	})
}

// CreatePSP arms a PSP, as POST /v1/merchant/psps: its credentials checked
// with the provider, then written to the merchant's configuration in Vault.
func (s *Server) CreatePSP(ctx context.Context, merchant billing.MerchantID, params billing.CreatePSPParams) (*billing.PSP, error) {
	return do(ctx, s, "POST /v1/merchant/psps", merchant, nil, func(ctx context.Context, svc *service.Service) (*billing.PSP, error) {
		return svc.CreatePSP(ctx, params)
	})
}

// UpdatePSP changes a PSP's settings, rotates its credentials or archives
// it, as PATCH /v1/merchant/psps/{id}. Another merchant's PSP is
// psp_not_found.
func (s *Server) UpdatePSP(ctx context.Context, merchant billing.MerchantID, id billing.PSPID, params billing.UpdatePSPParams) (*billing.PSP, error) {
	return do(ctx, s, "PATCH /v1/merchant/psps/{id}", merchant, nil, func(ctx context.Context, svc *service.Service) (*billing.PSP, error) {
		return svc.UpdatePSP(ctx, id, params)
	})
}

// WalletPaymentMethods is the customer's cards among ids, newest first, as
// GET /v1/admin/customers/{customer_id}/payment-methods naming ids.
func (s *Server) WalletPaymentMethods(ctx context.Context, merchant billing.MerchantID, customer billing.CustomerID, ids []billing.PaymentMethodID) ([]billing.PaymentMethod, error) {
	return do(ctx, s, "GET /v1/admin/customers/{customer_id}/payment-methods", merchant, nil, func(ctx context.Context, svc *service.Service) ([]billing.PaymentMethod, error) {
		return svc.CustomerPaymentMethods(ctx, customer, ids)
	})
}

// RemoveWalletPaymentMethod removes the customer's card once its holder
// confirms it, as DELETE /v1/admin/customers/{customer_id}/payment-methods/{id};
// a retry answers the confirmed removal. A nil invoker is the host's own
// work; a person's removal spends their destructive-action and
// administrative limits, as their own request would.
func (s *Server) RemoveWalletPaymentMethod(ctx context.Context, merchant billing.MerchantID, customer billing.CustomerID, id billing.PaymentMethodID, invoker *auth.Invoker) error {
	_, err := do(ctx, s, "DELETE /v1/admin/customers/{customer_id}/payment-methods/{id}", merchant, invoker, func(ctx context.Context, svc *service.Service) (struct{}, error) {
		return struct{}{}, svc.DeletePaymentMethod(ctx, customer, id)
	})
	return err
}

// WalletPaymentReceipt is the collection the customer's pay request with
// Idempotency-Key key made on the merchant's invoice, as GET
// /v1/app/invoices/{id}/collection. Another merchant's invoice is
// resource_not_found.
func (s *Server) WalletPaymentReceipt(ctx context.Context, merchant billing.MerchantID, invoice billing.InvoiceID, key string) (*billing.Collection, error) {
	return do(ctx, s, "GET /v1/app/invoices/{id}/collection", merchant, nil, func(ctx context.Context, svc *service.Service) (*billing.Collection, error) {
		return svc.GetInvoiceCollection(ctx, nil, invoice, key)
	})
}

// do runs op as route's operation for the host on merchant, acting for
// invoker when set, and answers it in its wire form.
func do[T any](ctx context.Context, s *Server, route string, merchant billing.MerchantID, invoker *auth.Invoker, op func(context.Context, *service.Service) (T, error)) (T, error) {
	var out T
	err := engine.Of(s.engine).Do(ctx, engine.Call{Route: route, Merchant: merchant, Invoker: invoker}, func(ctx context.Context, svc *service.Service) error {
		var err error
		out, err = op(ctx, svc)
		return err
	})
	if err != nil {
		var zero T
		return zero, err
	}
	// Times in UTC and empty lists [], as the route writes them.
	if wire, ok := wireform.Of(out).(T); ok {
		out = wire
	}
	return out, nil
}
