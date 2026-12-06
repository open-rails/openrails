package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/modules/payments"
)

// HTTPStripePaymentStateReader reads Stripe state through the read-only Stripe
// transport.
type HTTPStripePaymentStateReader struct {
	SecretKey  string
	HTTPClient *http.Client
	PageLimit  int
}

var _ payments.StripePaymentStateReader = (*HTTPStripePaymentStateReader)(nil)

func NewHTTPStripePaymentStateReader(secretKey string) *HTTPStripePaymentStateReader {
	return &HTTPStripePaymentStateReader{SecretKey: strings.TrimSpace(secretKey)}
}

func (r *HTTPStripePaymentStateReader) PaymentMethod(ctx context.Context, paymentMethodID string) (*payments.StripePaymentMethodState, error) {
	paymentMethodID = strings.TrimSpace(paymentMethodID)
	if paymentMethodID == "" {
		return nil, nil
	}
	body, err := r.get(ctx, "/v1/payment_methods/"+url.PathEscape(paymentMethodID))
	if err != nil {
		if errors.Is(err, payments.ErrStripeObjectNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("retrieve stripe payment method: %w", err)
	}
	state, err := payments.ParseStripePaymentMethodState(body)
	if err != nil {
		return nil, fmt.Errorf("parse stripe payment method: %w", err)
	}
	return state, nil
}

func (r *HTTPStripePaymentStateReader) CustomerPaymentState(ctx context.Context, customerID string) (*payments.StripeCustomerPaymentState, error) {
	customerID = strings.TrimSpace(customerID)
	if customerID == "" {
		return nil, nil
	}

	customerBody, err := r.get(ctx, "/v1/customers/"+url.PathEscape(customerID)+"?expand[]=invoice_settings.default_payment_method")
	if err != nil {
		return nil, fmt.Errorf("retrieve stripe customer: %w", err)
	}
	var customer struct {
		ID              string `json:"id"`
		Deleted         bool   `json:"deleted"`
		InvoiceSettings struct {
			DefaultPaymentMethod json.RawMessage `json:"default_payment_method"`
		} `json:"invoice_settings"`
	}
	if err := json.Unmarshal(customerBody, &customer); err != nil {
		return nil, fmt.Errorf("parse stripe customer: %w", err)
	}
	if customer.Deleted {
		return nil, payments.ErrStripeObjectNotFound
	}
	returnedCustomerID := strings.TrimSpace(customer.ID)
	if returnedCustomerID == "" {
		return nil, errors.New("stripe customer response missing id")
	}
	if returnedCustomerID != customerID {
		return nil, fmt.Errorf("stripe customer response id %q does not match requested customer %q", returnedCustomerID, customerID)
	}

	defaultID := stripeStateObjectID(customer.InvoiceSettings.DefaultPaymentMethod)
	remoteSubscriptions, err := r.listSubscriptions(ctx, customerID)
	if err != nil {
		return nil, err
	}

	methodCache := make(map[string]*payments.StripePaymentMethodState)
	if expanded, ok := parseExpandedPaymentMethod(customer.InvoiceSettings.DefaultPaymentMethod); ok {
		methodCache[expanded.ID] = expanded
	}
	for _, remote := range remoteSubscriptions {
		if remote.DefaultPaymentMethod != nil {
			methodCache[remote.DefaultPaymentMethod.ID] = remote.DefaultPaymentMethod
		}
	}
	loadMethod := func(methodID string) (*payments.StripePaymentMethodState, error) {
		methodID = strings.TrimSpace(methodID)
		if methodID == "" {
			return nil, nil
		}
		if cached, ok := methodCache[methodID]; ok {
			return cached, nil
		}
		method, err := r.PaymentMethod(ctx, methodID)
		if err != nil {
			return nil, err
		}
		methodCache[methodID] = method
		return method, nil
	}

	state := &payments.StripeCustomerPaymentState{CustomerID: returnedCustomerID}
	for _, remote := range remoteSubscriptions {
		methodID := remote.DefaultPaymentMethodID
		if methodID == "" {
			methodID = defaultID
		}
		method, err := loadMethod(methodID)
		if err != nil {
			return nil, fmt.Errorf("load stripe subscription %s payment method: %w", remote.ID, err)
		}
		if method != nil && strings.TrimSpace(method.CustomerID) != customerID {
			method = nil
		}
		state.Subscriptions = append(state.Subscriptions, payments.StripeSubscriptionPaymentState{
			SubscriptionID: remote.ID,
			PaymentMethod:  method,
		})
	}
	return state, nil
}

type stripeSubscriptionPaymentJSON struct {
	ID                      string          `json:"id"`
	DefaultPaymentMethodRaw json.RawMessage `json:"default_payment_method"`
}

type stripeSubscriptionPayment struct {
	ID                     string
	DefaultPaymentMethodID string
	DefaultPaymentMethod   *payments.StripePaymentMethodState
}

func parseExpandedPaymentMethod(raw json.RawMessage) (*payments.StripePaymentMethodState, bool) {
	if !isJSONObject(raw) {
		return nil, false
	}
	state, err := payments.ParseStripePaymentMethodState(raw)
	if err != nil || state == nil || state.ID == "" {
		return nil, false
	}
	return state, true
}

func (r *HTTPStripePaymentStateReader) listSubscriptions(ctx context.Context, customerID string) ([]stripeSubscriptionPayment, error) {
	var (
		out           []stripeSubscriptionPayment
		startingAfter string
	)
	for {
		query := url.Values{}
		query.Set("customer", customerID)
		query.Set("status", "all")
		query.Set("limit", strconv.Itoa(r.pageLimit()))
		query.Add("expand[]", "data.default_payment_method")
		if startingAfter != "" {
			query.Set("starting_after", startingAfter)
		}
		body, err := r.get(ctx, "/v1/subscriptions?"+query.Encode())
		if err != nil {
			return nil, fmt.Errorf("list stripe customer subscriptions: %w", err)
		}
		var page struct {
			HasMore bool                            `json:"has_more"`
			Data    []stripeSubscriptionPaymentJSON `json:"data"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("parse stripe customer subscriptions: %w", err)
		}
		for _, sub := range page.Data {
			id := strings.TrimSpace(sub.ID)
			if id == "" {
				continue
			}
			expanded, _ := parseExpandedPaymentMethod(sub.DefaultPaymentMethodRaw)
			out = append(out, stripeSubscriptionPayment{
				ID:                     id,
				DefaultPaymentMethodID: stripeStateObjectID(sub.DefaultPaymentMethodRaw),
				DefaultPaymentMethod:   expanded,
			})
		}
		if !page.HasMore || len(page.Data) == 0 {
			break
		}
		startingAfter = strings.TrimSpace(page.Data[len(page.Data)-1].ID)
		if startingAfter == "" {
			return nil, errors.New("stripe subscriptions page has_more without a final id")
		}
	}
	return out, nil
}

func stripeStateObjectID(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var id string
	if err := json.Unmarshal(raw, &id); err == nil {
		return strings.TrimSpace(id)
	}
	var object struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &object); err != nil {
		return ""
	}
	return strings.TrimSpace(object.ID)
}

func (r *HTTPStripePaymentStateReader) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stripeapi.APIBase+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(r.SecretKey))
	resp, err := r.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := stripeapi.ReadBody(resp.Body, 0)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, payments.ErrStripeObjectNotFound
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("stripe API error (%d)", resp.StatusCode)
	}
	return body, nil
}

func (r *HTTPStripePaymentStateReader) client() *http.Client {
	if r.HTTPClient != nil {
		return r.HTTPClient
	}
	return stripeapi.ReadOnlyClient(20 * time.Second)
}

func (r *HTTPStripePaymentStateReader) pageLimit() int {
	if r.PageLimit > 0 && r.PageLimit <= 100 {
		return r.PageLimit
	}
	return 100
}
