package hyperswitch

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/internal/cardguard"
)

// StripeConnectorRequest submits a card vaulted in HyperSwitch through
// HyperSwitch's Stripe connector via POST /v2/payments.
type StripeConnectorRequest struct {
	AmountMinor          int64
	Currency             string
	CustomerID           string
	PaymentMethodID      string
	IdempotencyKey       string
	Description          string
	OrderRef             string
	OffSession           bool
	SetupFutureUsage     string
	MITCategory          string
	NetworkTransactionID string
	Metadata             map[string]string
}

// StripeConnectorResponse is the sanitized outcome of a HyperSwitch Stripe
// connector payment.
type StripeConnectorResponse struct {
	PaymentID              string
	ConnectorTransactionID string
	Status                 string
	ClientSecret           string
	NetworkTransactionID   string
	ErrorCode              string
	ErrorMessage           string
	AdviceCode             string
	NetworkAdviceCode      string
	NetworkDeclineCode     string
}

type stripeConnectorRouting struct {
	Type string                     `json:"type"`
	Data stripeConnectorRoutingData `json:"data"`
}

type stripeConnectorRoutingData struct {
	Connector string `json:"connector"`
}

type stripeConnectorPayload struct {
	Amount                   int64                  `json:"amount"`
	Currency                 string                 `json:"currency"`
	CustomerID               string                 `json:"customer_id"`
	PaymentMethodID          string                 `json:"payment_method_id"`
	Confirm                  bool                   `json:"confirm"`
	CaptureMethod            string                 `json:"capture_method"`
	OffSession               bool                   `json:"off_session"`
	SetupFutureUsage         string                 `json:"setup_future_usage,omitempty"`
	MITCategory              string                 `json:"mit_category,omitempty"`
	NetworkTransactionID     string                 `json:"network_transaction_id,omitempty"`
	MerchantOrderReferenceID string                 `json:"merchant_order_reference_id,omitempty"`
	Description              string                 `json:"description,omitempty"`
	Routing                  stripeConnectorRouting `json:"routing"`
	Metadata                 map[string]string      `json:"metadata,omitempty"`
}

type stripeConnectorWireResponse struct {
	ID                     string `json:"id"`
	PaymentID              string `json:"payment_id"`
	ConnectorTransactionID string `json:"connector_transaction_id"`
	Status                 string `json:"status"`
	ClientSecret           string `json:"client_secret"`
	NetworkTransactionID   string `json:"network_transaction_id"`
	ErrorCode              string `json:"error_code"`
	ErrorMessage           string `json:"error_message"`
	AdviceCode             string `json:"advice_code"`
	NetworkAdviceCode      string `json:"network_advice_code"`
	NetworkDeclineCode     string `json:"network_decline_code"`
}

// ChargeStripeConnector executes a payment on a persistent HyperSwitch payment
// method routed explicitly to HyperSwitch's Stripe connector.
func (c *Client) ChargeStripeConnector(ctx context.Context, req StripeConnectorRequest) (StripeConnectorResponse, error) {
	if c == nil || req.AmountMinor <= 0 || strings.TrimSpace(req.Currency) == "" ||
		!safeIdentifier(req.CustomerID) || !safeIdentifier(req.PaymentMethodID) ||
		strings.TrimSpace(req.IdempotencyKey) == "" {
		return StripeConnectorResponse{}, errors.Join(ErrNotDispatched, ErrBinding)
	}
	if c.readOnly {
		return StripeConnectorResponse{}, errors.Join(ErrNotDispatched, ErrReadOnly)
	}
	payload := stripeConnectorPayload{
		Amount:                   req.AmountMinor,
		Currency:                 strings.ToUpper(strings.TrimSpace(req.Currency)),
		CustomerID:               req.CustomerID,
		PaymentMethodID:          req.PaymentMethodID,
		Confirm:                  true,
		CaptureMethod:            "automatic",
		OffSession:               req.OffSession,
		SetupFutureUsage:         strings.TrimSpace(req.SetupFutureUsage),
		MITCategory:              strings.TrimSpace(req.MITCategory),
		NetworkTransactionID:     strings.TrimSpace(req.NetworkTransactionID),
		MerchantOrderReferenceID: strings.TrimSpace(req.OrderRef),
		Description:              strings.TrimSpace(req.Description),
		Routing: stripeConnectorRouting{
			Type: "single",
			Data: stripeConnectorRoutingData{Connector: "stripe"},
		},
		Metadata: req.Metadata,
	}
	headers := map[string]string{
		"Idempotency-Key": strings.TrimSpace(req.IdempotencyKey),
	}
	var wire stripeConnectorWireResponse
	if err := c.callWithHeaders(ctx, http.MethodPost, "/v2/payments", headers, payload, &wire); err != nil {
		return StripeConnectorResponse{}, ErrUnknown
	}
	paymentID := strings.TrimSpace(wire.PaymentID)
	if paymentID == "" {
		paymentID = strings.TrimSpace(wire.ID)
	}
	connectorTxID := strings.TrimSpace(wire.ConnectorTransactionID)
	status := strings.ToLower(strings.TrimSpace(wire.Status))
	ntid := strings.TrimSpace(wire.NetworkTransactionID)
	if paymentID != "" && !safeIdentifier(paymentID) {
		return StripeConnectorResponse{}, ErrUnknown
	}
	if connectorTxID != "" && !safeIdentifier(connectorTxID) {
		return StripeConnectorResponse{}, ErrUnknown
	}
	if ntid != "" && !safeIdentifier(ntid) {
		return StripeConnectorResponse{}, ErrUnknown
	}
	if cardguard.ContainsPAN(wire.ErrorCode) || cardguard.ContainsPAN(wire.ErrorMessage) || cardguard.ContainsPAN(wire.ClientSecret) {
		return StripeConnectorResponse{}, ErrUnknown
	}
	if status == "" {
		return StripeConnectorResponse{}, ErrUnknown
	}
	return StripeConnectorResponse{
		PaymentID:              paymentID,
		ConnectorTransactionID: connectorTxID,
		Status:                 status,
		ClientSecret:           strings.TrimSpace(wire.ClientSecret),
		NetworkTransactionID:   ntid,
		ErrorCode:              strings.TrimSpace(wire.ErrorCode),
		ErrorMessage:           strings.TrimSpace(wire.ErrorMessage),
		AdviceCode:             strings.TrimSpace(wire.AdviceCode),
		NetworkAdviceCode:      strings.TrimSpace(wire.NetworkAdviceCode),
		NetworkDeclineCode:     strings.TrimSpace(wire.NetworkDeclineCode),
	}, nil
}
