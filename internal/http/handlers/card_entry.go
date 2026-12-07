package handlers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/open-rails/openrails/billing"

	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/config"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
)

// refuseCardNumber writes the PAN firewall's refusal of a request body with a
// card number in any field but the typed `card`, and reports whether it did.
func refuseCardNumber(r *httprequest.Request, body any) bool {
	field := cardguard.PANField(body)
	if field == "" {
		return false
	}
	r.APIError(api.Coded(billing.CodeInvalidParam, "a card number is accepted only in a card field").WithParam(field))
	return true
}

func handlerConfig(r *httprequest.Request) *billing.Config {
	if r == nil || r.State == nil {
		return nil
	}
	return r.State.EffectiveConfig()
}

// cardTransportAdmitted requires HTTPS for card-sensitive requests unless the
// merchant provably has no live card PSP.
func cardTransportAdmitted(r *httprequest.Request) bool {
	if !r.SecureTransport() && !noLivePSP(r) {
		r.APIError(api.NewAPIError(http.StatusBadRequest, billing.ErrorTypeInvalidRequest, billing.CodeCardRequiresHTTPS, "a card is accepted only over HTTPS"))
		return false
	}
	return true
}

// cardFieldAdmitted applies the request-level rules for the typed `card` field
// on payment-method saves, writing the refusal when one fails: first
// deployment pci_compliance: saq_d (before touching DB, idempotency, or PSPs),
// never beside a token, and never over plain HTTP unless the merchant has no
// live card PSP.
func cardFieldAdmitted(r *httprequest.Request, card *billing.Card, hasToken bool) bool {
	if !config.DirectCardEnabled(handlerConfig(r)) {
		card.Zero()
		r.APIError(api.Coded(billing.CodeDirectCardNotEnabled, payments.ErrDirectCardNotEnabled.Error()))
		return false
	}
	if hasToken {
		card.Zero()
		r.ErrorCode(billing.CodeInvalidParam, payments.ErrCardWithToken.Error())
		return false
	}
	if !cardTransportAdmitted(r) {
		card.Zero()
		return false
	}
	return true
}

// cardPaymentAdmitted applies the request-level rules for PaymentParams.Card
// on checkout and invoice pay routes: first deployment pci_compliance: saq_d,
// then mutual exclusion with every other payment selector, then HTTPS.
func cardPaymentAdmitted(r *httprequest.Request, p billing.PaymentParams) bool {
	if p.Card == nil {
		return true
	}
	if !config.DirectCardEnabled(handlerConfig(r)) {
		p.Card.Zero()
		r.APIError(api.Coded(billing.CodeDirectCardNotEnabled, payments.ErrDirectCardNotEnabled.Error()))
		return false
	}
	conflict := (p.PaymentMethodID != nil && !p.PaymentMethodID.IsZero()) ||
		strings.TrimSpace(p.Token) != "" ||
		strings.TrimSpace(p.TokenSymbol) != "" ||
		strings.TrimSpace(p.ReturnURL) != ""
	if conflict {
		p.Card.Zero()
		r.APIError(api.Coded(billing.CodeInvalidParam, "payment names exactly one of payment_method_id, token, card, token_symbol or return_url").WithParam("payment"))
		return false
	}
	if !cardTransportAdmitted(r) {
		p.Card.Zero()
		return false
	}
	return true
}

// noLivePSP reports whether the request's merchant provably has no live card
// PSP; anything unproven is live.
func noLivePSP(r *httprequest.Request) bool {
	if r.State == nil || r.State.Merchants == nil {
		return false
	}
	ctx := r.Request.Context()
	id, err := merchant.Require(ctx)
	if err != nil {
		return false
	}
	presence, err := r.State.Merchants.ProbeLiveCardPSP(ctx, id)
	return err == nil && presence == merchants.LiveRailAbsent
}

// writeCardEntryError renders the refusals of a card OpenRails received
// itself; false means err is not one.
func writeCardEntryError(r *httprequest.Request, err error) bool {
	switch {
	case errors.Is(err, payments.ErrDirectCardNotEnabled):
		r.APIError(api.Coded(billing.CodeDirectCardNotEnabled, payments.ErrDirectCardNotEnabled.Error()))
	case errors.Is(err, payments.ErrCardWithToken):
		r.ErrorCode(billing.CodeInvalidParam, payments.ErrCardWithToken.Error())
	case errors.Is(err, payments.ErrCardNotSaved):
		r.APIError(api.NewAPIError(http.StatusConflict, billing.ErrorTypeAPI, billing.CodeCardNotSaved, "The card was not saved. Enter it again."))
	default:
		return false
	}
	return true
}
