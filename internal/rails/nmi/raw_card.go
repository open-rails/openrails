package nmi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/open-rails/openrails/internal/custodians"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const (
	rawCardViaPANProxy     = "pan_proxy"
	rawCardViaNetworkToken = "network_token"
)

var _ rails.RawCardCharger = (*Rail)(nil)

func (r *Rail) rawCardGateway(ctx context.Context, target rails.PSPTarget) (*nmiint.NMIClient, string, string, error) {
	proxyTarget, err := r.ProxyTarget(ctx, target)
	if err != nil {
		return nil, "", "", err
	}
	posture, ok := proxyTarget.Gateway.(*nmiint.NMIClient)
	if !ok || posture == nil {
		return nil, "", "", errors.New("nmi raw-card charge requires an armed NMI gateway posture")
	}
	secKey := strings.TrimSpace(target.Secrets["security_key"])
	if secKey == "" {
		secKey = proxyTarget.Secret
	}
	if secKey == "" {
		secKey = posture.SecurityKey
	}
	dest := strings.TrimSpace(proxyTarget.Destination)
	if dest == "" {
		dest = posture.DirectPostURL
	}
	if dest == "" {
		dest = nmiint.DefaultDirectPostURL
	}
	return posture, dest, secKey, nil
}

// ChargeRawCard builds an NMI Direct Post sale form with placeholders from
// req.Transport, forwards it through req.Transport, and parses the answer into
// NMI's decline taxonomy.
func (r *Rail) ChargeRawCard(ctx context.Context, req rails.RawCardChargeRequest) (rails.RawCardChargeResult, error) {
	if err := moneyutil.RequireFiatCurrency(req.Request.Currency); err != nil {
		return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
	}
	if req.Transport == nil {
		return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, errors.New("nmi raw-card charge requires a detokenizing transport"))
	}
	src := req.Source
	if strings.TrimSpace(src.MethodRef) == "" && strings.TrimSpace(src.TokenIntentID) == "" {
		src.MethodRef = strings.TrimSpace(req.Request.Instrument.MethodRef)
	}
	if req.Recurring {
		if strings.TrimSpace(src.MethodRef) == "" || strings.TrimSpace(src.TokenIntentID) != "" || req.Request.Context.Agreement != charge.AgreementRecurring {
			return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, errors.New("recurring proxy charge requires a saved card and recurring agreement"))
		}
		if req.Request.Context.Initiator == charge.InitiatorMerchant && req.Request.Context.Cites == nil {
			return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, errors.New("recurring renewal requires its merchant initiated agreement"))
		}
	}
	if req.Sale {
		if (strings.TrimSpace(src.TokenIntentID) == "" && strings.TrimSpace(src.MethodRef) == "") || req.Request.Context.Initiator != charge.InitiatorCustomer {
			return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, errors.New("a proxy sale requires a card in the customer's presence"))
		}
	}
	posture, dest, secKey, err := r.rawCardGateway(ctx, req.Target)
	if err != nil {
		return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
	}

	via := strings.TrimSpace(src.ChargeVia)
	if via == "" {
		via = rawCardViaPANProxy
	}
	res, refusal, err := r.sendRawCardSale(ctx, posture, dest, secKey, req.Transport, req.Request, src, !req.Recurring && !req.Sale)
	if err != nil && via == rawCardViaNetworkToken && !req.Recurring && !req.Sale &&
		!nmiint.IsTransportAmbiguous(err) && req.Transport.FallbackPAN(err) && strings.TrimSpace(src.MethodRef) != "" {
		logx.Or(r.deps.Log).WarnContext(ctx, "nmi: network-token charge failed pre-forward; falling back to pan_proxy in the same attempt", logx.Err(err), "network_token_id", src.NetworkTokenID)
		fallback := src
		fallback.ChargeVia = rawCardViaPANProxy
		res, refusal, err = r.sendRawCardSale(ctx, posture, dest, secKey, req.Transport, req.Request, fallback, true)
	}
	if err != nil {
		if (req.Recurring || req.Sale) && req.Transport.IsPreForwardError(err) {
			return rails.RawCardChargeResult{}, errors.Join(charge.ErrNotDispatched, err)
		}
		return rails.RawCardChargeResult{}, err
	}
	out := rails.RawCardChargeResult{
		Result:               res,
		NetworkTransactionID: res.NetworkTransactionID,
	}
	if refusal != nil {
		out.Refusal = nmiCardRefusal(refusal)
		if !req.Recurring && !req.Sale {
			code := nmiint.FailureCode(refusal)
			message := refusal.Error()
			out.Result = charge.Result{
				TransactionID:  refusal.TransactionID,
				TokenType:      res.TokenType,
				Declined:       true,
				FailureCode:    &code,
				FailureMessage: &message,
			}
		}
	}
	return out, nil
}

// VerifyRawCard runs an NMI Direct Post validate (zero-dollar verification)
// through transport to establish a card-on-file or recurring reference.
func (r *Rail) VerifyRawCard(ctx context.Context, target rails.PSPTarget, transport custodians.DetokenizingTransport, src custodians.ProxyChargeSource, orderRef string, recurring bool) (string, error) {
	if transport == nil {
		return "", errors.New("nmi raw-card verification requires a detokenizing transport")
	}
	var agreement charge.Agreement
	if recurring {
		if (strings.TrimSpace(src.MethodRef) != "") == (strings.TrimSpace(src.TokenIntentID) != "") {
			return "", errors.New("recurring verification requires either a saved platform card or a newly collected token intent")
		}
		agreement = charge.AgreementRecurring
	} else {
		if strings.TrimSpace(src.TokenIntentID) == "" || strings.TrimSpace(src.MethodRef) != "" {
			return "", errors.New("card setup requires a newly collected platform card")
		}
		agreement = charge.AgreementCardOnFile
	}
	posture, dest, secKey, err := r.rawCardGateway(ctx, target)
	if err != nil {
		return "", err
	}
	req := charge.Request{Currency: "USD", OrderRef: orderRef, Context: charge.Customer(agreement, nil)}
	placeholders, err := transport.Placeholders(ctx, src, true)
	if err != nil {
		return "", err
	}
	form, err := BuildRawCardForm(ctx, req, placeholders, secKey, posture, "validate")
	if err != nil {
		return "", err
	}
	if err := posture.RequireArmedFor(ctx, dest, secKey); err != nil {
		return "", err
	}
	done, err := posture.PaceForward(ctx)
	if err != nil {
		return "", err
	}
	resp, err := transport.ForwardForm(ctx, custodians.DetokenizedRequest{
		DestinationURL: dest,
		Form:           form,
		Source:         src,
	})
	if err != nil {
		done(err)
		return "", err
	}
	verified, err := nmiint.ParseSaleResponse(string(resp.Body), req.AmountMinor, req.Currency)
	done(err)
	if err != nil {
		var vaultErr *nmiint.CustomerVaultError
		if errors.As(err, &vaultErr) && !nmiint.RequiresVerification(err) {
			return "", nmiCardRefusal(vaultErr)
		}
		return "", err
	}
	if !recurring && verified.TransactionID == "" {
		return "", errors.New("card verification returned no transaction reference")
	}
	return verified.TransactionID, nil
}

func (r *Rail) sendRawCardSale(
	ctx context.Context,
	posture *nmiint.NMIClient,
	dest, secKey string,
	transport custodians.DetokenizingTransport,
	req charge.Request,
	src custodians.ProxyChargeSource,
	allowNTPreForward bool,
) (charge.Result, *nmiint.CustomerVaultError, error) {
	placeholders, err := transport.Placeholders(ctx, src, req.Context.Initiator == charge.InitiatorCustomer)
	if err != nil {
		if allowNTPreForward && transport.FallbackPAN(err) {
			return charge.Result{}, nil, err
		}
		return charge.Result{}, nil, errors.Join(charge.ErrNotDispatched, err)
	}
	form, err := BuildRawCardForm(ctx, req, placeholders, secKey, posture, "sale")
	if err != nil {
		return charge.Result{}, nil, errors.Join(charge.ErrNotDispatched, err)
	}
	if err := posture.RequireArmedFor(ctx, dest, secKey); err != nil {
		return charge.Result{}, nil, errors.Join(charge.ErrNotDispatched, err)
	}
	done, err := posture.PaceForward(ctx)
	if err != nil {
		return charge.Result{}, nil, errors.Join(charge.ErrNotDispatched, err)
	}
	proxyRes, err := transport.ForwardForm(ctx, custodians.DetokenizedRequest{
		DestinationURL: dest,
		Form:           form,
		Source:         src,
	})
	if err != nil {
		done(err)
		return charge.Result{}, nil, err
	}

	tokenType := placeholders.TokenType
	if tokenType == "" {
		tokenType = charge.TokenTypePANViaProxy
	}
	sale, err := nmiint.ParseSaleResponse(string(proxyRes.Body), req.AmountMinor, req.Currency)
	done(err)
	if errors.Is(err, nmiint.ErrNotDispatched) {
		return charge.Result{}, nil, errors.Join(charge.ErrNotDispatched, err)
	}
	if err != nil {
		var vaultErr *nmiint.CustomerVaultError
		if !nmiint.RequiresVerification(err) && errors.As(err, &vaultErr) && nmiint.IsHardDecline(vaultErr.ResponseCode) {
			return charge.Result{TokenType: tokenType}, vaultErr, nil
		}
		return charge.Result{}, nil, err
	}

	res := charge.Result{
		TransactionID:        strings.TrimSpace(sale.TransactionID),
		TokenType:            tokenType,
		NetworkTransactionID: strings.TrimSpace(sale.NetworkTransactionID),
	}
	if req.Context.Storing() {
		res.CapturedRef = res.TransactionID
	}
	return res, nil, nil
}

// BuildRawCardForm composes the NMI Direct Post form for a raw-card sale or
// validation using opaque card placeholders supplied by a custodian's
// DetokenizingTransport. Pure and wire-pinned by unit tests.
func BuildRawCardForm(ctx context.Context, req charge.Request, placeholders custodians.CardPlaceholders, securityKey string, posture *nmiint.NMIClient, kind string) (url.Values, error) {
	if strings.TrimSpace(securityKey) == "" {
		return nil, errors.New("nmi: gateway security_key is required")
	}
	if kind == "sale" && req.AmountMinor <= 0 || kind == "validate" && req.AmountMinor != 0 {
		return nil, errors.New("nmi: charge amount must be positive")
	}
	currency := strings.TrimSpace(req.Currency)
	if currency == "" {
		return nil, errors.New("nmi: currency is required")
	}
	if len(req.OrderRef) > 50 {
		return nil, fmt.Errorf("nmi: order id %q exceeds NMI's 50-character limit", req.OrderRef)
	}
	if strings.TrimSpace(placeholders.Number) == "" || strings.TrimSpace(placeholders.ExpMMYY) == "" {
		return nil, errors.New("nmi: raw-card charge requires card number and MMYY expiry placeholders")
	}
	sc, err := nmiint.StoredCredentialFor(req.Context)
	if err != nil {
		return nil, err
	}
	amount, err := nmiint.WireAmount(req.AmountMinor, currency)
	if err != nil {
		return nil, err
	}
	values := url.Values{
		"type":         {kind},
		"security_key": {securityKey},
		"amount":       {amount},
		"currency":     {currency},
		"ccnumber":     {placeholders.Number},
		"ccexp":        {placeholders.ExpMMYY},
	}
	if desc := strings.TrimSpace(req.Description); desc != "" {
		values.Set("order_description", desc)
	}
	if req.OrderRef != "" {
		values.Set("orderid", req.OrderRef)
	}
	if cvc := strings.TrimSpace(placeholders.CVC); cvc != "" {
		values.Set("cvv", cvc)
	}
	if cg := strings.TrimSpace(placeholders.Cryptogram); cg != "" {
		values.Set("cavv", cg)
		if eci := strings.TrimSpace(placeholders.ECI); eci != "" {
			values.Set("eci", eci)
		}
	}
	sc.ApplyToForm(values)
	nmiint.ApplyCustomerAddress(ctx, values, sc)
	if kind == "sale" {
		nmiint.SettleOnlyInFull(values)
	}
	if posture != nil {
		posture.TagBook(ctx, values)
	}
	return values, nil
}

func nmiCardRefusal(err *nmiint.CustomerVaultError) *rails.CardRefusal {
	if err == nil {
		return nil
	}
	return &rails.CardRefusal{
		Rail:          "nmi",
		ResponseCode:  err.ResponseCode,
		Code:          err.LocalizationID,
		Message:       err.Error(),
		RawResponse:   err.RawResponse,
		TransactionID: err.TransactionID,
		AVS:           err.AVSResponse,
		CVV:           err.CVVResponse,
		ResponseText:  err.ResponseText,
		HardDecline:   nmiint.IsHardDecline(err.ResponseCode),
		SaleRefusal:   nmiint.IsSaleRefusalCode(err.ResponseCode),
		CardRefused:   true,
	}
}
