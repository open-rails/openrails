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

	"github.com/open-rails/openrails/internal/booktag"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const (
	rawCardViaPANProxy     = "pan_proxy"
	rawCardViaNetworkToken = "network_token"
)

var _ rails.RawCardCharger = (*Rail)(nil)

// BuildRawCardPaymentIntentForm composes Stripe's POST /v1/payment_intents form
// using opaque card placeholders supplied by a custodian's
// DetokenizingTransport. Pure and wire-pinned by unit tests.
func BuildRawCardPaymentIntentForm(
	ctx context.Context,
	req charge.Request,
	placeholders custodians.CardPlaceholders,
	metadata map[string]string,
) (url.Values, error) {
	if err := moneyutil.RequireFiatCurrency(req.Currency); err != nil {
		return nil, err
	}
	if req.AmountMinor <= 0 || req.AmountMinor > 99999999 {
		return nil, errors.New("stripe: raw-card charge amount must be positive and within Stripe bounds")
	}
	if strings.TrimSpace(placeholders.Number) == "" || strings.TrimSpace(placeholders.ExpMonth) == "" || strings.TrimSpace(placeholders.ExpYear) == "" {
		return nil, errors.New("stripe: raw-card charge requires card number, exp_month, and exp_year placeholders")
	}
	v := url.Values{
		"amount":                               {strconv.FormatInt(int64(req.AmountMinor), 10)},
		"currency":                             {strings.ToLower(strings.TrimSpace(req.Currency))},
		"payment_method_types[]":               {"card"},
		"confirm":                              {"true"},
		"capture_method":                       {"automatic"},
		"confirmation_method":                  {"automatic"},
		"expand[]":                             {"latest_charge"},
		"payment_method_data[type]":            {"card"},
		"payment_method_data[card][number]":    {placeholders.Number},
		"payment_method_data[card][exp_month]": {placeholders.ExpMonth},
		"payment_method_data[card][exp_year]":  {placeholders.ExpYear},
	}
	if cvc := strings.TrimSpace(placeholders.CVC); cvc != "" {
		v.Set("payment_method_data[card][cvc]", cvc)
	}
	if desc := strings.TrimSpace(req.Description); desc != "" {
		v.Set("description", desc)
	}
	for k, val := range StripeFlags(req.Context) {
		v.Set(k, val)
	}
	if req.Context.Initiator == charge.InitiatorMerchant {
		if ntid := req.Context.SentNetworkTransactionID(req.Instrument.NetworkTransactionID); ntid != "" {
			v.Set("payment_method_options[card][mit_exemption][network_transaction_id]", ntid)
		}
	}
	for k, val := range metadata {
		if strings.TrimSpace(k) != "" {
			v.Set("metadata["+k+"]", val)
		}
	}
	if req.OrderRef != "" && v.Get("metadata[order_ref]") == "" {
		v.Set("metadata[order_ref]", req.OrderRef)
	}
	if mid, ok := merchant.FromContext(ctx); ok {
		if id := booktag.For(mid.UUID()).ID(ctx); id != "" && v.Get("metadata["+booktag.StripeKey+"]") == "" {
			v.Set("metadata["+booktag.StripeKey+"]", id)
		}
	}
	return v, nil
}

// ChargeRawCard submits a neutral-vault card to Stripe's POST /v1/payment_intents
// through req.Transport (Basis Theory / platform detokenizing proxy), passing
// Stripe's Idempotency-Key and API version headers through the proxy and
// returning the normalized approval, 3DS requires_action, or decline.
func (r *Rail) ChargeRawCard(ctx context.Context, req rails.RawCardChargeRequest) (rails.RawCardChargeResult, error) {
	if err := moneyutil.RequireFiatCurrency(req.Request.Currency); err != nil {
		return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
	}
	if req.Transport == nil {
		return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, errors.New("stripe raw-card charge requires a detokenizing transport"))
	}
	src := req.Source
	if strings.TrimSpace(src.MethodRef) == "" && strings.TrimSpace(src.TokenIntentID) == "" {
		src.MethodRef = strings.TrimSpace(req.Request.Instrument.MethodRef)
	}
	secret, err := r.rawCardSecret(ctx, req.Target)
	if err != nil {
		return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
	}
	clients := r.stripeClients()
	if err := clients.RequireRawCardArmed(ctx, secret); err != nil {
		return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
	}

	via := strings.TrimSpace(src.ChargeVia)
	if via == "" {
		via = rawCardViaPANProxy
	}
	out, err := r.sendRawCardPaymentIntent(ctx, clients, secret, req, src, true)
	if err != nil && via == rawCardViaNetworkToken && req.Transport.FallbackPAN(err) && strings.TrimSpace(src.MethodRef) != "" {
		logx.Or(r.deps.Log).WarnContext(ctx, "stripe: network-token charge failed pre-forward; falling back to pan_proxy in the same attempt", logx.Err(err), "network_token_id", src.NetworkTokenID)
		fallback := src
		fallback.ChargeVia = rawCardViaPANProxy
		out, err = r.sendRawCardPaymentIntent(ctx, clients, secret, req, fallback, false)
	}
	if err != nil {
		if req.Transport.IsPreForwardError(err) {
			return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
		}
		return rails.RawCardChargeResult{}, err
	}
	return out, nil
}

// VerifyRawCard runs a zero-dollar Stripe SetupIntent with raw card
// placeholders through transport to verify a neutral-vault card without moving
// money.
func (r *Rail) VerifyRawCard(ctx context.Context, target rails.PSPTarget, transport custodians.DetokenizingTransport, src custodians.ProxyChargeSource, orderRef string, recurring bool) (string, error) {
	if transport == nil {
		return "", errors.New("stripe raw-card verification requires a detokenizing transport")
	}
	if recurring {
		if (strings.TrimSpace(src.MethodRef) != "") == (strings.TrimSpace(src.TokenIntentID) != "") {
			return "", errors.New("recurring verification requires either a saved card or a newly collected token intent")
		}
	} else {
		if strings.TrimSpace(src.TokenIntentID) == "" || strings.TrimSpace(src.MethodRef) != "" {
			return "", errors.New("card setup requires a newly collected card")
		}
	}
	secret, err := r.rawCardSecret(ctx, target)
	if err != nil {
		return "", err
	}
	clients := r.stripeClients()
	if err := clients.RequireRawCardArmed(ctx, secret); err != nil {
		return "", err
	}
	placeholders, err := transport.Placeholders(ctx, src, true)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(placeholders.Number) == "" || strings.TrimSpace(placeholders.ExpMonth) == "" || strings.TrimSpace(placeholders.ExpYear) == "" {
		return "", errors.New("stripe: raw-card verification requires card number, exp_month, and exp_year placeholders")
	}
	form := url.Values{
		"payment_method_types[]":               {"card"},
		"confirm":                              {"true"},
		"usage":                                {"off_session"},
		"payment_method_data[type]":            {"card"},
		"payment_method_data[card][number]":    {placeholders.Number},
		"payment_method_data[card][exp_month]": {placeholders.ExpMonth},
		"payment_method_data[card][exp_year]":  {placeholders.ExpYear},
	}
	if cvc := strings.TrimSpace(placeholders.CVC); cvc != "" {
		form.Set("payment_method_data[card][cvc]", cvc)
	}
	if mid, ok := merchant.FromContext(ctx); ok {
		if id := booktag.For(mid.UUID()).ID(ctx); id != "" {
			form.Set("metadata["+booktag.StripeKey+"]", id)
		}
	}
	headers := stripeProxyHeaders(secret, orderRef)
	done, err := clients.PaceForward(ctx, secret)
	if err != nil {
		return "", err
	}
	resp, err := transport.ForwardForm(ctx, custodians.DetokenizedRequest{
		DestinationURL: stripeapi.APIBase + "/v1/setup_intents",
		Headers:        headers,
		Form:           form,
		Source:         src,
	})
	if err != nil {
		done(0)
		return "", err
	}
	done(resp.StatusCode)
	if resp.StatusCode >= 400 {
		var envelope struct {
			Error struct {
				Code        string `json:"code"`
				DeclineCode string `json:"decline_code"`
				Message     string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(resp.Body, &envelope)
		if stripeapi.IsRawCardDataRefusal(resp.StatusCode, envelope.Error.Code, envelope.Error.Message) {
			return "", rails.ErrRawCardDataNotEnabled
		}
		if resp.StatusCode == http.StatusPaymentRequired {
			code := strings.TrimSpace(envelope.Error.DeclineCode)
			if code == "" {
				code = strings.TrimSpace(envelope.Error.Code)
			}
			if code == "" {
				code = "card_declined"
			}
			return "", &rails.CardRefusal{
				Rail:        "stripe",
				StatusCode:  resp.StatusCode,
				Code:        code,
				DeclineCode: strings.TrimSpace(envelope.Error.DeclineCode),
				Message:     strings.TrimSpace(envelope.Error.Message),
				HardDecline: true,
				CardRefused: true,
			}
		}
		return "", fmt.Errorf("stripe raw-card verification failed (HTTP %d)", resp.StatusCode)
	}
	var si struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if json.Unmarshal(resp.Body, &si) != nil || !stripeEngineID(si.ID, "seti_") {
		return "", errors.New("stripe raw-card verification response malformed")
	}
	if si.Status != "succeeded" {
		return "", fmt.Errorf("stripe raw-card verification returned status %q", si.Status)
	}
	return si.ID, nil
}

func (r *Rail) rawCardSecret(ctx context.Context, target rails.PSPTarget) (string, error) {
	if s := strings.TrimSpace(target.Secrets["secret_key"]); s != "" {
		return s, nil
	}
	secret, err := r.pspSecret(ctx, target, "secret_key")
	if err != nil {
		return "", err
	}
	return secret, nil
}

func stripeProxyHeaders(secret, idempotencyKey string) http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+secret)
	h.Set(stripeapi.VersionHeader, stripeapi.APIVersion)
	if key := strings.TrimSpace(idempotencyKey); key != "" {
		h.Set(stripeapi.IdempotencyKeyHeader, key)
	}
	return h
}

func (r *Rail) sendRawCardPaymentIntent(
	ctx context.Context,
	clients *stripeapi.Factory,
	secret string,
	req rails.RawCardChargeRequest,
	src custodians.ProxyChargeSource,
	allowNTPreForward bool,
) (rails.RawCardChargeResult, error) {
	placeholders, err := req.Transport.Placeholders(ctx, src, req.Request.Context.Initiator == charge.InitiatorCustomer)
	if err != nil {
		if allowNTPreForward && req.Transport.FallbackPAN(err) {
			return rails.RawCardChargeResult{}, err
		}
		return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
	}
	form, err := BuildRawCardPaymentIntentForm(ctx, req.Request, placeholders, req.Metadata)
	if err != nil {
		return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
	}
	idempotencyKey := strings.TrimSpace(req.IdempotencyKey)
	if idempotencyKey == "" {
		idempotencyKey = strings.TrimSpace(req.Request.OrderRef)
	}
	headers := stripeProxyHeaders(secret, idempotencyKey)
	done, err := clients.PaceForward(ctx, secret)
	if err != nil {
		if errors.Is(err, stripeapi.ErrProviderReadOnly) || errors.Is(err, providerposture.ErrDisarmed) || errors.Is(err, stripeapi.ErrRateLimited) {
			return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
		}
		return rails.RawCardChargeResult{}, err
	}
	resp, err := req.Transport.ForwardForm(ctx, custodians.DetokenizedRequest{
		DestinationURL: stripeapi.APIBase + "/v1/payment_intents",
		Headers:        headers,
		Form:           form,
		Source:         src,
	})
	if err != nil {
		done(0)
		return rails.RawCardChargeResult{}, err
	}
	done(resp.StatusCode)

	tokenType := placeholders.TokenType
	if tokenType == "" {
		tokenType = charge.TokenTypePANViaProxy
	}
	return parseStripeRawCardResponse(resp.StatusCode, resp.Body, req.Request, tokenType)
}

type stripeRawPaymentIntent struct {
	ID               string          `json:"id"`
	Status           string          `json:"status"`
	ClientSecret     string          `json:"client_secret"`
	LatestCharge     json.RawMessage `json:"latest_charge"`
	LastPaymentError *struct {
		Code               string `json:"code"`
		DeclineCode        string `json:"decline_code"`
		Message            string `json:"message"`
		AdviceCode         string `json:"advice_code"`
		NetworkAdviceCode  string `json:"network_advice_code"`
		NetworkDeclineCode string `json:"network_decline_code"`
	} `json:"last_payment_error"`
}

func extractChargeDetails(raw json.RawMessage) (chargeID, networkTxnID string) {
	chargeID = rawID(raw)
	if len(raw) == 0 {
		return chargeID, ""
	}
	var ch struct {
		ID                   string `json:"id"`
		PaymentMethodDetails *struct {
			Card *struct {
				NetworkTransactionID string `json:"network_transaction_id"`
			} `json:"card"`
		} `json:"payment_method_details"`
	}
	if json.Unmarshal(raw, &ch) == nil {
		if ch.ID != "" {
			chargeID = ch.ID
		}
		if ch.PaymentMethodDetails != nil && ch.PaymentMethodDetails.Card != nil {
			networkTxnID = strings.TrimSpace(ch.PaymentMethodDetails.Card.NetworkTransactionID)
		}
	}
	return chargeID, networkTxnID
}

func parseStripeRawCardResponse(statusCode int, body []byte, req charge.Request, tokenType string) (rails.RawCardChargeResult, error) {
	if statusCode >= 400 {
		var envelope struct {
			Error struct {
				Type               string          `json:"type"`
				Code               string          `json:"code"`
				DeclineCode        string          `json:"decline_code"`
				Message            string          `json:"message"`
				AdviceCode         string          `json:"advice_code"`
				NetworkAdviceCode  string          `json:"network_advice_code"`
				NetworkDeclineCode string          `json:"network_decline_code"`
				PaymentIntent      json.RawMessage `json:"payment_intent"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &envelope)
		if stripeapi.IsRawCardDataRefusal(statusCode, envelope.Error.Code, envelope.Error.Message) {
			return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, rails.ErrRawCardDataNotEnabled)
		}
		if statusCode == http.StatusPaymentRequired {
			var pi stripeRawPaymentIntent
			_ = json.Unmarshal(envelope.Error.PaymentIntent, &pi)
			if pi.Status == "requires_action" || envelope.Error.Code == "authentication_required" || envelope.Error.DeclineCode == "authentication_required" {
				return rails.RawCardChargeResult{
					PaymentIntentID: pi.ID,
					ClientSecret:    pi.ClientSecret,
					RequiresAction:  true,
					Result: charge.Result{
						TransactionID: pi.ID,
						TokenType:     tokenType,
					},
				}, nil
			}
			failureCode := strings.TrimSpace(envelope.Error.DeclineCode)
			if failureCode == "" {
				failureCode = strings.TrimSpace(envelope.Error.Code)
			}
			if reason := radarBlock(pi.LatestCharge); reason != "" {
				failureCode = reason
			}
			if failureCode == "" {
				failureCode = "card_declined"
			}
			msg := strings.TrimSpace(envelope.Error.Message)
			if msg == "" {
				msg = failureCode
			}
			advice := strings.TrimSpace(envelope.Error.AdviceCode)
			netAdvice := strings.TrimSpace(envelope.Error.NetworkAdviceCode)
			netDecline := strings.TrimSpace(envelope.Error.NetworkDeclineCode)
			if pi.LastPaymentError != nil {
				if advice == "" {
					advice = strings.TrimSpace(pi.LastPaymentError.AdviceCode)
				}
				if netAdvice == "" {
					netAdvice = strings.TrimSpace(pi.LastPaymentError.NetworkAdviceCode)
				}
				if netDecline == "" {
					netDecline = strings.TrimSpace(pi.LastPaymentError.NetworkDeclineCode)
				}
			}
			return rails.RawCardChargeResult{
				PaymentIntentID:    pi.ID,
				AdviceCode:         advice,
				NetworkAdviceCode:  netAdvice,
				NetworkDeclineCode: netDecline,
				Result: charge.Result{
					TransactionID:  pi.ID,
					TokenType:      tokenType,
					Declined:       true,
					FailureCode:    &failureCode,
					FailureMessage: &msg,
				},
				Refusal: &rails.CardRefusal{
					Rail:               "stripe",
					StatusCode:         statusCode,
					Code:               failureCode,
					DeclineCode:        strings.TrimSpace(envelope.Error.DeclineCode),
					Message:            msg,
					TransactionID:      pi.ID,
					AdviceCode:         advice,
					NetworkAdviceCode:  netAdvice,
					NetworkDeclineCode: netDecline,
					HardDecline:        true,
					CardRefused:        true,
				},
			}, nil
		}
		if statusCode < 500 && statusCode != http.StatusRequestTimeout && statusCode != http.StatusConflict && statusCode != http.StatusTooManyRequests {
			return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, fmt.Errorf("stripe raw-card request refused (HTTP %d)", statusCode))
		}
		return rails.RawCardChargeResult{}, fmt.Errorf("stripe raw-card submission unresolved (HTTP %d)", statusCode)
	}

	var pi stripeRawPaymentIntent
	if json.Unmarshal(body, &pi) != nil || !stripeEngineID(pi.ID, "pi_") {
		return rails.RawCardChargeResult{}, errors.New("stripe raw-card response malformed")
	}
	chID, ntid := extractChargeDetails(pi.LatestCharge)
	switch pi.Status {
	case "requires_action":
		return rails.RawCardChargeResult{
			PaymentIntentID: pi.ID,
			ClientSecret:    pi.ClientSecret,
			RequiresAction:  true,
			Result: charge.Result{
				TransactionID: pi.ID,
				TokenType:     tokenType,
			},
		}, nil
	case "succeeded":
		txID := chID
		if txID == "" {
			txID = pi.ID
		}
		res := charge.Result{
			TransactionID:        txID,
			TokenType:            tokenType,
			NetworkTransactionID: ntid,
		}
		if req.Context.Storing() {
			res.CapturedRef = pi.ID
		}
		return rails.RawCardChargeResult{
			Result:               res,
			PaymentIntentID:      pi.ID,
			ChargeID:             chID,
			NetworkTransactionID: ntid,
		}, nil
	case "processing":
		return rails.RawCardChargeResult{
			PaymentIntentID: pi.ID,
			Result: charge.Result{
				TransactionID: pi.ID,
				TokenType:     tokenType,
			},
		}, nil
	default:
		return rails.RawCardChargeResult{}, fmt.Errorf("stripe raw-card returned unexpected status %q", pi.Status)
	}
}
