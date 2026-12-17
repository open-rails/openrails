package service

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/network"
)

// NetworkCheckoutClient captures the HTTP client context attached to a network
// checkout request.
type NetworkCheckoutClient struct {
	ClientIP string
	Country  string
	Language string
}

// PrepareNetworkCheckoutInput is the service input for POST /v1/network/checkout-sessions/{id}/prepare.
type PrepareNetworkCheckoutInput struct {
	SessionID          billing.CheckoutSessionID
	MerchantID         billing.MerchantID
	Profile            network.Profile
	AddressID          network.AddressID
	ShippingAddress    *billing.ShippingAddress
	BillingAddress     *billing.ShippingAddress
	ShippingOptionID   string
	ShippingOptionCode string
	PaymentMethodID    network.PaymentMethodID
	Client             NetworkCheckoutClient
}

// PrepareNetworkCheckoutResult holds the prepared checkout session and network
// buyer state.
type PrepareNetworkCheckoutResult struct {
	CheckoutSession         billing.CheckoutSession
	Profile                 network.Profile
	Link                    *network.CustomerLink
	Addresses               []network.Address
	DefaultAddressID        *network.AddressID
	SelectedAddressID       *network.AddressID
	PaymentMethods          []network.PaymentMethod
	DefaultPaymentMethodID  *network.PaymentMethodID
	SelectedPaymentMethodID *network.PaymentMethodID
}

// PayNetworkCheckoutInput is the service input for POST /v1/network/checkout-sessions/{id}/pay.
type PayNetworkCheckoutInput struct {
	SessionID          billing.CheckoutSessionID
	MerchantID         billing.MerchantID
	Profile            network.Profile
	IdempotencyKey     string
	ExpectedTotal      catalog.Decimal
	ExpectedRevision   *int64
	PaymentMethodID    network.PaymentMethodID
	AddressID          network.AddressID
	ShippingAddress    *billing.ShippingAddress
	BillingAddress     *billing.ShippingAddress
	ShippingOptionID   string
	ShippingOptionCode string
	PSPID              billing.PSPID
	Reusable           bool
	TermsVersion       string
	Client             NetworkCheckoutClient
}

// PayNetworkCheckoutResult holds the completed (or failed-payment) checkout
// session alongside the merchant-scoped link.
type PayNetworkCheckoutResult struct {
	CheckoutSession *billing.CheckoutSession
	Failed          bool
	Link            network.CustomerLink
	PaymentMethodID *network.PaymentMethodID
}

// PrepareNetworkCheckout quotes an open merchant checkout session using the
// buyer's network profile, saved addresses, and saved cards.
func (s *Service) PrepareNetworkCheckout(ctx context.Context, netSvc *network.Service, in PrepareNetworkCheckoutInput) (*PrepareNetworkCheckoutResult, error) {
	addrList, err := netSvc.ListAddresses(ctx, in.Profile.ID)
	if err != nil {
		return nil, err
	}
	pmList, err := netSvc.ListPaymentMethods(ctx, in.Profile.ID)
	if err != nil {
		return nil, err
	}

	var selectedAddrID *network.AddressID
	var shipAddr *billing.ShippingAddress
	switch {
	case in.ShippingAddress != nil:
		shipAddr = in.ShippingAddress
	case !in.AddressID.IsZero():
		a, found := findNetworkAddress(addrList.Items, in.AddressID)
		if !found {
			return nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "network address not found").WithParam("address_id")
		}
		idCopy := a.ID
		selectedAddrID = &idCopy
		shipAddr = networkAddressToShipping(a, in.Profile.FullName, in.Profile.Phone)
	case addrList.DefaultAddressID != nil:
		if a, found := findNetworkAddress(addrList.Items, *addrList.DefaultAddressID); found {
			idCopy := a.ID
			selectedAddrID = &idCopy
			shipAddr = networkAddressToShipping(a, in.Profile.FullName, in.Profile.Phone)
		}
	}

	var selectedPMID *network.PaymentMethodID
	switch {
	case !in.PaymentMethodID.IsZero():
		if _, found := findNetworkPaymentMethod(pmList.Items, in.PaymentMethodID); !found {
			return nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "network payment method not found").WithParam("payment_method_id")
		}
		idCopy := in.PaymentMethodID
		selectedPMID = &idCopy
	case pmList.DefaultPaymentMethodID != nil:
		if _, found := findNetworkPaymentMethod(pmList.Items, *pmList.DefaultPaymentMethodID); found {
			idCopy := *pmList.DefaultPaymentMethodID
			selectedPMID = &idCopy
		}
	}

	var existingLink *network.CustomerLink
	if link, err := netSvc.GetActiveLink(ctx, in.Profile.ID, in.MerchantID); err == nil {
		linkCopy := link
		existingLink = &linkCopy
	} else if !errors.Is(err, network.ErrNotFound) {
		return nil, err
	}

	mctx := merchant.WithID(ctx, in.MerchantID)
	var sessionView *billing.CheckoutSession
	err = s.rt.DB.RunInMerchantConn(mctx, func(mctx context.Context) error {
		session, err := s.rt.Checkouts.Get(mctx, in.SessionID, uuid.Nil)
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
		needsShip, err := s.checkoutSessionHasShippableLines(mctx, in.MerchantID, session)
		if err != nil {
			return err
		}
		shouldUpdate := in.ShippingAddress != nil || in.BillingAddress != nil ||
			strings.TrimSpace(in.ShippingOptionID) != "" || strings.TrimSpace(in.ShippingOptionCode) != "" ||
			(shipAddr != nil && (needsShip || !in.AddressID.IsZero()))
		if shouldUpdate {
			if _, err := s.rt.Checkouts.UpdateSession(mctx, checkout.UpdateSessionInput{
				ID:                 in.SessionID,
				CustomerScope:      scopeCustomer,
				AllowUnbound:       scopeCustomer == uuid.Nil,
				ShippingAddress:    shipAddr,
				BillingAddress:     in.BillingAddress,
				ShippingOptionID:   in.ShippingOptionID,
				ShippingOptionCode: in.ShippingOptionCode,
			}); err != nil {
				return err
			}
		}
		var actor InvoiceActor
		if existingLink != nil {
			actor = networkInvoiceActor(in.Client, in.MerchantID, existingLink.CustomerID, in.Profile)
		} else {
			actor = InvoiceActor{
				ClientIP: in.Client.ClientIP,
				Present:  true,
				Country:  in.Client.Country,
				Language: in.Client.Language,
			}
		}
		view, err := s.GetCheckoutSession(mctx, actor, in.SessionID)
		if err != nil {
			return err
		}
		sessionView = view
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &PrepareNetworkCheckoutResult{
		CheckoutSession:         *sessionView,
		Profile:                 in.Profile,
		Link:                    existingLink,
		Addresses:               addrList.Items,
		DefaultAddressID:        addrList.DefaultAddressID,
		SelectedAddressID:       selectedAddrID,
		PaymentMethods:          pmList.Items,
		DefaultPaymentMethodID:  pmList.DefaultPaymentMethodID,
		SelectedPaymentMethodID: selectedPMID,
	}, nil
}

// PayNetworkCheckout links, binds, authorizes, and settles an open merchant
// checkout session via the buyer's network profile in a single merchant
// connection pass before external vault authorization.
func (s *Service) PayNetworkCheckout(ctx context.Context, netSvc *network.Service, in PayNetworkCheckoutInput) (*PayNetworkCheckoutResult, error) {
	var shipAddr *billing.ShippingAddress
	switch {
	case in.ShippingAddress != nil:
		shipAddr = in.ShippingAddress
	case !in.AddressID.IsZero():
		a, err := netSvc.GetAddress(ctx, in.Profile.ID, in.AddressID)
		if err != nil {
			return nil, err
		}
		shipAddr = networkAddressToShipping(a, in.Profile.FullName, in.Profile.Phone)
	case in.Profile.DefaultAddressID != nil && !in.Profile.DefaultAddressID.IsZero():
		if a, err := netSvc.GetAddress(ctx, in.Profile.ID, *in.Profile.DefaultAddressID); err == nil {
			shipAddr = networkAddressToShipping(a, in.Profile.FullName, in.Profile.Phone)
		}
	}

	mctx := merchant.WithID(ctx, in.MerchantID)
	termsVersion := strings.TrimSpace(in.TermsVersion)
	if termsVersion == "" {
		termsVersion = in.Profile.TermsVersion
	}

	var (
		link         network.CustomerLink
		actor        InvoiceActor
		boundView    *billing.CheckoutSession
		hasRecurring bool
		fromCredit   bool
	)
	// Single RunInMerchantConn for session inspect, link bind, customer
	// admission, shipping/billing freeze, credit requote, and total verification.
	err := s.rt.DB.RunInMerchantConn(mctx, func(mctx context.Context) error {
		preSession, err := s.rt.Checkouts.Get(mctx, in.SessionID, uuid.Nil)
		if err != nil {
			return err
		}
		if preSession.IsDraft() || preSession.Status != string(billing.CheckoutSessionOpen) {
			return checkout.ErrNotPayable
		}
		if in.ExpectedRevision != nil && preSession.Revision != *in.ExpectedRevision {
			view, verr := s.GetCheckoutSession(mctx, InvoiceActor{}, in.SessionID)
			if verr == nil {
				return &checkout.TotalChangedError{
					Session: view,
					Message: "Checkout session revision changed; review the updated totals before paying.",
				}
			}
			return &checkout.TotalChangedError{Message: "Checkout session revision changed."}
		}
		needsShip, err := s.checkoutSessionHasShippableLines(mctx, in.MerchantID, preSession)
		if err != nil {
			return err
		}
		hasRecurring, err = s.checkoutSessionHasRecurringLines(mctx, in.MerchantID, preSession)
		if err != nil {
			return err
		}

		// Ensure merchant-scoped customer link (mints a fresh random CustomerID
		// per (profile_id, merchant_id) — NEVER sharing customer_id across merchants).
		ensured, err := netSvc.EnsureLink(ctx, network.EnsureLinkParams{
			ProfileID:    in.Profile.ID,
			MerchantID:   in.MerchantID,
			Method:       network.LinkMethodCheckout,
			TermsVersion: termsVersion,
		})
		if err != nil {
			return err
		}
		if preSession.CustomerID != nil && *preSession.CustomerID != uuid.Nil && *preSession.CustomerID != ensured.CustomerID.UUID() {
			return checkout.ErrNotFound
		}
		link = ensured
		actor = networkInvoiceActor(in.Client, in.MerchantID, link.CustomerID, in.Profile)

		if err := db.AdmitLinkedCustomer(mctx, s.rt.DB.Gen(mctx), in.MerchantID.UUID(), link.CustomerID.UUID(), in.Profile.Issuer); err != nil {
			return err
		}
		var applyShip *billing.ShippingAddress
		if in.ShippingAddress != nil || !in.AddressID.IsZero() {
			applyShip = shipAddr
		} else if needsShip && shipping.ParseStoredAddress(preSession.ShippingAddress) == nil && shipAddr != nil {
			applyShip = shipAddr
		}

		needBind := preSession.CustomerID == nil || *preSession.CustomerID == uuid.Nil
		needUpdate := needBind || applyShip != nil || in.BillingAddress != nil ||
			strings.TrimSpace(in.ShippingOptionID) != "" || strings.TrimSpace(in.ShippingOptionCode) != ""
		if needUpdate {
			var bindCust, scopeCust uuid.UUID
			if needBind {
				bindCust = link.CustomerID.UUID()
			} else {
				scopeCust = link.CustomerID.UUID()
			}
			if _, err := s.rt.Checkouts.UpdateSession(mctx, checkout.UpdateSessionInput{
				ID:                 in.SessionID,
				CustomerScope:      scopeCust,
				AllowUnbound:       needBind,
				BindCustomerID:     bindCust,
				ShippingAddress:    applyShip,
				BillingAddress:     in.BillingAddress,
				ShippingOptionID:   in.ShippingOptionID,
				ShippingOptionCode: in.ShippingOptionCode,
			}); err != nil {
				return err
			}
		}

		curSession, err := s.rt.Checkouts.Get(mctx, in.SessionID, link.CustomerID.UUID())
		if err != nil {
			return err
		}
		curSession, changed, err := s.rt.Checkouts.RequoteCredit(mctx, curSession)
		if err != nil {
			return err
		}
		expectedMinor, perr := moneyutil.ParseWire(curSession.Reg, models.DerefStr(curSession.Currency), in.ExpectedTotal)
		view, verr := s.GetCheckoutSession(mctx, actor, in.SessionID)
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
		return nil, err
	}

	payParams := billing.PayParams{ExpectedTotal: in.ExpectedTotal}
	reusable := !fromCredit && (in.Reusable || hasRecurring)
	var paymentMethodID *network.PaymentMethodID
	if !fromCredit {
		if netSvc.Vault() == nil {
			return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeNetworkVaultUnavailable, "network card vault provider is not configured")
		}
		selectedPMID := in.PaymentMethodID
		if selectedPMID.IsZero() {
			if in.Profile.DefaultPaymentMethodID == nil || in.Profile.DefaultPaymentMethodID.IsZero() {
				return nil, apperr.Invalidf("payment_method_id is required when profile has no default payment method").WithParam("payment_method_id")
			}
			selectedPMID = *in.Profile.DefaultPaymentMethodID
		}
		pm, err := netSvc.GetPaymentMethod(ctx, in.Profile.ID, selectedPMID)
		if err != nil {
			return nil, err
		}
		if pm.Status != network.PaymentMethodStatusActive || pm.VaultTokenRef == "" {
			return nil, apperr.New(http.StatusConflict, billing.CodeResourceConflict, "selected network payment method is not active").WithParam("payment_method_id")
		}

		var targetPSP *billing.PSPID
		if !in.PSPID.IsZero() {
			idCopy := in.PSPID
			targetPSP = &idCopy
		} else {
			for _, opt := range boundView.PaymentOptions {
				if !opt.PSPID.IsZero() && (opt.Rail == billing.RailNMI || opt.Rail == billing.RailStripe) {
					idCopy := opt.PSPID
					targetPSP = &idCopy
					break
				}
			}
		}

		_, authRes, err := netSvc.AuthorizeCheckout(ctx, in.Profile.ID, selectedPMID, in.MerchantID, link.CustomerID, reusable, "network-checkout:"+in.SessionID.String()+":"+in.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		paymentMethodID = &selectedPMID
		payParams.Reusable = &reusable
		payParams.Payment = billing.PaymentParams{
			PSPID:          targetPSP,
			Token:          authRes.Token,
			BillingDetails: buildNetworkBillingDetails(pm, in.Profile, in.BillingAddress, shipAddr),
		}
	}

	settledView, failed, err := s.PayCheckoutSession(mctx, actor, in.SessionID, payParams, "network:"+in.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if failed {
		return &PayNetworkCheckoutResult{
			CheckoutSession: settledView,
			Failed:          true,
			Link:            link,
			PaymentMethodID: paymentMethodID,
		}, nil
	}

	if reusable && settledView != nil && paymentMethodID != nil {
		s.recordProvisionedCoreMethod(ctx, netSvc, in.Profile.ID, *paymentMethodID, in.MerchantID, link.CustomerID)
	}

	return &PayNetworkCheckoutResult{
		CheckoutSession: settledView,
		Link:            link,
		PaymentMethodID: paymentMethodID,
	}, nil
}

func (s *Service) checkoutSessionHasShippableLines(ctx context.Context, mid billing.MerchantID, session *checkout.Session) (bool, error) {
	if session == nil {
		return false, nil
	}
	if session.CollectShipping {
		return true, nil
	}
	q := s.rt.DB.Gen(ctx)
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

func (s *Service) checkoutSessionHasRecurringLines(ctx context.Context, mid billing.MerchantID, session *checkout.Session) (bool, error) {
	if session == nil {
		return false, nil
	}
	q := s.rt.DB.Gen(ctx)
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

func (s *Service) recordProvisionedCoreMethod(
	ctx context.Context,
	netSvc *network.Service,
	profileID network.ProfileID,
	netPMID network.PaymentMethodID,
	mid billing.MerchantID,
	customerID billing.CustomerID,
) {
	if s.rt == nil || s.rt.DB == nil {
		return
	}
	mctx := merchant.WithID(ctx, mid)
	var latestID billing.PaymentMethodID
	_ = s.rt.DB.RunInMerchantConn(mctx, func(mctx context.Context) error {
		rows, err := s.rt.DB.Gen(mctx).ListPaymentMethodsByCustomer(mctx, gen.ListPaymentMethodsByCustomerParams{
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
	}); err != nil && s.Log != nil {
		s.Log.WarnContext(ctx, "network: record provisioned merchant payment method failed",
			logx.Err(err),
			"profile_id", profileID.String(),
			"merchant_id", mid.String(),
			"payment_method_id", latestID.String(),
		)
	}
}

func networkInvoiceActor(client NetworkCheckoutClient, mid billing.MerchantID, customerID billing.CustomerID, profile network.Profile) InvoiceActor {
	principal := billingauth.Payer{
		MerchantID:      mid,
		SubjectID:       customerID.String(),
		Issuer:          profile.Issuer,
		CredentialClass: billingauth.CredentialClassUserSession,
	}
	return InvoiceActor{
		Customer:  customerID,
		Principal: principal,
		ClientIP:  client.ClientIP,
		Present:   true,
		Country:   client.Country,
		Language:  client.Language,
	}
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
		Line1:         models.DerefStr(a.Address.Line1),
		Line2:         models.DerefStr(a.Address.Line2),
		City:          models.DerefStr(a.Address.City),
		State:         models.DerefStr(a.Address.State),
		PostalCode:    models.DerefStr(a.Address.PostalCode),
		Country:       models.DerefStr(a.Address.Country),
	}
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
