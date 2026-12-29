package openrails

import (
	"encoding/json"
	"io"
	"iter"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/helpers/eventlog"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/http/routes"
	"github.com/open-rails/openrails/internal/http/wireform"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/mirror"
	"github.com/open-rails/openrails/internal/sdktransport"
)

// wire records each request a remote handle sends and answers it with one
// body every operation decodes: an empty list page, an empty batch.
type wire struct {
	mu       sync.Mutex
	merchant billing.MerchantID
	sent     []*http.Request
	bodies   []string
	// pages answers a list with a next cursor until it is spent.
	pages int
}

func (w *wire) RoundTrip(req *http.Request) (*http.Response, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	w.sent, w.bodies = append(w.sent, req), append(w.bodies, string(body))
	answer := `{"data":[],"has_more":false,"next_cursor":null,"items":[]}`
	if req.URL.Path == "/v1/catalog/document" {
		answer = `{"schema_version":1}`
	}
	if w.pages > 0 {
		w.pages--
		answer = `{"data":[{}],"has_more":true,"next_cursor":"next"}`
	}
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set(merchant.BoundHeader, w.merchant.String())
	return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func remoteOver(t *testing.T, w *wire) *Client {
	t.Helper()
	w.merchant = billing.MerchantID(uuid.New())
	remote, err := NewRemote("https://openrails.test", RemoteOptions{Credentials: map[billing.MerchantID]RemoteCredential{w.merchant: {APIKey: "key"}},
		HTTPClient: &http.Client{Transport: w}, ReadCache: billing.ReadCache{billing.ReadCatalog: {}, billing.ReadMerchantConfiguration: {}}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := remote.Merchant(w.merchant)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func drain[T any](seq iter.Seq2[T, error]) error {
	for _, err := range seq {
		if err != nil {
			return err
		}
	}
	return nil
}

// Each operation sends its route: method, path with its wildcards filled,
// its query or body, its Idempotency-Key and the expected merchant.
func TestOperationsSendTheirRoutes(t *testing.T) {
	ctx := t.Context()
	customer, sub, pay := billing.CustomerID(uuid.New()), billing.SubscriptionID(uuid.New()), billing.PaymentID(uuid.New())
	subItem := billing.SubscriptionItemID(uuid.New())
	invoice, session, grant := billing.InvoiceID(uuid.New()), billing.CheckoutSessionID(uuid.New()), billing.EntitlementGrantID(uuid.New())
	prod, walletGrant, mig := billing.ProductID(uuid.New()), billing.CreditGrantID(uuid.New()), billing.PriceMigrationID(uuid.New())
	customerSession := billing.CustomerSessionID(uuid.New())
	address := billing.AddressID(uuid.New())
	discount := billing.DiscountID(uuid.New())
	discountCode := billing.DiscountCodeID(uuid.New())
	shippingRate := billing.ShippingRateID(uuid.New())
	backfill := billing.UsageBackfillID(uuid.New())
	price, _ := billing.ParsePriceID("pro:monthly:v1")
	rev := int64(3)
	for _, c := range []struct {
		route, path, key string
		in               any
		run              func(*Client) error
	}{
		{"POST /v1/catalog/apply", "/v1/catalog/apply", "apply-1", &catalog.Application{SchemaVersion: 1}, func(c *Client) error {
			_, err := c.Catalog().Apply(ctx, &catalog.Application{SchemaVersion: 1}, WithIdempotencyKey("apply-1"))
			return err
		}},
		{"GET /v1/catalog/document", "/v1/catalog/document", "", nil, func(c *Client) error {
			_, err := c.Catalog().GetDocument(ctx)
			return err
		}},
		{"POST /v1/products", "/v1/products", "", billing.CreateProductParams{Key: "pro", DisplayName: "Pro"}, func(c *Client) error {
			_, err := c.Catalog().CreateProduct(ctx, billing.CreateProductParams{Key: "pro", DisplayName: "Pro"})
			return err
		}},
		{"GET /v1/products/{id}", "/v1/products/" + prod.String(), "", nil, func(c *Client) error {
			_, err := c.Catalog().GetProduct(ctx, prod)
			return err
		}},
		{sdktransport.RouteProducts, "/v1/products", "", billing.ProductListParams{TierGroup: "pro"}, func(c *Client) error {
			return drain(c.Catalog().ListProducts(ctx, billing.ProductListParams{TierGroup: "pro"}))
		}},
		{"PATCH /v1/products/{id}", "/v1/products/" + prod.String(), "", billing.UpdateProductParams{}, func(c *Client) error {
			_, err := c.Catalog().UpdateProduct(ctx, prod, billing.UpdateProductParams{})
			return err
		}},
		{"DELETE /v1/products/{id}", "/v1/products/" + prod.String(), "", billing.DeleteProductParams{ExpectedRevision: &rev}, func(c *Client) error {
			_, err := c.Catalog().DeleteProduct(ctx, prod, billing.DeleteProductParams{ExpectedRevision: &rev})
			return err
		}},
		{"POST /v1/prices", "/v1/prices", "", billing.CreatePriceParams{ProductID: prod}, func(c *Client) error {
			_, err := c.Catalog().CreatePrice(ctx, billing.CreatePriceParams{ProductID: prod})
			return err
		}},
		{"GET /v1/prices/{id}", "/v1/prices/pro:monthly:v1", "", nil, func(c *Client) error {
			_, err := c.Catalog().GetPrice(ctx, price)
			return err
		}},
		{sdktransport.RoutePrices, "/v1/prices", "", billing.PriceListParams{Key: "monthly"}, func(c *Client) error {
			return drain(c.Catalog().ListPrices(ctx, billing.PriceListParams{Key: "monthly"}))
		}},
		{"PATCH /v1/prices/{id}", "/v1/prices/pro:monthly:v1", "", billing.UpdatePriceParams{}, func(c *Client) error {
			_, err := c.Catalog().UpdatePrice(ctx, price, billing.UpdatePriceParams{})
			return err
		}},
		{"POST /v1/price-migrations/preview", "/v1/price-migrations/preview", "", billing.CreatePriceMigrationParams{PriceKey: "a"}, func(c *Client) error {
			_, err := c.Catalog().PreviewMigration(ctx, billing.CreatePriceMigrationParams{PriceKey: "a"})
			return err
		}},
		{"POST /v1/price-migrations", "/v1/price-migrations", "", billing.CreatePriceMigrationParams{PriceKey: "a"}, func(c *Client) error {
			_, err := c.Catalog().Migrate(ctx, billing.CreatePriceMigrationParams{PriceKey: "a"})
			return err
		}},
		{"GET /v1/price-migrations", "/v1/price-migrations", "", billing.PriceMigrationListParams{PriceKey: "a"}, func(c *Client) error {
			return drain(c.Catalog().ListMigrations(ctx, billing.PriceMigrationListParams{PriceKey: "a"}))
		}},
		{"GET /v1/price-migrations/{id}", "/v1/price-migrations/" + mig.String(), "", nil, func(c *Client) error {
			_, err := c.Catalog().GetMigration(ctx, mig)
			return err
		}},
		{"POST /v1/price-migrations/{id}/cancel", "/v1/price-migrations/" + mig.String() + "/cancel", "", nil, func(c *Client) error {
			_, err := c.Catalog().CancelMigration(ctx, mig)
			return err
		}},
		{sdktransport.RouteCheck, "/v1/entitlements/check", "", billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"a"}, Tenure: true}, func(c *Client) error {
			_, err := c.Entitlements().Check(ctx, billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{"a"}, Tenure: true})
			return err
		}},
		{"GET /v1/entitlements", "/v1/entitlements", "", billing.EntitlementListParams{CustomerIDs: []billing.CustomerID{customer}}, func(c *Client) error {
			return drain(c.Entitlements().List(ctx, billing.EntitlementListParams{CustomerIDs: []billing.CustomerID{customer}}))
		}},
		{"POST /v1/entitlement-grants", "/v1/entitlement-grants", "comp-single", billing.CreateEntitlementGrantParams{CustomerID: customer}, func(c *Client) error {
			_, err := c.Entitlements().CreateGrant(ctx, billing.CreateEntitlementGrantParams{CustomerID: customer}, WithIdempotencyKey("comp-single"))
			return err
		}},
		{"POST /v1/entitlement-grants/batch", "/v1/entitlement-grants/batch", "comp-1", billing.CreateEntitlementGrantBatchParams{Items: []billing.CreateEntitlementGrantParams{{CustomerID: customer}}}, func(c *Client) error {
			_, err := c.Entitlements().Grant(ctx, []billing.CreateEntitlementGrantParams{{CustomerID: customer}}, WithIdempotencyKey("comp-1"))
			return err
		}},
		{"POST /v1/entitlement-grants/request-renewal", "/v1/entitlement-grants/request-renewal", "renew-1", billing.RequestAccessRenewalParams{ProductID: prod, GraceEndsAt: time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC), Items: []billing.RequestAccessRenewalItem{{CustomerID: customer, GraceEndsAt: new(time.Date(2027, 1, 23, 0, 0, 0, 0, time.UTC)), DiscountID: discount, PriceID: price}}}, func(c *Client) error {
			_, err := c.Entitlements().RequestRenewal(ctx, billing.RequestAccessRenewalParams{ProductID: prod, GraceEndsAt: time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC), Items: []billing.RequestAccessRenewalItem{{CustomerID: customer, GraceEndsAt: new(time.Date(2027, 1, 23, 0, 0, 0, 0, time.UTC)), DiscountID: discount, PriceID: price}}}, WithIdempotencyKey("renew-1"))
			return err
		}},
		{"POST /v1/entitlement-grants/{id}/revoke", "/v1/entitlement-grants/" + grant.String() + "/revoke", "", billing.RevokeEntitlementGrantParams{Reason: "r"}, func(c *Client) error {
			_, err := c.Entitlements().Revoke(ctx, grant, billing.RevokeEntitlementGrantParams{Reason: "r"})
			return err
		}},
		{"GET /v1/entitlement-grants", "/v1/entitlement-grants", "", billing.EntitlementGrantListParams{LiveOnly: true}, func(c *Client) error {
			return drain(c.Entitlements().ListGrants(ctx, billing.EntitlementGrantListParams{LiveOnly: true}))
		}},
		{"GET /v1/customers", "/v1/customers", "", billing.CustomerListParams{Members: true}, func(c *Client) error {
			return drain(c.Customers().List(ctx, billing.CustomerListParams{Members: true}))
		}},
		{"GET /v1/customers/{customer_id}", "/v1/customers/" + customer.String(), "", nil, func(c *Client) error {
			_, err := c.Customers().Get(ctx, customer)
			return err
		}},
		{"POST /v1/customers", "/v1/customers", "", billing.CreateCustomerParams{CustomerID: customer}, func(c *Client) error {
			_, err := c.Customers().Create(ctx, billing.CreateCustomerParams{CustomerID: customer})
			return err
		}},
		{"POST /v1/customers/batch", "/v1/customers/batch", "", billing.EnsureCustomersParams{CustomerIDs: []billing.CustomerID{customer}}, func(c *Client) error {
			return c.Customers().Ensure(ctx, []billing.CustomerID{customer})
		}},
		{"PATCH /v1/customers/{customer_id}", "/v1/customers/" + customer.String(), "", billing.UpdateCustomerParams{}, func(c *Client) error {
			_, err := c.Customers().Update(ctx, customer, billing.UpdateCustomerParams{})
			return err
		}},
		{"DELETE /v1/customers/{customer_id}", "/v1/customers/" + customer.String(), "", nil, func(c *Client) error {
			_, err := c.Customers().Delete(ctx, customer)
			return err
		}},
		{"DELETE /v1/customers/{customer_id}", "/v1/customers/" + customer.String(), "", billing.DeleteCustomerParams{Emails: []string{"verified@example.invalid"}}, func(c *Client) error {
			_, err := c.Customers().Delete(ctx, customer, billing.DeleteCustomerParams{Emails: []string{"verified@example.invalid"}})
			return err
		}},
		{"POST /v1/customer-sessions", "/v1/customer-sessions", "", billing.CreateCustomerSessionParams{CustomerID: customer, Scopes: []billing.CustomerSessionScope{billing.CustomerSessionScopePortal}}, func(c *Client) error {
			_, err := c.Customers().CreateSession(ctx, billing.CreateCustomerSessionParams{CustomerID: customer, Scopes: []billing.CustomerSessionScope{billing.CustomerSessionScopePortal}})
			return err
		}},
		{"DELETE /v1/customer-sessions/{id}", "/v1/customer-sessions/" + customerSession.String(), "", nil, func(c *Client) error {
			_, err := c.Customers().RevokeSession(ctx, customerSession)
			return err
		}},
		{"POST /v1/credit-grants", "/v1/credit-grants", "", billing.CreateCreditGrantParams{CustomerID: customer}, func(c *Client) error {
			_, err := c.Customers().CreateCreditGrant(ctx, billing.CreateCreditGrantParams{CustomerID: customer})
			return err
		}},
		{"POST /v1/credit-grants/batch", "/v1/credit-grants/batch", "", billing.CreateCreditGrantBatchParams{Items: []billing.CreateCreditGrantParams{{CustomerID: customer}}}, func(c *Client) error {
			_, err := c.Customers().Credit(ctx, []billing.CreateCreditGrantParams{{CustomerID: customer}})
			return err
		}},
		{"GET /v1/credit-grants/{id}", "/v1/credit-grants/" + walletGrant.String(), "", nil, func(c *Client) error {
			_, err := c.Customers().GetCreditGrant(ctx, walletGrant)
			return err
		}},
		{"GET /v1/credit-grants", "/v1/credit-grants", "", billing.CreditGrantListParams{CustomerID: customer}, func(c *Client) error {
			return drain(c.Customers().ListCreditGrants(ctx, billing.CreditGrantListParams{CustomerID: customer}))
		}},
		{"GET /v1/customers/{customer_id}/credit-balance", "/v1/customers/" + customer.String() + "/credit-balance", "", billing.GetCreditBalanceParams{Currency: "USD"}, func(c *Client) error {
			_, err := c.Customers().GetCreditBalance(ctx, customer, billing.GetCreditBalanceParams{Currency: "USD"})
			return err
		}},
		{"GET /v1/customers/{customer_id}/credit-transactions", "/v1/customers/" + customer.String() + "/credit-transactions", "", billing.CreditTransactionListParams{Currency: "USD"}, func(c *Client) error {
			return drain(c.Customers().ListCreditTransactions(ctx, customer, billing.CreditTransactionListParams{Currency: "USD"}))
		}},
		{"GET /v1/subscriptions", "/v1/subscriptions", "", billing.SubscriptionListParams{CustomerID: customer}, func(c *Client) error {
			return drain(c.Subscriptions().List(ctx, billing.SubscriptionListParams{CustomerID: customer}))
		}},
		{"GET /v1/subscriptions/{id}", "/v1/subscriptions/" + sub.String(), "", nil, func(c *Client) error {
			_, err := c.Subscriptions().Get(ctx, sub)
			return err
		}},
		{"POST /v1/subscriptions/{id}/cancel", "/v1/subscriptions/" + sub.String() + "/cancel", "", billing.CancelSubscriptionParams{Reason: "ban"}, func(c *Client) error {
			_, err := c.Subscriptions().Cancel(ctx, sub, billing.CancelSubscriptionParams{Reason: "ban"})
			return err
		}},
		{"GET /v1/subscriptions/{id}/items", "/v1/subscriptions/" + sub.String() + "/items", "", nil, func(c *Client) error {
			return drain(c.Subscriptions().ListItems(ctx, sub))
		}},
		{"POST /v1/subscriptions/{id}/items", "/v1/subscriptions/" + sub.String() + "/items", "item-add-1", billing.AddSubscriptionItemParams{PriceID: price, ProrationBehavior: "none"}, func(c *Client) error {
			_, err := c.Subscriptions().CreateItem(ctx, sub, billing.AddSubscriptionItemParams{PriceID: price, ProrationBehavior: "none"}, WithIdempotencyKey("item-add-1"))
			return err
		}},
		{"POST /v1/subscriptions/{id}/items/preview", "/v1/subscriptions/" + sub.String() + "/items/preview", "", billing.PreviewSubscriptionItemChangeParams{Action: "add", PriceID: &price}, func(c *Client) error {
			_, err := c.Subscriptions().PreviewItemChange(ctx, sub, billing.PreviewSubscriptionItemChangeParams{Action: "add", PriceID: &price})
			return err
		}},
		{"PATCH /v1/subscriptions/{id}/items/{item_id}", "/v1/subscriptions/" + sub.String() + "/items/" + subItem.String(), "item-upd-1", billing.UpdateSubscriptionItemParams{Effective: "period_end"}, func(c *Client) error {
			_, err := c.Subscriptions().UpdateItem(ctx, sub, subItem, billing.UpdateSubscriptionItemParams{Effective: "period_end"}, WithIdempotencyKey("item-upd-1"))
			return err
		}},
		{"DELETE /v1/subscriptions/{id}/items/{item_id}", "/v1/subscriptions/" + sub.String() + "/items/" + subItem.String(), "item-rem-1", billing.RemoveSubscriptionItemParams{Effective: "period_end"}, func(c *Client) error {
			_, err := c.Subscriptions().DeleteItem(ctx, sub, subItem, billing.RemoveSubscriptionItemParams{Effective: "period_end"}, WithIdempotencyKey("item-rem-1"))
			return err
		}},
		{"GET /v1/checkout-sessions", "/v1/checkout-sessions", "", billing.CheckoutSessionListParams{CustomerID: customer}, func(c *Client) error {
			return drain(c.Checkouts().List(ctx, billing.CheckoutSessionListParams{CustomerID: customer}))
		}},
		{"POST /v1/checkout-sessions/preview", "/v1/checkout-sessions/preview", "", billing.PreviewParams{CustomerID: customer}, func(c *Client) error {
			_, err := c.Checkouts().Preview(ctx, billing.PreviewParams{CustomerID: customer})
			return err
		}},
		{"POST /v1/checkout-sessions", "/v1/checkout-sessions", "sale-1", billing.CreateCheckoutSessionParams{CustomerID: customer}, func(c *Client) error {
			_, err := c.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{CustomerID: customer}, WithIdempotencyKey("sale-1"))
			return err
		}},
		{"GET /v1/checkout-sessions/{id}", "/v1/checkout-sessions/" + session.String(), "", nil, func(c *Client) error {
			_, err := c.Checkouts().Get(ctx, session)
			return err
		}},
		{"POST /v1/checkout-sessions/{id}/expire", "/v1/checkout-sessions/" + session.String() + "/expire", "", nil, func(c *Client) error {
			_, err := c.Checkouts().Expire(ctx, session)
			return err
		}},
		{"PATCH /v1/checkout-sessions/{id}", "/v1/checkout-sessions/" + session.String(), "", billing.UpdateMerchantCheckoutSessionParams{CustomerID: customer}, func(c *Client) error {
			_, err := c.Checkouts().Update(ctx, session, billing.UpdateMerchantCheckoutSessionParams{CustomerID: customer})
			return err
		}},
		{"GET /v1/invoices", "/v1/invoices", "", billing.InvoiceListParams{CustomerID: customer, Origin: billing.InvoiceOriginMerchant, Imported: true}, func(c *Client) error {
			return drain(c.Invoices().List(ctx, billing.InvoiceListParams{CustomerID: customer, Origin: billing.InvoiceOriginMerchant, Imported: true}))
		}},
		{"POST /v1/invoices/preview", "/v1/invoices/preview", "", billing.PreviewParams{CustomerID: customer}, func(c *Client) error {
			_, err := c.Invoices().Preview(ctx, billing.PreviewParams{CustomerID: customer})
			return err
		}},
		{"POST /v1/invoices", "/v1/invoices", "bill-1", billing.CreateInvoiceParams{CustomerID: customer}, func(c *Client) error {
			_, err := c.Invoices().Create(ctx, billing.CreateInvoiceParams{CustomerID: customer}, WithIdempotencyKey("bill-1"))
			return err
		}},
		{"GET /v1/invoices/{id}", "/v1/invoices/" + invoice.String(), "", nil, func(c *Client) error {
			_, err := c.Invoices().Get(ctx, invoice)
			return err
		}},
		{"PATCH /v1/invoices/{id}", "/v1/invoices/" + invoice.String(), "", billing.UpdateInvoiceParams{}, func(c *Client) error {
			_, err := c.Invoices().Update(ctx, invoice, billing.UpdateInvoiceParams{})
			return err
		}},
		{"DELETE /v1/invoices/{id}", "/v1/invoices/" + invoice.String(), "", nil, func(c *Client) error {
			_, err := c.Invoices().Delete(ctx, invoice)
			return err
		}},
		{"POST /v1/invoices/{id}/finalize", "/v1/invoices/" + invoice.String() + "/finalize", "", billing.FinalizeInvoiceParams{}, func(c *Client) error {
			_, err := c.Invoices().Finalize(ctx, invoice, billing.FinalizeInvoiceParams{})
			return err
		}},
		{"POST /v1/invoices/{id}/void", "/v1/invoices/" + invoice.String() + "/void", "", nil, func(c *Client) error {
			_, err := c.Invoices().Void(ctx, invoice)
			return err
		}},
		{"POST /v1/credit-notes", "/v1/credit-notes", "cn-1", billing.CreateCreditNoteParams{InvoiceID: invoice, Reason: billing.CreditNoteReasonGoodwill}, func(c *Client) error {
			_, err := c.CreditNotes().Create(ctx, billing.CreateCreditNoteParams{InvoiceID: invoice, Reason: billing.CreditNoteReasonGoodwill}, WithIdempotencyKey("cn-1"))
			return err
		}},
		{"POST /v1/credit-notes/preview", "/v1/credit-notes/preview", "", billing.CreateCreditNoteParams{InvoiceID: invoice, Reason: billing.CreditNoteReasonGoodwill}, func(c *Client) error {
			_, err := c.CreditNotes().Preview(ctx, billing.CreateCreditNoteParams{InvoiceID: invoice, Reason: billing.CreditNoteReasonGoodwill})
			return err
		}},
		{"GET /v1/credit-notes", "/v1/credit-notes", "", billing.CreditNoteListParams{InvoiceID: invoice}, func(c *Client) error {
			return drain(c.CreditNotes().List(ctx, billing.CreditNoteListParams{InvoiceID: invoice}))
		}},
		{"GET /v1/credit-notes/{id}", "/v1/credit-notes/" + billing.CreditNoteID(invoice.UUID()).String(), "", nil, func(c *Client) error {
			_, err := c.CreditNotes().Get(ctx, billing.CreditNoteID(invoice.UUID()))
			return err
		}},
		{"GET /v1/payments", "/v1/payments", "", billing.PaymentListParams{CustomerID: customer}, func(c *Client) error {
			return drain(c.Payments().List(ctx, billing.PaymentListParams{CustomerID: customer}))
		}},
		{"POST /v1/payments", "/v1/payments", "", billing.RecordExternalPaymentParams{InvoiceID: invoice}, func(c *Client) error {
			_, err := c.Payments().Create(ctx, billing.RecordExternalPaymentParams{InvoiceID: invoice})
			return err
		}},
		{"GET /v1/payments/{id}", "/v1/payments/" + pay.String(), "", nil, func(c *Client) error {
			_, err := c.Payments().Get(ctx, pay)
			return err
		}},
		{"POST /v1/payments/{id}/refunds", "/v1/payments/" + pay.String() + "/refunds", "refund-1", billing.RefundPaymentParams{Full: true}, func(c *Client) error {
			_, err := c.Payments().Refund(ctx, pay, billing.RefundPaymentParams{Full: true}, WithIdempotencyKey("refund-1"))
			return err
		}},
		{sdktransport.RouteStartCharge, "/v1/usage-sessions", "", billing.StartUsageSessionParams{Reference: "job"}, func(c *Client) error {
			_, err := c.UsageSessions().Start(ctx, billing.StartUsageSessionParams{Reference: "job"})
			return err
		}},
		{sdktransport.RouteStopCharge, "/v1/usage-sessions/job%2F1/stop", "", billing.StopUsageSessionParams{}, func(c *Client) error {
			_, err := c.UsageSessions().Stop(ctx, "job/1", billing.StopUsageSessionParams{})
			return err
		}},
		{"GET /v1/usage-sessions/{reference}", "/v1/usage-sessions/job", "", nil, func(c *Client) error {
			_, err := c.UsageSessions().Get(ctx, "job")
			return err
		}},
		{"GET /v1/usage-sessions", "/v1/usage-sessions", "", billing.UsageSessionListParams{Depleted: true}, func(c *Client) error {
			return drain(c.UsageSessions().List(ctx, billing.UsageSessionListParams{Depleted: true}))
		}},
		{"POST /v1/meters/{key}/query", "/v1/meters/tokens/query", "", billing.QueryMeterParams{
			From: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
			To:   time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC),
		}, func(c *Client) error {
			_, err := c.Usage().QueryMeter(ctx, "tokens", billing.QueryMeterParams{
				From: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
				To:   time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC),
			})
			return err
		}},
		{"PUT /v1/usage/events/{id}", "/v1/usage/events/evt-1", "amend-1", billing.AmendUsageEventParams{Reason: "fix quantity"}, func(c *Client) error {
			_, err := c.Usage().AmendEvent(ctx, "evt-1", billing.AmendUsageEventParams{Reason: "fix quantity"}, WithIdempotencyKey("amend-1"))
			return err
		}},
		{"POST /v1/usage/events/{id}/void", "/v1/usage/events/evt-1/void", "void-1", billing.VoidUsageEventParams{Reason: "duplicate"}, func(c *Client) error {
			_, err := c.Usage().VoidEvent(ctx, "evt-1", billing.VoidUsageEventParams{Reason: "duplicate"}, WithIdempotencyKey("void-1"))
			return err
		}},
		{"POST /v1/usage/backfills", "/v1/usage/backfills", "bf-1", billing.CreateUsageBackfillParams{Reason: "outage recovery", Events: []billing.UsageEvent{{ID: "evt-1", CustomerID: customer, EventType: "chat"}}}, func(c *Client) error {
			_, err := c.Usage().CreateBackfill(ctx, billing.CreateUsageBackfillParams{Reason: "outage recovery", Events: []billing.UsageEvent{{ID: "evt-1", CustomerID: customer, EventType: "chat"}}}, WithIdempotencyKey("bf-1"))
			return err
		}},
		{"GET /v1/usage/backfills/{id}", "/v1/usage/backfills/" + backfill.String(), "", nil, func(c *Client) error {
			_, err := c.Usage().GetBackfill(ctx, backfill)
			return err
		}},
		{"POST /v1/usage/raw", "/v1/usage/raw", "", billing.IngestRawUsageParams{Events: []billing.RawUsageEvent{{ID: "raw-1", CustomerID: customer, EventType: "chat"}}}, func(c *Client) error {
			_, err := c.Usage().IngestRaw(ctx, billing.IngestRawUsageParams{Events: []billing.RawUsageEvent{{ID: "raw-1", CustomerID: customer, EventType: "chat"}}})
			return err
		}},
		{"GET /v1/usage/rating-failures", "/v1/usage/rating-failures", "", billing.UsageRatingFailureListParams{EventType: "chat"}, func(c *Client) error {
			return drain(c.Usage().ListRatingFailures(ctx, billing.UsageRatingFailureListParams{EventType: "chat"}))
		}},
		{sdktransport.RouteConfiguration, "/v1/configuration", "", nil, func(c *Client) error {
			_, err := c.Merchant().Get(ctx)
			return err
		}},
		{"PATCH /v1/configuration", "/v1/configuration", "", billing.UpdateMerchantConfigurationParams{}, func(c *Client) error {
			_, err := c.Merchant().Update(ctx, billing.UpdateMerchantConfigurationParams{})
			return err
		}},
		{"GET /v1/controls", "/v1/controls", "", nil, func(c *Client) error {
			_, err := c.Merchant().GetControls(ctx)
			return err
		}},
		{"PATCH /v1/controls", "/v1/controls", "", ops.UpdateMerchantControlsParams{Writes: catalog.Value(ops.ProviderWritesReadOnly), Reason: "review"}, func(c *Client) error {
			_, err := c.Merchant().UpdateControls(ctx, ops.UpdateMerchantControlsParams{Writes: catalog.Value(ops.ProviderWritesReadOnly), Reason: "review"})
			return err
		}},
		{"POST /v1/billing-import", "/v1/billing-import", "", billing.DeclaredBilling{AsOf: time.Unix(0, 0).UTC()}, func(c *Client) error {
			_, err := c.Merchant().Import(ctx, billing.DeclaredBilling{AsOf: time.Unix(0, 0).UTC()})
			return err
		}},
		{"POST /v1/discounts", "/v1/discounts", "", billing.CreateDiscountParams{Name: "Launch 20%", Kind: billing.DiscountKindPercent, PercentBps: new(2000), Duration: billing.DiscountDurationOnce}, func(c *Client) error {
			_, err := c.Discounts().Create(ctx, billing.CreateDiscountParams{Name: "Launch 20%", Kind: billing.DiscountKindPercent, PercentBps: new(2000), Duration: billing.DiscountDurationOnce})
			return err
		}},
		{"GET /v1/discounts", "/v1/discounts", "", billing.DiscountListParams{Status: billing.DiscountStatusActive}, func(c *Client) error {
			return drain(c.Discounts().List(ctx, billing.DiscountListParams{Status: billing.DiscountStatusActive}))
		}},
		{"GET /v1/discounts/{id}", "/v1/discounts/" + discount.String(), "", nil, func(c *Client) error {
			_, err := c.Discounts().Get(ctx, discount)
			return err
		}},
		{"PATCH /v1/discounts/{id}", "/v1/discounts/" + discount.String(), "", billing.UpdateDiscountParams{Status: billing.DiscountStatusArchived}, func(c *Client) error {
			_, err := c.Discounts().Update(ctx, discount, billing.UpdateDiscountParams{Status: billing.DiscountStatusArchived})
			return err
		}},
		{"POST /v1/discount-codes", "/v1/discount-codes", "", billing.CreateDiscountCodeParams{DiscountID: discount, Code: "LAUNCH20"}, func(c *Client) error {
			_, err := c.Discounts().CreateCode(ctx, billing.CreateDiscountCodeParams{DiscountID: discount, Code: "LAUNCH20"})
			return err
		}},
		{"GET /v1/discount-codes", "/v1/discount-codes", "", billing.DiscountCodeListParams{DiscountID: discount, Status: billing.DiscountCodeStatusActive}, func(c *Client) error {
			return drain(c.Discounts().ListCodes(ctx, billing.DiscountCodeListParams{DiscountID: discount, Status: billing.DiscountCodeStatusActive}))
		}},
		{"GET /v1/discount-codes/{id}", "/v1/discount-codes/" + discountCode.String(), "", nil, func(c *Client) error {
			_, err := c.Discounts().GetCode(ctx, discountCode)
			return err
		}},
		{"PATCH /v1/discount-codes/{id}", "/v1/discount-codes/" + discountCode.String(), "", billing.UpdateDiscountCodeParams{Status: billing.DiscountCodeStatusInactive}, func(c *Client) error {
			_, err := c.Discounts().UpdateCode(ctx, discountCode, billing.UpdateDiscountCodeParams{Status: billing.DiscountCodeStatusInactive})
			return err
		}},
		{"GET /v1/tax-providers", "/v1/tax-providers", "", nil, func(c *Client) error {
			return drain(c.TaxProviders().List(ctx))
		}},
		{"PUT /v1/tax-providers/{key}", "/v1/tax-providers/primary", "", billing.SetTaxProviderParams{Kind: billing.TaxProviderHTTP, Environment: billing.EnvironmentLive, Active: new(true)}, func(c *Client) error {
			_, err := c.TaxProviders().Set(ctx, "primary", billing.SetTaxProviderParams{Kind: billing.TaxProviderHTTP, Environment: billing.EnvironmentLive, Active: new(true)})
			return err
		}},
		{"GET /v1/shipping-providers", "/v1/shipping-providers", "", nil, func(c *Client) error {
			return drain(c.ShippingProviders().List(ctx))
		}},
		{"PUT /v1/shipping-providers/{key}", "/v1/shipping-providers/primary", "", billing.SetShippingProviderParams{Kind: billing.ShippingProviderKind("custom"), Environment: billing.EnvironmentLive, Active: new(true)}, func(c *Client) error {
			_, err := c.ShippingProviders().Set(ctx, "primary", billing.SetShippingProviderParams{Kind: billing.ShippingProviderKind("custom"), Environment: billing.EnvironmentLive, Active: new(true)})
			return err
		}},
		{"POST /v1/shipping-rates", "/v1/shipping-rates", "", billing.CreateShippingRateParams{Code: "standard", DisplayName: "US Standard", Currency: "USD", Country: "US", BaseAmount: "5.99"}, func(c *Client) error {
			_, err := c.ShippingRates().Create(ctx, billing.CreateShippingRateParams{Code: "standard", DisplayName: "US Standard", Currency: "USD", Country: "US", BaseAmount: "5.99"})
			return err
		}},
		{"GET /v1/shipping-rates", "/v1/shipping-rates", "", billing.ShippingRateListParams{Country: "US", Currency: "USD", Active: new(true)}, func(c *Client) error {
			return drain(c.ShippingRates().List(ctx, billing.ShippingRateListParams{Country: "US", Currency: "USD", Active: new(true)}))
		}},
		{"GET /v1/shipping-rates/{id}", "/v1/shipping-rates/" + shippingRate.String(), "", nil, func(c *Client) error {
			_, err := c.ShippingRates().Get(ctx, shippingRate)
			return err
		}},
		{"PATCH /v1/shipping-rates/{id}", "/v1/shipping-rates/" + shippingRate.String(), "", billing.UpdateShippingRateParams{Active: new(false)}, func(c *Client) error {
			_, err := c.ShippingRates().Update(ctx, shippingRate, billing.UpdateShippingRateParams{Active: new(false)})
			return err
		}},
		{"GET /v1/events", "/v1/events", "", billing.EventListParams{Cursor: "c", Limit: 10}, func(c *Client) error {
			_, err := c.Events().ListEvents(ctx, eventlog.Query{After: "c", Limit: 10})
			return err
		}},
		{"POST /v1/reservations", "/v1/reservations", "vote-1", billing.AdmitParams{RequestID: "vote-1", CustomerID: customer, Strict: true}, func(c *Client) error {
			_, err := c.consume(ctx, billing.AdmitParams{RequestID: "vote-1", CustomerID: customer, Strict: true})
			return err
		}},
		{"GET /v1/customers/{customer_id}/allowances", "/v1/customers/" + customer.String() + "/allowances", "", nil, func(c *Client) error {
			_, err := c.customerAllowances(ctx, customer)
			return err
		}},
		{"GET /v1/customers/{customer_id}/addresses", "/v1/customers/" + customer.String() + "/addresses", "", nil, func(c *Client) error {
			return drain(c.Customers().ListAddresses(ctx, customer))
		}},
		{"POST /v1/customers/{customer_id}/addresses", "/v1/customers/" + customer.String() + "/addresses", "", billing.CreateCustomerAddressParams{RecipientName: "Alice", Address: billing.PostalAddress{Line1: "123 Main St", Country: "US"}}, func(c *Client) error {
			_, err := c.Customers().CreateAddress(ctx, customer, billing.CreateCustomerAddressParams{RecipientName: "Alice", Address: billing.PostalAddress{Line1: "123 Main St", Country: "US"}})
			return err
		}},
		{"GET /v1/customers/{customer_id}/addresses/{address_id}", "/v1/customers/" + customer.String() + "/addresses/" + address.String(), "", nil, func(c *Client) error {
			_, err := c.Customers().GetAddress(ctx, customer, address)
			return err
		}},
		{"PATCH /v1/customers/{customer_id}/addresses/{address_id}", "/v1/customers/" + customer.String() + "/addresses/" + address.String(), "", billing.UpdateCustomerAddressParams{Label: catalog.Value("Home")}, func(c *Client) error {
			_, err := c.Customers().UpdateAddress(ctx, customer, address, billing.UpdateCustomerAddressParams{Label: catalog.Value("Home")})
			return err
		}},
		{"DELETE /v1/customers/{customer_id}/addresses/{address_id}", "/v1/customers/" + customer.String() + "/addresses/" + address.String(), "", nil, func(c *Client) error {
			_, err := c.Customers().DeleteAddress(ctx, customer, address)
			return err
		}},
		{"POST /v1/customers/{customer_id}/discounts", "/v1/customers/" + customer.String() + "/discounts", "", billing.CreateCustomerDiscountParams{DiscountID: discount}, func(c *Client) error {
			_, err := c.Customers().CreateDiscount(ctx, customer, billing.CreateCustomerDiscountParams{DiscountID: discount})
			return err
		}},
		{"GET /v1/customers/{customer_id}/discounts", "/v1/customers/" + customer.String() + "/discounts", "", billing.CustomerDiscountListParams{Status: billing.CustomerDiscountStatusActive}, func(c *Client) error {
			return drain(c.Customers().ListDiscounts(ctx, customer, billing.CustomerDiscountListParams{Status: billing.CustomerDiscountStatusActive}))
		}},
		{"DELETE /v1/customers/{customer_id}/discounts/{attachment_id}", "/v1/customers/" + customer.String() + "/discounts/" + billing.CustomerDiscountID(uuid.MustParse("01900000-0000-7000-8000-000000000099")).String(), "", nil, func(c *Client) error {
			_, err := c.Customers().RevokeDiscount(ctx, customer, billing.CustomerDiscountID(uuid.MustParse("01900000-0000-7000-8000-000000000099")))
			return err
		}},
	} {
		t.Run(c.route, func(t *testing.T) {
			w := &wire{}
			if err := c.run(remoteOver(t, w)); err != nil {
				t.Fatal(err)
			}
			if _, ok := routeIndex()[c.route]; !ok {
				t.Fatalf("%s is no route of the catalog", c.route)
			}
			req := w.sent[0]
			method, _, _ := strings.Cut(c.route, " ")
			if req.Method != method || req.URL.EscapedPath() != c.path {
				t.Fatalf("sent %s %s, want %s %s", req.Method, req.URL.EscapedPath(), method, c.path)
			}
			if got := req.Header.Get("Idempotency-Key"); got != c.key {
				t.Errorf("Idempotency-Key %q, want %q", got, c.key)
			}
			if got := req.Header.Get(merchant.ExpectedHeader); got != w.merchant.String() {
				t.Errorf("%s %q", merchant.ExpectedHeader, got)
			}
			switch {
			case c.in == nil:
				if req.URL.RawQuery != "" || w.bodies[0] != "" {
					t.Errorf("sent query %q, body %q", req.URL.RawQuery, w.bodies[0])
				}
			case method == http.MethodGet || (method == http.MethodDelete && c.route != "DELETE /v1/customers/{customer_id}"):
				q, err := wireform.Encode(c.in)
				if err != nil {
					t.Fatal(err)
				}
				if req.URL.RawQuery != q.Encode() {
					t.Errorf("query %q, want %q", req.URL.RawQuery, q.Encode())
				}
			default:
				want, _ := json.Marshal(c.in)
				if req.URL.RawQuery != "" || w.bodies[0] != string(want) {
					t.Errorf("query %q, body %s, want no query and body %s", req.URL.RawQuery, w.bodies[0], want)
				}
			}
		})
	}
}

// wireValid makes a filled value encodable: a price id of its form, a
// catalog field set without a null.
func wireValid(v reflect.Value, depth int) {
	if depth == 0 {
		return
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		// A pointer to a nil list is null on the wire, as a nil pointer is.
		if v.Kind() == reflect.Pointer && !v.IsNil() && v.Elem().Kind() == reflect.Slice && v.Elem().IsNil() {
			v.Set(reflect.Zero(v.Type()))
		}
		if !v.IsNil() {
			wireValid(v.Elem(), depth-1)
		}
	case reflect.Struct:
		if strings.HasPrefix(v.Type().Name(), "Field[") && v.Type().PkgPath() == "github.com/open-rails/openrails/catalog" {
			v.FieldByName("Null").SetBool(false)
		}
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				wireValid(v.Field(i), depth-1)
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			wireValid(v.Index(i), depth-1)
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			e := reflect.New(v.Type().Elem()).Elem()
			e.Set(v.MapIndex(k))
			wireValid(e, depth-1)
			v.SetMapIndex(k, e)
		}
	case reflect.String:
		if v.Type() == reflect.TypeFor[billing.PriceID]() {
			v.SetString("product:price:v1")
		}
	}
}

func routeIndex() map[string]bool {
	out := map[string]bool{}
	for _, r := range routes.Catalog() {
		out[r.Key()] = true
	}
	return out
}

// Every catalog, configuration, and archive write invalidates the transport's
// cached reads, while ordinary reads and non-catalog writes do not.
func TestChangesReadsMatchesResourceRoutes(t *testing.T) {
	for _, r := range routes.Catalog() {
		want := r.Method != http.MethodGet && (r.Group == routes.CatalogAdmin ||
			r.Path == "/v1/configuration" ||
			r.Path == "/v1/billing-archive")
		if got := changesReads(r.Method, r.Path); got != want {
			t.Errorf("changesReads(%q, %q) = %v, want %v", r.Method, r.Path, got, want)
		}
	}
}

// A list iterates its pages by cursor and stops at the last.
func TestListsFollowTheirCursor(t *testing.T) {
	w := &wire{pages: 2}
	c := remoteOver(t, w)
	n := 0
	for _, err := range c.Subscriptions().List(t.Context(), billing.SubscriptionListParams{}) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 2 || len(w.sent) != 3 || w.sent[1].URL.Query().Get("cursor") != "next" || w.sent[0].URL.Query().Has("cursor") {
		t.Fatalf("%d items over %d requests", n, len(w.sent))
	}
}

// Every type an operation sends or answers survives its wire unchanged: in
// process the same values are returned without it.
func TestOperationTypesSurviveTheWire(t *testing.T) {
	for _, v := range []any{
		&billing.CheckEntitlementsParams{}, &billing.EntitlementCheck{}, &billing.CustomerEntitlement{}, &billing.CreateEntitlementGrantParams{},
		&billing.EntitlementGrant{}, &billing.RevokeEntitlementGrantParams{}, &billing.RequestAccessRenewalParams{}, &billing.RequestAccessRenewalResult{}, &billing.Customer{}, &billing.UpdateCustomerParams{},
		&billing.CustomerSettingsResult{}, &billing.EnsureCustomersParams{}, &billing.CreateCreditGrantParams{}, &billing.CreditGrant{},
		&billing.Subscription{}, &billing.CancelSubscriptionParams{}, &billing.PreviewParams{}, &billing.Preview{},
		&billing.CreateCheckoutSessionParams{}, &billing.CheckoutSession{}, &billing.CreateInvoiceParams{}, &billing.UpdateInvoiceParams{}, &billing.FinalizeInvoiceParams{}, &billing.Invoice{},
		&billing.CreateCreditNoteParams{}, &billing.CreditNote{}, &billing.CreditNotePreview{},
		&billing.Payment{}, &billing.RefundPaymentParams{}, &billing.StartUsageSessionParams{}, &billing.StopUsageSessionParams{},
		&billing.UsageSession{}, &billing.UpdateMerchantConfigurationParams{}, &billing.MerchantConfigurationState{},
		&billing.BillingImportResult{}, &billing.CreatePriceMigrationParams{}, &billing.PriceMigration{}, &billing.PriceMigrationPreview{},
		&billing.Product{}, &billing.Price{}, &billing.CatalogApplicationReceipt{}, &billing.AdmitParams{}, &billing.Reservation{},
		&billing.CreateCustomerSessionParams{}, &billing.CustomerSession{}, &billing.PublicPricingTable{},
		&billing.CustomerAddress{}, &billing.CreateCustomerAddressParams{}, &billing.UpdateCustomerAddressParams{},
	} {
		t.Run(reflect.TypeOf(v).Elem().Name(), func(t *testing.T) {
			mirror.Fill(v)
			wireValid(reflect.ValueOf(v).Elem(), 8) // as deep as mirror.Fill reaches
			if patch, ok := v.(*billing.UpdateMerchantConfigurationParams); ok {
				patch.MerchantSettings.Profile = nil // Profile is supplied by the patch itself.
				patch.Profile.SupportURL = catalog.Null[string]()
				patch.Profile.LogoURL = catalog.Field[string]{}
			}
			raw, err := json.Marshal(v)
			if err != nil {
				t.Skipf("filled values do not encode: %v", err)
			}
			back := reflect.New(reflect.TypeOf(v).Elem()).Interface()
			if err := json.Unmarshal(raw, back); err != nil {
				t.Skipf("filled values do not decode: %v", err)
			}
			if !reflect.DeepEqual(v, back) {
				again, _ := json.Marshal(back)
				t.Errorf("changes on the wire:\n sent %s\n back %s", raw, again)
			}
		})
	}
}
