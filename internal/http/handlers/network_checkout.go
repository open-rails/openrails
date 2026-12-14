package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/shipping"
	billingservice "github.com/open-rails/openrails/internal/service"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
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
	CheckoutSession billing.CheckoutSession `json:"checkout_session"`
	Link            NetworkCustomerLink     `json:"link"`
	PaymentMethodID network.PaymentMethodID `json:"payment_method_id"`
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
	if rt == nil || rt.DB == nil {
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

func networkAddressToShipping(a network.Address, fallbackName, fallbackPhone string) *billing.ShippingAddress {
	name := strings.TrimSpace(a.RecipientName)
	if name == "" {
		name = strings.TrimSpace(fallbackName)
	}
	phone := strings.TrimSpace(a.Phone)
	if phone == "" {
		phone = strings.TrimSpace(fallbackPhone)
	}
	return &billing.ShippingAddress{
		RecipientName: name,
		Phone:         phone,
		Line1:         derefPtr(a.Address.Line1),
		Line2:         derefPtr(a.Address.Line2),
		City:          derefPtr(a.Address.City),
		State:         derefPtr(a.Address.State),
		PostalCode:    derefPtr(a.Address.PostalCode),
		Country:       derefPtr(a.Address.Country),
	}
}

func derefPtr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func findNetworkAddress(items []network.Address, id network.AddressID) (network.Address, bool) {
	for _, a := range items {
		if a.ID == id {
			return a, true
		}
	}
	return network.Address{}, false
}

func findNetworkPaymentMethod(items []network.PaymentMethod, id network.PaymentMethodID) (network.PaymentMethod, bool) {
	for _, pm := range items {
		if pm.ID == id && pm.Status == network.PaymentMethodStatusActive {
			return pm, true
		}
	}
	return network.PaymentMethod{}, false
}

func checkoutSessionHasShippableLines(ctx context.Context, rt *app.Runtime, mid billing.MerchantID, session *checkout.Session) (bool, error) {
	if session == nil {
		return false, nil
	}
	if session.CollectShipping {
		return true, nil
	}
	q := rt.DB.Gen(ctx)
	for _, line := range session.Lines {
		prod, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: mid.UUID(), ID: line.ProductID})
		if err != nil {
			return false, err
		}
		if prod.ShippingProfile != nil && strings.TrimSpace(*prod.ShippingProfile) != "" {
			return true, nil
		}
	}
	return false, nil
}

func checkoutSessionHasRecurringLines(ctx context.Context, rt *app.Runtime, mid billing.MerchantID, session *checkout.Session) (bool, error) {
	if session == nil {
		return false, nil
	}
	q := rt.DB.Gen(ctx)
	for _, line := range session.Lines {
		price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: mid.UUID(), ID: line.PriceID})
		if err != nil {
			return false, err
		}
		if (price.BillingIntervalHours != nil && *price.BillingIntervalHours > 0) ||
			(price.BillingIntervalMonths != nil && *price.BillingIntervalMonths > 0) {
			return true, nil
		}
	}
	return false, nil
}

func networkInvoiceActor(r *httprequest.Request, mid billing.MerchantID, customerID billing.CustomerID, profile network.Profile) billingservice.InvoiceActor {
	principal := billingauth.Payer{
		MerchantID:      mid,
		SubjectID:       customerID.String(),
		Issuer:          profile.Issuer,
		CredentialClass: billingauth.CredentialClassUserSession,
	}
	return billingservice.InvoiceActor{
		Customer:  customerID,
		Principal: principal,
		ClientIP:  r.ClientIP(),
		Present:   true,
		Country:   r.ClientCountry(),
		Language:  r.ClientLanguage(),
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
	ctx := r.Request.Context()

	addrList, err := netSvc.ListAddresses(ctx, profile.ID)
	if err != nil {
		writeNetworkError(r, err, "list network addresses failed")
		return
	}
	pmList, err := netSvc.ListPaymentMethods(ctx, profile.ID)
	if err != nil {
		writeNetworkError(r, err, "list network payment methods failed")
		return
	}

	var selectedAddrID *network.AddressID
	var shipAddr *billing.ShippingAddress
	switch {
	case body.ShippingAddress != nil:
		shipAddr = body.ShippingAddress
	case !body.AddressID.IsZero():
		a, found := findNetworkAddress(addrList.Items, body.AddressID)
		if !found {
			r.APIError(api.Coded(billing.CodeResourceNotFound, "network address not found").WithParam("address_id"))
			return
		}
		idCopy := a.ID
		selectedAddrID = &idCopy
		shipAddr = networkAddressToShipping(a, profile.FullName, profile.Phone)
	case addrList.DefaultAddressID != nil:
		if a, found := findNetworkAddress(addrList.Items, *addrList.DefaultAddressID); found {
			idCopy := a.ID
			selectedAddrID = &idCopy
			shipAddr = networkAddressToShipping(a, profile.FullName, profile.Phone)
		}
	}

	var selectedPMID *network.PaymentMethodID
	switch {
	case !body.PaymentMethodID.IsZero():
		if _, found := findNetworkPaymentMethod(pmList.Items, body.PaymentMethodID); !found {
			r.APIError(api.Coded(billing.CodeResourceNotFound, "network payment method not found").WithParam("payment_method_id"))
			return
		}
		idCopy := body.PaymentMethodID
		selectedPMID = &idCopy
	case pmList.DefaultPaymentMethodID != nil:
		if _, found := findNetworkPaymentMethod(pmList.Items, *pmList.DefaultPaymentMethodID); found {
			idCopy := *pmList.DefaultPaymentMethodID
			selectedPMID = &idCopy
		}
	}

	var existingLink *network.CustomerLink
	if link, err := netSvc.GetActiveLink(ctx, profile.ID, mid); err == nil {
		linkCopy := link
		existingLink = &linkCopy
	} else if !errors.Is(err, network.ErrNotFound) {
		writeNetworkError(r, err, "lookup network link failed")
		return
	}

	svc, err := billingservice.New(r.Log, r.State)
	if err != nil {
		r.InternalError("initialize billing service failed", err)
		return
	}

	mctx := merchant.WithID(ctx, mid)
	var sessionView *billing.CheckoutSession
	err = r.State.DB.RunInMerchantConn(mctx, func(mctx context.Context) error {
		session, err := r.State.Checkouts.Get(mctx, sessionID, uuid.Nil)
		if err != nil {
			return err
		}
		if session.IsDraft() || session.Status != string(billing.CheckoutSessionOpen) {
			return checkout.ErrNotPayable
		}
		var scopeCustomer uuid.UUID
		if session.CustomerID != nil && *session.CustomerID != uuid.Nil {
			if existingLink == nil || existingLink.CustomerID.UUID() != *session.CustomerID {
				return checkout.ErrNotFound
			}
			scopeCustomer = *session.CustomerID
		}
		needsShip, err := checkoutSessionHasShippableLines(mctx, r.State, mid, session)
		if err != nil {
			return err
		}
		// Apply shipping address / option quoting onto OpenRails' native checkout session.
		shouldUpdate := body.ShippingAddress != nil || body.BillingAddress != nil ||
			strings.TrimSpace(body.ShippingOptionID) != "" || strings.TrimSpace(body.ShippingOptionCode) != "" ||
			(shipAddr != nil && (needsShip || !body.AddressID.IsZero()))
		if shouldUpdate {
			if _, err := r.State.Checkouts.UpdateSession(mctx, checkout.UpdateSessionInput{
				ID:                 sessionID,
				CustomerScope:      scopeCustomer,
				AllowUnbound:       scopeCustomer == uuid.Nil,
				ShippingAddress:    shipAddr,
				BillingAddress:     body.BillingAddress,
				ShippingOptionID:   body.ShippingOptionID,
				ShippingOptionCode: body.ShippingOptionCode,
			}); err != nil {
				return err
			}
		}
		var actor billingservice.InvoiceActor
		if existingLink != nil {
			actor = networkInvoiceActor(r, mid, existingLink.CustomerID, profile)
		} else {
			actor = billingservice.InvoiceActor{
				ClientIP: r.ClientIP(),
				Present:  true,
				Country:  r.ClientCountry(),
				Language: r.ClientLanguage(),
			}
		}
		view, err := svc.GetCheckoutSession(mctx, actor, sessionID)
		if err != nil {
			return err
		}
		sessionView = view
		return nil
	})
	if err != nil {
		writeRefusal(r, err, "prepare network checkout failed")
		return
	}

	resp := PrepareNetworkCheckoutResponse{
		CheckoutSession:         *sessionView,
		Profile:                 toNetworkProfile(profile),
		Addresses:               toNetworkAddresses(addrList.Items),
		DefaultAddressID:        addrList.DefaultAddressID,
		SelectedAddressID:       selectedAddrID,
		PaymentMethods:          toNetworkPaymentMethods(pmList.Items),
		DefaultPaymentMethodID:  pmList.DefaultPaymentMethodID,
		SelectedPaymentMethodID: selectedPMID,
	}
	if existingLink != nil {
		wireLink := toNetworkLink(*existingLink)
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
	if netSvc.Vault() == nil {
		r.APIError(api.Coded(billing.CodeNetworkVaultUnavailable, "network card vault provider is not configured"))
		return
	}
	mid, ok := resolveSharedCheckoutMerchant(r, sessionID)
	if !ok {
		return
	}
	ctx := r.Request.Context()

	// Resolve selected network payment method.
	selectedPMID := body.PaymentMethodID
	if selectedPMID.IsZero() {
		if profile.DefaultPaymentMethodID == nil || profile.DefaultPaymentMethodID.IsZero() {
			r.APIError(api.Coded(billing.CodeInvalidParam, "payment_method_id is required when profile has no default payment method").WithParam("payment_method_id"))
			return
		}
		selectedPMID = *profile.DefaultPaymentMethodID
	}
	pm, err := netSvc.GetPaymentMethod(ctx, profile.ID, selectedPMID)
	if err != nil {
		writeNetworkError(r, err, "load network payment method failed")
		return
	}
	if pm.Status != network.PaymentMethodStatusActive || pm.VaultTokenRef == "" {
		r.APIError(api.Coded(billing.CodeResourceConflict, "selected network payment method is not active").WithParam("payment_method_id"))
		return
	}

	// Resolve selected network shipping address (if any).
	var shipAddr *billing.ShippingAddress
	switch {
	case body.ShippingAddress != nil:
		shipAddr = body.ShippingAddress
	case !body.AddressID.IsZero():
		a, err := netSvc.GetAddress(ctx, profile.ID, body.AddressID)
		if err != nil {
			writeNetworkError(r, err, "load network address failed")
			return
		}
		shipAddr = networkAddressToShipping(a, profile.FullName, profile.Phone)
	case profile.DefaultAddressID != nil && !profile.DefaultAddressID.IsZero():
		if a, err := netSvc.GetAddress(ctx, profile.ID, *profile.DefaultAddressID); err == nil {
			shipAddr = networkAddressToShipping(a, profile.FullName, profile.Phone)
		}
	}

	svc, err := billingservice.New(r.Log, r.State)
	if err != nil {
		r.InternalError("initialize billing service failed", err)
		return
	}
	mctx := merchant.WithID(ctx, mid)

	// Step 1: Verify checkout session is open and check revision drift before linking/mutating.
	var preSession *checkout.Session
	var needsShip bool
	var hasRecurring bool
	err = r.State.DB.RunInMerchantConn(mctx, func(mctx context.Context) error {
		s, err := r.State.Checkouts.Get(mctx, sessionID, uuid.Nil)
		if err != nil {
			return err
		}
		if s.IsDraft() || s.Status != string(billing.CheckoutSessionOpen) {
			return checkout.ErrNotPayable
		}
		if body.ExpectedRevision != nil && s.Revision != *body.ExpectedRevision {
			view, verr := svc.GetCheckoutSession(mctx, billingservice.InvoiceActor{}, sessionID)
			if verr == nil {
				return &checkout.TotalChangedError{
					Session: view,
					Message: "Checkout session revision changed; review the updated totals before paying.",
				}
			}
			return &checkout.TotalChangedError{Message: "Checkout session revision changed."}
		}
		needsShip, err = checkoutSessionHasShippableLines(mctx, r.State, mid, s)
		if err != nil {
			return err
		}
		hasRecurring, err = checkoutSessionHasRecurringLines(mctx, r.State, mid, s)
		if err != nil {
			return err
		}
		preSession = s
		return nil
	})
	if err != nil {
		writeRefusal(r, err, "inspect checkout session failed")
		return
	}

	// Step 2: Ensure merchant-scoped customer link (mints a fresh random billing.CustomerID
	// per (profile_id, merchant_id) — NEVER sharing customer_id across merchants).
	termsVersion := strings.TrimSpace(body.TermsVersion)
	if termsVersion == "" {
		termsVersion = profile.TermsVersion
	}
	link, err := netSvc.EnsureLink(ctx, network.EnsureLinkParams{
		ProfileID:    profile.ID,
		MerchantID:   mid,
		Method:       network.LinkMethodCheckout,
		TermsVersion: termsVersion,
	})
	if err != nil {
		writeNetworkError(r, err, "ensure network customer link failed")
		return
	}
	if preSession.CustomerID != nil && *preSession.CustomerID != uuid.Nil && *preSession.CustomerID != link.CustomerID.UUID() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "checkout session not found"))
		return
	}

	// Step 3: Admit merchant-scoped customer row and atomically bind customer_id +
	// freeze selected address/shipping/tax onto billing.checkout_sessions.
	actor := networkInvoiceActor(r, mid, link.CustomerID, profile)
	var boundView *billing.CheckoutSession
	var fromCredit bool
	err = r.State.DB.RunInMerchantConn(mctx, func(mctx context.Context) error {
		if err := db.AdmitCustomer(mctx, r.State.DB.Gen(mctx), mid.UUID(), link.CustomerID.UUID(), profile.Issuer, true); err != nil {
			return err
		}
		// Only apply default shipping address if session has no shipping address yet or caller supplied one.
		var applyShip *billing.ShippingAddress
		if body.ShippingAddress != nil || !body.AddressID.IsZero() {
			applyShip = shipAddr
		} else if needsShip && shipping.ParseStoredAddress(preSession.ShippingAddress) == nil && shipAddr != nil {
			applyShip = shipAddr
		}

		needBind := preSession.CustomerID == nil || *preSession.CustomerID == uuid.Nil
		needUpdate := needBind || applyShip != nil || body.BillingAddress != nil ||
			strings.TrimSpace(body.ShippingOptionID) != "" || strings.TrimSpace(body.ShippingOptionCode) != ""
		if needUpdate {
			var bindCust, scopeCust uuid.UUID
			if needBind {
				bindCust = link.CustomerID.UUID()
			} else {
				scopeCust = link.CustomerID.UUID()
			}
			if _, err := r.State.Checkouts.UpdateSession(mctx, checkout.UpdateSessionInput{
				ID:                 sessionID,
				CustomerScope:      scopeCust,
				AllowUnbound:       needBind,
				BindCustomerID:     bindCust,
				ShippingAddress:    applyShip,
				BillingAddress:     body.BillingAddress,
				ShippingOptionID:   body.ShippingOptionID,
				ShippingOptionCode: body.ShippingOptionCode,
			}); err != nil {
				return err
			}
		}

		// Re-check expected_total before minting any vault token.
		curSession, err := r.State.Checkouts.Get(mctx, sessionID, link.CustomerID.UUID())
		if err != nil {
			return err
		}
		curSession, changed, err := r.State.Checkouts.RequoteCredit(mctx, curSession)
		if err != nil {
			return err
		}
		expectedMinor, perr := moneyutil.ParseWire(curSession.Reg, models.DerefStr(curSession.Currency), body.ExpectedTotal)
		view, verr := svc.GetCheckoutSession(mctx, actor, sessionID)
		if verr != nil {
			return verr
		}
		if changed || perr != nil || curSession.Total == nil || curSession.AmountDue() != expectedMinor {
			return &checkout.TotalChangedError{
				Session: view,
				Message: "Checkout total changed; review the updated summary before paying.",
			}
		}
		boundView = view
		fromCredit = !hasRecurring && expectedMinor == 0 && curSession.CreditedAmount > 0
		return nil
	})
	if err != nil {
		writeRefusal(r, err, "bind network checkout failed")
		return
	}

	// Step 4: Determine target card PSP from OpenRails' native checkout payment options.
	var targetPSP *billing.PSPID
	if !body.PSPID.IsZero() {
		idCopy := body.PSPID
		targetPSP = &idCopy
	} else if boundView != nil {
		for _, opt := range boundView.PaymentOptions {
			if !opt.PSPID.IsZero() && (opt.Rail == billing.RailNMI || opt.Rail == billing.RailStripe) {
				idCopy := opt.PSPID
				targetPSP = &idCopy
				break
			}
		}
	}

	// Authorize a card token only when the checkout needs a card.
	payParams := billing.PayParams{ExpectedTotal: body.ExpectedTotal}
	reusable := !fromCredit && (body.Reusable || hasRecurring)
	if !fromCredit {
		_, authRes, err := netSvc.AuthorizeCheckout(ctx, profile.ID, selectedPMID, mid, link.CustomerID, reusable, "network-checkout:"+sessionID.String()+":"+key)
		if err != nil {
			writeNetworkError(r, err, "network vault checkout authorization failed")
			return
		}
		payParams.Reusable = &reusable
		payParams.Payment = billing.PaymentParams{
			PSPID:          targetPSP,
			Token:          authRes.Token,
			BillingDetails: buildNetworkBillingDetails(pm, profile, body.BillingAddress, shipAddr),
		}
	}
	// Settle through OpenRails' native checkout payment engine.
	settledView, failed, err := svc.PayCheckoutSession(mctx, actor, sessionID, payParams, "network:"+key)
	if err != nil {
		writeRefusal(r, err, "network checkout payment failed")
		return
	}
	if failed {
		writeCheckoutPaymentFailure(r, settledView)
		return
	}

	// Step 7: If a merchant-scoped core payment method was provisioned (for recurring/reusable),
	// record it in <schema>_network.provisioned_methods so future card deletion / GDPR purge tracks it.
	if reusable && settledView != nil {
		recordProvisionedCoreMethod(ctx, r, netSvc, profile.ID, selectedPMID, mid, link.CustomerID)
	}

	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, PayNetworkCheckoutResponse{
		CheckoutSession: *settledView,
		Link:            toNetworkLink(link),
		PaymentMethodID: selectedPMID,
	})
}

func buildNetworkBillingDetails(pm network.PaymentMethod, profile network.Profile, billAddr, shipAddr *billing.ShippingAddress) *billing.BillingDetails {
	if pm.BillingDetails != nil {
		cp := *pm.BillingDetails
		return &cp
	}
	out := &billing.BillingDetails{}
	if name := strings.TrimSpace(profile.FullName); name != "" {
		out.Name = &name
	}
	if email := strings.TrimSpace(profile.Email); email != "" {
		out.Email = &email
	}
	src := billAddr
	if src == nil {
		src = shipAddr
	}
	if src != nil {
		addr := &billing.BillingAddress{}
		if s := strings.TrimSpace(src.Line1); s != "" {
			addr.Line1 = &s
		}
		if s := strings.TrimSpace(src.Line2); s != "" {
			addr.Line2 = &s
		}
		if s := strings.TrimSpace(src.City); s != "" {
			addr.City = &s
		}
		if s := strings.TrimSpace(src.State); s != "" {
			addr.State = &s
		}
		if s := strings.TrimSpace(src.PostalCode); s != "" {
			addr.PostalCode = &s
		}
		if s := strings.ToUpper(strings.TrimSpace(src.Country)); s != "" {
			addr.Country = &s
		}
		if addr.Line1 != nil || addr.Country != nil || addr.PostalCode != nil {
			out.Address = addr
		}
		if out.Name == nil && strings.TrimSpace(src.RecipientName) != "" {
			n := strings.TrimSpace(src.RecipientName)
			out.Name = &n
		}
	}
	if out.Name == nil && out.Email == nil && out.Address == nil {
		return nil
	}
	return out
}

func recordProvisionedCoreMethod(
	ctx context.Context,
	r *httprequest.Request,
	netSvc *network.Service,
	profileID network.ProfileID,
	netPMID network.PaymentMethodID,
	mid billing.MerchantID,
	customerID billing.CustomerID,
) {
	if r.State == nil || r.State.DB == nil {
		return
	}
	mctx := merchant.WithID(ctx, mid)
	var latestID billing.PaymentMethodID
	_ = r.State.DB.RunInMerchantConn(mctx, func(mctx context.Context) error {
		rows, err := r.State.DB.Gen(mctx).ListPaymentMethodsByCustomer(mctx, gen.ListPaymentMethodsByCustomerParams{
			MerchantID: mid.UUID(),
			CustomerID: customerID.UUID(),
		})
		if err != nil || len(rows) == 0 {
			return err
		}
		latestID = billing.PaymentMethodID(rows[0].ID)
		return nil
	})
	if latestID.IsZero() {
		return
	}
	if _, err := netSvc.RecordProvisionedMethod(ctx, network.ProvisionedMethod{
		ProfileID:              profileID,
		NetworkPaymentMethodID: netPMID,
		MerchantID:             mid,
		CustomerID:             customerID,
		PaymentMethodID:        latestID,
	}); err != nil {
		r.Log.WarnContext(ctx, "network: record provisioned merchant payment method failed",
			logx.Err(err),
			"profile_id", profileID.String(),
			"merchant_id", mid.String(),
			"payment_method_id", latestID.String(),
		)
	}
}
