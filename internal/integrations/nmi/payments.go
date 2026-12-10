package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

type SaleParams struct {
	// CustomerVaultID charges a stored card; PaymentToken (Collect.js) or Card
	// (direct-card pass-through under saq_d) charges a card just entered instead.
	CustomerVaultID string
	PaymentToken    string
	// Card is an ephemeral server-entered card (never persisted, wiped before
	// RunSale returns); mutually exclusive with CustomerVaultID and PaymentToken.
	Card *cardguard.Card
	// SaveCard, with PaymentToken or Card, stores the card in a new vault in
	// the same sale (customer_vault=add_customer) under these billing details.
	SaveCard *CreateCustomerVaultData
	// BillingID targets one stored card in the vault; empty charges the
	// priority-1 entry. Set it when the vault may hold several.
	BillingID string
	// Amount is rail minor units, rendered in the explicitly supplied currency.
	Amount           moneyutil.Cents
	Currency         string
	OrderDescription string
	OrderID          string
	// StoredCredential carries the CIT/MIT credential-on-file fields, sent on
	// classic Direct Post where NMI documents them. nil sends none.
	StoredCredential *StoredCredential
}

type SaleResponse struct {
	TransactionID string
	ResponseCode  string
	// NetworkTransactionID is the scheme transaction ID (Visa TID, Mastercard
	// Trace ID) when reported by the processor on an approved sale.
	NetworkTransactionID string
	// CustomerVaultID is the vault a SaveCard sale created.
	CustomerVaultID string
	Authcode        string
	ResponseText    string
	// AVSResponse and CVVResponse are the gateway's verification letters.
	AVSResponse, CVVResponse string
}

type RefundParams struct {
	TransactionID string
	// Amount is rail minor units in Currency; 0 requests a full refund.
	Amount   moneyutil.Cents
	Currency string
}

type RefundResponse struct {
	TransactionID string
	ResponseText  string
}

// RunSale charges a vaulted customer through classic Direct Post, the NMI
// lane whose wire contract exposes the credential-on-file fields. It also
// supports billing_id so a shared vault can target one exact card.
func (c *NMIClient) RunSale(ctx context.Context, params SaleParams) (*SaleResponse, error) {
	defer params.Card.Zero()
	if err := c.checkConfiguration(); err != nil {
		return nil, err
	}
	sources := 0
	if strings.TrimSpace(params.CustomerVaultID) != "" {
		sources++
	}
	if strings.TrimSpace(params.PaymentToken) != "" {
		sources++
	}
	if params.Card != nil {
		sources++
	}
	if sources != 1 {
		return nil, errors.New("a sale charges exactly one of customer vault, payment token, or card")
	}
	if params.SaveCard != nil && ((strings.TrimSpace(params.PaymentToken) == "" && params.Card == nil) || strings.TrimSpace(params.BillingID) != "") {
		return nil, errors.New("only a payment token or direct card sale saves its card")
	}
	if params.Amount <= 0 {
		return nil, errors.New("amount must be greater than 0")
	}
	currency := strings.TrimSpace(params.Currency)
	if currency == "" {
		// A money path never defaults the currency.
		return nil, errors.New("currency is required")
	}
	orderDesc := params.OrderDescription
	if orderDesc == "" {
		orderDesc = "One-time purchase"
	}
	// NMI caps orderid at 50 chars (live-verified). Probes search by it, so
	// refuse rather than truncate it into an unfindable reference.
	if len(params.OrderID) > 50 {
		return nil, fmt.Errorf("order id %q exceeds NMI's 50-character limit", params.OrderID)
	}
	if params.StoredCredential != nil {
		if err := params.StoredCredential.Validate(); err != nil {
			return nil, err
		}
	}

	return c.runClassicSale(ctx, params, currency, orderDesc, strings.TrimSpace(params.BillingID))
}

// runClassicSale charges a vault via classic Direct Post (type=sale); an empty
// billingID charges the priority-1 entry.
func (c *NMIClient) runClassicSale(ctx context.Context, params SaleParams, currency, orderDesc, billingID string) (*SaleResponse, error) {
	amount, err := WireAmount(params.Amount, currency)
	if err != nil {
		return nil, err
	}
	values := url.Values{
		"type":              {"sale"},
		"security_key":      {c.SecurityKey},
		"amount":            {amount},
		"currency":          {currency},
		"order_description": {orderDesc},
	}
	if params.PaymentToken != "" {
		values.Set("payment_token", strings.TrimSpace(params.PaymentToken))
	} else if params.Card == nil {
		values.Set("customer_vault_id", params.CustomerVaultID)
	}
	if data := params.SaveCard; data != nil {
		values.Set("customer_vault", "add_customer")
		for key, value := range map[string]string{
			"first_name": data.FirstName, "last_name": data.LastName, "company": data.Company,
			"address1": data.Address1, "address2": data.Address2, "city": data.City, "state": data.State,
			"zip": data.Zip, "country": data.Country, "phone": data.Phone, "email": data.Email,
		} {
			if value = strings.TrimSpace(value); value != "" {
				values.Set(key, value)
			}
		}
	}
	if billingID != "" {
		values.Set("billing_id", billingID)
	}
	if params.OrderID != "" {
		values.Set("orderid", params.OrderID)
	}
	params.StoredCredential.ApplyToForm(values)
	ApplyCustomerAddress(ctx, values, params.StoredCredential)
	SettleOnlyInFull(values)

	if params.Card != nil {
		encoded := values.Encode()
		body := make([]byte, 0, len(encoded)+cardFieldsCap+bookTagCap)
		body = append(body, encoded...)
		defer func() { clear(body[:cap(body)]) }()
		if !cardguard.Unseal(params.Card, func(number, cvc []byte, month, year int) {
			body = append(body, "&ccnumber="...)
			body = append(body, number...)
			body = append(body, "&ccexp="...)
			body = append(body, fmt.Sprintf("%02d%02d", month, year%100)...)
			body = append(body, "&cvv="...)
			body = append(body, cvc...)
		}) {
			return nil, errors.New("card is required")
		}
		raw, err := c.sendDirectBody(ctx, "sale", body)
		if err != nil {
			return nil, err
		}
		resp, err := ParseSaleResponse(raw, params.Amount, currency)
		if err != nil {
			var vaultErr *CustomerVaultError
			if errors.As(err, &vaultErr) {
				vaultErr.RawResponse = ""
				if cardguard.ContainsPAN(vaultErr.ResponseText) {
					vaultErr.ResponseText = "refused"
				}
				if cardguard.ContainsPAN(vaultErr.Detail) {
					vaultErr.Detail = ""
				}
			}
			return nil, err
		}
		if resp != nil && cardguard.ContainsPAN(resp.ResponseText) {
			resp.ResponseText = ""
		}
		return resp, nil
	}

	response, err := c.sendDirectRequest(ctx, values)
	if err != nil {
		return nil, err
	}
	return ParseSaleResponse(response, params.Amount, currency)
}

// Refund reverses a settled transaction via POST /v5/payments/{id}/refund.
// Amount 0 refunds the full settled amount (both classic and v5 semantics).
func (c *NMIClient) Refund(ctx context.Context, params RefundParams) (*RefundResponse, error) {
	if err := c.checkConfiguration(); err != nil {
		return nil, err
	}
	txnID := strings.TrimSpace(params.TransactionID)
	if txnID == "" {
		return nil, errors.New("transaction ID is required")
	}
	if params.Amount < 0 {
		return nil, errors.New("refund amount cannot be negative")
	}
	if strings.TrimSpace(params.Currency) == "" {
		return nil, errors.New("refund currency is required")
	}
	amount, err := WireAmount(params.Amount, params.Currency)
	if err != nil {
		return nil, err
	}

	body := map[string]any{}
	if params.Amount > 0 {
		body["amount"] = json.RawMessage(amount)
	}

	var txn v5Transaction
	if err := c.sendV5Request(ctx, http.MethodPost, "/payments/"+url.PathEscape(txnID)+"/refund", body, &txn); err != nil {
		return nil, err
	}
	if !txn.approved() {
		return nil, newV5TransactionError("refund failed", &txn)
	}

	return &RefundResponse{
		TransactionID: txn.ID,
		ResponseText:  txn.ResponseText,
	}, nil
}

// Void cancels an unsettled transaction via POST /v5/payments/{id}/void.
func (c *NMIClient) Void(ctx context.Context, transactionID string) error {
	if err := c.checkConfiguration(); err != nil {
		return err
	}
	txnID := strings.TrimSpace(transactionID)
	if txnID == "" {
		return errors.New("transaction ID is required")
	}

	var txn v5Transaction
	if err := c.sendV5Request(ctx, http.MethodPost, "/payments/"+url.PathEscape(txnID)+"/void", map[string]any{}, &txn); err != nil {
		return err
	}
	if !txn.approved() {
		return fmt.Errorf("void failed: %s", strings.TrimSpace(txn.ResponseText))
	}
	return nil
}
