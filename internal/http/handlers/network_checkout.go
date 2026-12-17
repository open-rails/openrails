package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/app"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchants"
	billingservice "github.com/open-rails/openrails/internal/service"
	"github.com/open-rails/openrails/network"
)

// PrepareNetworkCheckoutParams prepares an open merchant checkout session for
// 1-click Shop Pay checkout using the caller's network profile.
type PrepareNetworkCheckoutParams struct {
	AddressID          network.AddressID        `json:"address_id,omitzero"`
	ShippingAddress    *billing.ShippingAddress `json:"shipping_address,omitempty"`
	BillingAddress     *billing.ShippingAddress `json:"billing_address,omitempty"`
	ShippingOptionID   string                   `json:"shipping_option_id,omitempty"`
	ShippingOptionCode string                   `json:"shipping_option_code,omitempty"`
	PaymentMethodID    network.PaymentMethodID  `json:"payment_method_id,omitzero"`
	TermsVersion       string                   `json:"terms_version,omitempty"`
}

// PrepareNetworkCheckoutResponse returns the quoted OpenRails checkout session
// alongside the caller's network profile, saved addresses, saved network cards,
// and existing merchant link (if any).
type PrepareNetworkCheckoutResponse struct {
	CheckoutSession         billing.CheckoutSession  `json:"checkout_session"`
	Profile                 NetworkProfile           `json:"profile"`
	Link                    *NetworkCustomerLink     `json:"link,omitempty"`
	Addresses               []NetworkAddress         `json:"addresses"`
	DefaultAddressID        *network.AddressID       `json:"default_address_id,omitempty"`
	SelectedAddressID       *network.AddressID       `json:"selected_address_id,omitempty"`
	PaymentMethods          []NetworkPaymentMethod   `json:"payment_methods"`
	DefaultPaymentMethodID  *network.PaymentMethodID `json:"default_payment_method_id,omitempty"`
	SelectedPaymentMethodID *network.PaymentMethodID `json:"selected_payment_method_id,omitempty"`
}

// PayNetworkCheckoutParams completes an open merchant checkout session in 1 click
// using a saved network payment method and merchant-scoped customer link.
type PayNetworkCheckoutParams struct {
	ExpectedTotal      catalog.Decimal          `json:"expected_total"`
	ExpectedRevision   *int64                   `json:"expected_revision,omitempty"`
	PaymentMethodID    network.PaymentMethodID  `json:"payment_method_id,omitzero"`
	AddressID          network.AddressID        `json:"address_id,omitzero"`
	ShippingAddress    *billing.ShippingAddress `json:"shipping_address,omitempty"`
	BillingAddress     *billing.ShippingAddress `json:"billing_address,omitempty"`
	ShippingOptionID   string                   `json:"shipping_option_id,omitempty"`
	ShippingOptionCode string                   `json:"shipping_option_code,omitempty"`
	PSPID              billing.PSPID            `json:"psp_id,omitzero"`
	Reusable           bool                     `json:"reusable,omitempty"`
	TermsVersion       string                   `json:"terms_version,omitempty"`
}

// PayNetworkCheckoutResponse returns the completed OpenRails checkout session
// (including its immutable invoice_id and frozen shipping/address snapshots)
// alongside the merchant-scoped customer link.
type PayNetworkCheckoutResponse struct {
	CheckoutSession billing.CheckoutSession  `json:"checkout_session"`
	Link            NetworkCustomerLink      `json:"link"`
	PaymentMethodID *network.PaymentMethodID `json:"payment_method_id"`
}

func parseNetworkCheckoutSessionID(r *httprequest.Request) (billing.CheckoutSessionID, bool) {
	id, err := billing.ParseCheckoutSessionID(r.Param("checkout_session_id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "checkout session not found"))
		return billing.CheckoutSessionID{}, false
	}
	return id, true
}

// merchantIsLive reports whether merchantID exists and has status = 'active'.
func merchantIsLive(ctx context.Context, rt *app.Runtime, mid billing.MerchantID) (bool, error) {
	if rt == nil {
		return false, nil
	}
	if rt.Merchants != nil {
		return rt.Merchants.IsMerchantLive(ctx, mid)
	}
	if rt.DB == nil {
		return false, nil
	}
	row, err := rt.DB.GenDirectory().GetMerchantDirectoryByID(ctx, mid.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return row.Status == string(merchants.StatusActive), nil
}

// resolveSharedCheckoutMerchant resolves the merchant owning checkoutSessionID
// and verifies it is active AND opted into customer_account_mode = 'shared'.
func resolveSharedCheckoutMerchant(r *httprequest.Request, sessionID billing.CheckoutSessionID) (billing.MerchantID, bool) {
	ctx := r.Request.Context()
	if r.State == nil || r.State.DB == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "billing database is unavailable")
		return billing.MerchantID{}, false
	}
	ids, err := r.State.DB.GenDirectory().GetCheckoutSessionMerchant(ctx, sessionID.UUID())
	if err != nil {
		r.InternalError("checkout session merchant lookup failed", err)
		return billing.MerchantID{}, false
	}
	if len(ids) != 1 {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "checkout session not found"))
		return billing.MerchantID{}, false
	}
	mid := billing.MerchantID(ids[0])
	modeStr, err := r.State.DB.GenDirectory().GetMerchantCustomerAccountMode(ctx, mid.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "checkout session not found"))
		return billing.MerchantID{}, false
	}
	if err != nil {
		r.InternalError("merchant account mode lookup failed", err)
		return billing.MerchantID{}, false
	}
	effectiveMode := billing.CustomerAccountMode(strings.ToLower(strings.TrimSpace(modeStr)))
	if r.State.Merchants != nil {
		if _, settings, serr := r.State.Merchants.MerchantSettings(ctx, mid); serr == nil {
			if cfgMode := billing.CustomerAccountMode(strings.ToLower(strings.TrimSpace(string(settings.CustomerAccountMode)))); cfgMode != "" {
				effectiveMode = cfgMode
			}
		}
	}
	if effectiveMode != billing.CustomerAccountModeShared {
		r.APIError(api.Coded(billing.CodeNetworkCheckoutNotEnabled, "This merchant uses isolated customer accounts and does not accept network checkout."))
		return billing.MerchantID{}, false
	}
	return mid, true
}

func networkCheckoutClient(r *httprequest.Request) billingservice.NetworkCheckoutClient {
	return billingservice.NetworkCheckoutClient{
		ClientIP: r.ClientIP(),
		Country:  r.ClientCountry(),
		Language: r.ClientLanguage(),
	}
}

// PrepareNetworkCheckout implements POST /v1/network/checkout-sessions/{checkout_session_id}/prepare.
func PrepareNetworkCheckout(r *httprequest.Request) {
	sessionID, ok := parseNetworkCheckoutSessionID(r)
	if !ok {
		return
	}
	var body PrepareNetworkCheckoutParams
	if !r.BindOptionalJSON(&body) {
		return
	}
	if refuseCardNumber(r, body) {
		return
	}
	if body.ShippingAddress != nil && !body.AddressID.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "send address_id or shipping_address, not both").WithParam("address_id"))
		return
	}
	profile, netSvc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	mid, ok := resolveSharedCheckoutMerchant(r, sessionID)
	if !ok {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}

	res, err := svc.PrepareNetworkCheckout(r.Request.Context(), netSvc, billingservice.PrepareNetworkCheckoutInput{
		SessionID:          sessionID,
		MerchantID:         mid,
		Profile:            profile,
		AddressID:          body.AddressID,
		ShippingAddress:    body.ShippingAddress,
		BillingAddress:     body.BillingAddress,
		ShippingOptionID:   body.ShippingOptionID,
		ShippingOptionCode: body.ShippingOptionCode,
		PaymentMethodID:    body.PaymentMethodID,
		Client:             networkCheckoutClient(r),
	})
	if err != nil {
		writeRefusal(r, err, "prepare network checkout failed")
		return
	}

	resp := PrepareNetworkCheckoutResponse{
		CheckoutSession:         res.CheckoutSession,
		Profile:                 toNetworkProfile(res.Profile),
		Addresses:               toNetworkAddresses(res.Addresses),
		DefaultAddressID:        res.DefaultAddressID,
		SelectedAddressID:       res.SelectedAddressID,
		PaymentMethods:          toNetworkPaymentMethods(res.PaymentMethods),
		DefaultPaymentMethodID:  res.DefaultPaymentMethodID,
		SelectedPaymentMethodID: res.SelectedPaymentMethodID,
	}
	if res.Link != nil {
		wireLink := toNetworkLink(*res.Link)
		resp.Link = &wireLink
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, resp)
}

// PayNetworkCheckout implements POST /v1/network/checkout-sessions/{checkout_session_id}/pay.
func PayNetworkCheckout(r *httprequest.Request) {
	sessionID, ok := parseNetworkCheckoutSessionID(r)
	if !ok {
		return
	}
	key, err := billingservice.RequireIdempotencyKey(r.Header("Idempotency-Key"))
	if err != nil {
		writeRefusal(r, err, "idempotency key required")
		return
	}
	var body PayNetworkCheckoutParams
	if !r.BindJSON(&body) {
		return
	}
	if refuseCardNumber(r, body) {
		return
	}
	if strings.TrimSpace(string(body.ExpectedTotal)) == "" {
		r.APIError(api.Coded(billing.CodeInvalidParam, "expected_total is required").WithParam("expected_total"))
		return
	}
	if body.ShippingAddress != nil && !body.AddressID.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "send address_id or shipping_address, not both").WithParam("address_id"))
		return
	}
	profile, netSvc, ok := resolveNetworkProfile(r)
	if !ok {
		return
	}
	mid, ok := resolveSharedCheckoutMerchant(r, sessionID)
	if !ok {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}

	res, err := svc.PayNetworkCheckout(r.Request.Context(), netSvc, billingservice.PayNetworkCheckoutInput{
		SessionID:          sessionID,
		MerchantID:         mid,
		Profile:            profile,
		IdempotencyKey:     key,
		ExpectedTotal:      body.ExpectedTotal,
		ExpectedRevision:   body.ExpectedRevision,
		PaymentMethodID:    body.PaymentMethodID,
		AddressID:          body.AddressID,
		ShippingAddress:    body.ShippingAddress,
		BillingAddress:     body.BillingAddress,
		ShippingOptionID:   body.ShippingOptionID,
		ShippingOptionCode: body.ShippingOptionCode,
		PSPID:              body.PSPID,
		Reusable:           body.Reusable,
		TermsVersion:       body.TermsVersion,
		Client:             networkCheckoutClient(r),
	})
	if err != nil {
		writeRefusal(r, err, "network checkout payment failed")
		return
	}
	if res.Failed {
		writeCheckoutPaymentFailure(r, res.CheckoutSession)
		return
	}

	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, PayNetworkCheckoutResponse{
		CheckoutSession: *res.CheckoutSession,
		Link:            toNetworkLink(res.Link),
		PaymentMethodID: res.PaymentMethodID,
	})
}
