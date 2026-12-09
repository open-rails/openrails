package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/abuse"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/paymentpage"
	"github.com/open-rails/openrails/internal/rails"
	billingservice "github.com/open-rails/openrails/internal/service"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const createPaymentMethodTimeout = 28 * time.Second

// ListPaymentMethods (GET /me/payment-methods) is one page of the caller's
// saved cards, newest first.
func ListPaymentMethods(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	listPaymentMethods(r, customer, false)
}

// ListCustomerPaymentMethods (GET /admin/customers/{customer_id}/payment-methods)
// is one page of a customer's saved cards, newest first.
func ListCustomerPaymentMethods(r *httprequest.Request) {
	customer, ok := commerceCustomer(r, customerIDParam(r.Param("customer_id")))
	if !ok {
		return
	}
	var query billing.PaymentMethodListParams
	if !r.BindQuery(&query) {
		return
	}
	if len(query.IDs) == 0 {
		listPaymentMethods(r, customer, true)
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	out, err := svc.CustomerPaymentMethods(r.Request.Context(), customer, query.IDs)
	if err != nil {
		writeRefusal(r, err, "failed to list payment methods")
		return
	}
	r.SuccessJSON(billing.ListPage[billing.PaymentMethod]{Items: out})
}

// listPaymentMethods is one page of the customer's cards; ended (admin view)
// includes erased cards and agreements that can no longer authorize a charge.
func listPaymentMethods(r *httprequest.Request, customer billing.CustomerID, ended bool) {
	page, ok := r.Page()
	if !ok {
		return
	}
	repo := payments.NewPaymentMethodRepo(r.State.DB)
	var (
		methods billing.ListPage[*models.PaymentMethod]
		err     error
	)
	if ended {
		methods, err = repo.ListAllPage(r.Request.Context(), customer.UUID(), page)
	} else {
		methods, err = repo.ListPage(r.Request.Context(), customer.UUID(), page)
	}
	if err != nil {
		writeRefusal(r, err, "failed to list payment methods")
		return
	}
	out, err := paymentMethodsView(r, customer, methods.Items, ended)
	if err != nil {
		r.InternalError("failed to read payment methods", err)
		return
	}
	if _, ok := paymentpage.FromContext(r.Request.Context()); ok {
		out = paymentpage.SavedCards(out)
	}
	r.SuccessJSON(billing.ListPage[billing.PaymentMethod]{Items: out, HasMore: methods.HasMore, Next: methods.Next})
}

// CreatePaymentMethod (POST /me/payment-methods) saves a card with a PSP in
// one call. A Stripe card the bank wants authenticated answers requires_action
// with its next_action. With an Idempotency-Key, a retry answers the first
// saved card on every rail.
func CreatePaymentMethod(r *httprequest.Request) {
	user := r.GetUser()
	if user == nil {
		r.ErrorCode(billing.CodeAuthenticationRequired, "")
		return
	}
	var req billing.CreatePaymentMethodParams
	defer func() { req.Card.Zero() }()
	if !r.BindJSON(&req) {
		return
	}
	if refuseCardNumber(r, req) {
		return
	}
	if req.Card != nil && !cardFieldAdmitted(r, req.Card, strings.TrimSpace(req.Token) != "") {
		return
	}
	if refuseBlockedCardAttempt(r, user.ID, false) {
		return
	}
	key := strings.TrimSpace(r.Header("Idempotency-Key"))
	if key == "" {
		savePaymentMethod(r, user, req)
		return
	}
	if len(key) > 255 || cardguard.ContainsPAN(key) {
		r.APIError(api.Coded(billing.CodeInvalidParam, "Idempotency-Key is 1 to 255 bytes, without card data").WithParam("Idempotency-Key"))
		return
	}
	if r.State.Idempotency == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "card save unavailable")
		return
	}
	savedOnce(r, user, req, key)
}

// createPaymentMethodOperation names card saves in the idempotency store.
const createPaymentMethodOperation = "payment_methods.create"

// savedCardReplay is what a card save's key answers again: the first saved
// card, as it was answered. The digest leaves card data out.
type savedCardReplay struct {
	Digest string          `json:"digest"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

// savedOnce saves the card under its customer's key: a saved card is
// answered again; a refusal, or a card still awaiting the bank, runs again.
func savedOnce(r *httprequest.Request, user *checkout.CustomerIdentity, req billing.CreatePaymentMethodParams, key string) {
	var cardDisplay *models.Card
	if req.Card != nil {
		month, year := req.Card.ExpiryMonthYear()
		cardDisplay = &models.Card{
			Brand:    req.Card.Brand(),
			Last4:    req.Card.LastFour(),
			ExpMonth: month,
			ExpYear:  year,
		}
	}
	terms, err := json.Marshal(struct {
		PSPID          billing.PSPID           `json:"psp_id"`
		Token          string                  `json:"token"`
		Card           *models.Card            `json:"card,omitempty"`
		BillingDetails *billing.BillingDetails `json:"billing_details"`
	}{req.PSPID, strings.TrimSpace(req.Token), cardDisplay, req.BillingDetails})
	if err != nil {
		r.InternalError("encode card save", err)
		return
	}
	sum := sha256.Sum256(terms)
	digest := hex.EncodeToString(sum[:])
	ctx := r.Request.Context()
	claim, rec, err := r.State.Idempotency.Begin(ctx, createPaymentMethodOperation, user.ID+":"+key)
	if err != nil {
		r.InternalError("claim idempotency key", err)
		return
	}
	if claim == nil {
		var first savedCardReplay
		switch {
		case rec == nil || rec.Status != idempotency.StatusSucceeded:
			r.ErrorCode(billing.CodeIdempotencyKeyInUse, "")
		case json.Unmarshal(rec.Result, &first) != nil:
			r.InternalError("read idempotency key", errors.New("unreadable card save replay"))
		case first.Digest != digest:
			r.ErrorCode(billing.CodeIdempotencyKeyReused, "the Idempotency-Key was first sent with another card save")
		default:
			r.SetHeader("Cache-Control", "no-store")
			r.JSON(first.Status, first.Body)
		}
		return
	}
	work, stop := claim.Hold(ctx)
	r.Request = r.Request.WithContext(work)
	recorded := r.Record()
	savePaymentMethod(r, user, req)
	stop()
	r.Request = r.Request.WithContext(ctx)
	status, body := recorded()
	var answered struct {
		Status billing.PaymentMethodStatus `json:"status"`
	}
	if status != http.StatusCreated || json.Unmarshal(body, &answered) != nil || answered.Status == billing.PaymentMethodRequiresAction {
		_ = claim.Fail(ctx, fmt.Errorf("card save answered %d", status))
		return
	}
	stored, err := json.Marshal(savedCardReplay{Digest: digest, Status: status, Body: body})
	if err == nil {
		err = claim.Complete(ctx, stored)
	}
	if err != nil && !errors.Is(err, idempotency.ErrClaimLost) {
		r.Log.ErrorContext(ctx, "card save: idempotency key not settled", logx.Err(err))
	}
}

func savePaymentMethod(r *httprequest.Request, user *checkout.CustomerIdentity, req billing.CreatePaymentMethodParams) {
	if req.PSPID.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "psp_id must name a PSP").WithParam("psp_id"))
		return
	}
	pspID := req.PSPID.UUID()
	if mid, err := merchant.Require(r.Request.Context()); err == nil && merchants.Of(r.State.DB) != nil {
		registry := merchants.Of(r.State.DB)
		psp, found, readErr := registry.PSPScopeByID(r.Request.Context(), mid, pspID)
		if readErr != nil {
			r.ErrorCode(billing.CodeServiceUnavailable, "card custody unavailable")
			return
		}
		// A PSP storing its cards in a neutral vault dispatches by the
		// custodian's CaptureMode (token-intent vs session capture).
		var vault *merchants.CustodianScope
		var vaultDesc custodians.Descriptor
		if found && psp.CustodianID != nil {
			custodian, ok, err := registry.CustodianScopeByID(r.Request.Context(), mid, *psp.CustodianID)
			if err != nil {
				r.ErrorCode(billing.CodeServiceUnavailable, "card custody unavailable")
				return
			}
			if !ok {
				r.ErrorCode(billing.CodeServiceUnavailable, "card custody unavailable")
				return
			}
			vault = &custodian
			vaultDesc, _ = custodians.DescriptorOf(custodian.Kind)
		}
		if vault != nil && req.Card != nil {
			r.APIError(api.Coded(billing.CodeInvalidParam, "direct card pass-through is not supported on a custodial PSP").WithParam("card"))
			return
		}
		if vault != nil && !vault.Archived && vaultDesc.CaptureMode == custodians.CaptureTokenIntent {
			if !found || psp.Archived || !vaultDesc.SupportsRail(models.Rail(psp.Rail)) {
				r.APIError(api.Coded(billing.CodeInvalidParam, "card setup through a token vault requires an available card PSP").WithParam("psp_id"))
				return
			}
			if r.State.Collector == nil {
				r.ErrorCode(billing.CodeServiceUnavailable, "card capture unavailable")
				return
			}
			if !admitBillingDetails(r, &req) {
				return
			}
			ctx, cancel := r.Budget(createPaymentMethodTimeout)
			defer cancel()
			saved, err := r.State.Collector.SaveTokenVaultCard(db.WithCustodianID(ctx, vault.ID), req, user)
			writeSavedCard(r, user, http.StatusCreated, saved, err)
			return
		}
		if vault != nil && vaultDesc.CaptureMode == custodians.CaptureSession {
			if !found || psp.Archived {
				r.APIError(api.Coded(billing.CodeInvalidParam, "card setup through a vault requires an available PSP").WithParam("psp_id"))
				return
			}
			if r.State.Collector == nil {
				r.ErrorCode(billing.CodeServiceUnavailable, "card capture unavailable")
				return
			}
			ctx, cancel := r.Budget(createPaymentMethodTimeout)
			defer cancel()
			saved, err := r.State.Collector.SaveCustodianCard(ctx, req, r.Header("Idempotency-Key"), user, billingDetailsInput(req.BillingDetails).stored())
			writeSavedCard(r, user, http.StatusCreated, saved, err)
			return
		}
	}
	if req.Card != nil {
		if !cardFieldAdmitted(r, req.Card, strings.TrimSpace(req.Token) != "") {
			return
		}
	} else if strings.TrimSpace(req.Token) == "" {
		r.APIError(api.Coded(billing.CodeInvalidParam, "token or card is required").WithParam("token"))
		return
	}
	if mid, err := merchant.Require(r.Request.Context()); err == nil && pspRail(r, mid.UUID(), pspID) == string(models.RailStripe) {
		if req.Card != nil {
			r.APIError(api.Coded(billing.CodeInvalidParam, "a Stripe card is entered in Stripe's fields").WithParam("card"))
			return
		}
		saveStripeCard(r, user, pspID, req.Token)
		return
	}
	if !admitBillingDetails(r, &req) {
		return
	}

	// The NMI transport has a 25-second ceiling. Leave enough time for the
	// local write while still completing before the browser's 30-second cap.
	ctx, cancel := r.Budget(createPaymentMethodTimeout)
	defer cancel()

	details := billingDetailsInput(req.BillingDetails)
	if details.Email == "" && user.Email != nil {
		details.Email = strings.TrimSpace(*user.Email)
	}
	create := &payments.CreatePaymentMethodRequest{
		PaymentToken:   strings.TrimSpace(req.Token),
		Card:           (*cardguard.Card)(req.Card),
		PSPID:          pspID,
		NameOnCard:     details.Name,
		Address1:       details.Line1,
		Address2:       details.Line2,
		City:           details.City,
		State:          details.State,
		Zip:            details.PostalCode,
		Country:        details.Country,
		Phone:          details.Phone,
		Email:          details.Email,
		BillingDetails: details.stored(),
	}
	if ledger, merchantID, ok := cardAttemptLedger(r); ok {
		create.ClientNetwork = ledger.Network(ctx, merchantID, r.ClientIP())
	}

	pm, err := r.State.RailPaymentMethodService.CreatePaymentMethod(ctx, user.ID, create)
	if err != nil {
		r.Log.ErrorContext(ctx, "Failed to create payment method", logx.Err(err), "request_id", r.RequestID(), "user_id", user.ID)
		switch {
		case errors.Is(err, payments.ErrPSPRequired), errors.Is(err, payments.ErrPSPUnavailable),
			errors.Is(err, payments.ErrPaymentMethodsUnsupportedOnRail):
			r.APIError(api.Coded(billing.CodeInvalidParam, err.Error()).WithParam("psp_id"))
			return
		case errors.Is(err, merchants.ErrConfigUnavailable):
			r.ErrorCode(billing.CodeServiceUnavailable, "payment rail credentials are temporarily unavailable")
			return
		case errors.Is(err, payments.ErrPaymentDuplicateRefused):
			r.ErrorCode(billing.CodePaymentDuplicateRefused, err.Error())
			return
		case writeCardEntryError(r, err):
			return
		default:
			var appErr *apperr.Error
			if errors.As(err, &appErr) {
				if out := Refusal(err); out != nil {
					r.APIError(out)
					return
				}
			}
		}
		if ambiguous := createPaymentMethodProviderError(err); ambiguous != nil {
			r.APIError(ambiguous)
			return
		}
		// Only a card the provider refused counts toward card-testing blocks.
		if payments.CardRefused(err) {
			recordCardFailure(r, abuse.CustomerSubject(user.ID), abuse.AddressSubject(r.ClientIP()), abuse.MerchantSubject)
		}
		var pmErr *payments.PaymentMethodError
		if errors.As(err, &pmErr) {
			writePaymentMethodError(r, pmErr)
			return
		}
		r.ErrorCode(billing.CodePaymentProviderRejected, "failed to create payment method")
		return
	}
	customer, _ := billing.ParseCustomerID(user.ID)
	writePaymentMethod(r, http.StatusCreated, customer, pm)
}

// pspRail is the rail of one of the merchant's PSPs, "" when unknown.
func pspRail(r *httprequest.Request, merchantID, pspID uuid.UUID) string {
	psp, err := r.State.DB.Gen(r.Request.Context()).GetPSP(r.Request.Context(), gen.GetPSPParams{MerchantID: merchantID, ID: pspID})
	if err != nil {
		return ""
	}
	return psp.Rail
}

// saveStripeCard saves a card the page's Stripe fields tokenized.
func saveStripeCard(r *httprequest.Request, user *checkout.CustomerIdentity, psp uuid.UUID, token string) {
	if r.State.Rails == nil || r.State.Collector == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "Stripe card save unavailable")
		return
	}
	ctx, cancel := r.Budget(createPaymentMethodTimeout)
	defer cancel()
	saved, err := r.State.Collector.SaveStripeCard(ctx, psp, token, user, r.State.Rails)
	writeSavedCard(r, user, http.StatusCreated, saved, err)
}

// ConfirmPaymentMethod (POST /me/payment-methods/{id}/confirm) finishes a
// card save the bank asked the customer to authenticate.
func ConfirmPaymentMethod(r *httprequest.Request) {
	user := r.GetUser()
	if user == nil {
		r.ErrorCode(billing.CodeAuthenticationRequired, "")
		return
	}
	id, err := billing.ParsePaymentMethodID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.ErrorCode(billing.CodeResourceNotFound, "Payment method not found")
		return
	}
	method, err := payments.NewPaymentMethodRepo(r.State.DB).GetByID(r.Request.Context(), id.UUID())
	if err != nil || method.CustomerID.String() != user.ID {
		r.ErrorCode(billing.CodeResourceNotFound, "Payment method not found")
		return
	}
	var req billing.ConfirmPaymentMethodParams
	if r.Request.ContentLength != 0 && !r.BindJSON(&req) || refuseCardNumber(r, req) {
		return
	}
	if desc, ok := custodians.DescriptorOf(method.Custodian); ok && desc.CaptureMode == custodians.CaptureSession {
		if r.State.Collector == nil {
			r.ErrorCode(billing.CodeServiceUnavailable, "card capture unavailable")
			return
		}
		ctx, cancel := r.Budget(createPaymentMethodTimeout)
		defer cancel()
		saved, err := r.State.Collector.ConfirmCustodianCard(ctx, id.UUID(), user, req.Capture)
		writeSavedCard(r, user, http.StatusOK, saved, err)
		return
	}
	if req.Capture != nil {
		r.ErrorCode(billing.CodeInvalidParam, "capture belongs to a custodian payment method")
		return
	}
	if r.State.Rails == nil || r.State.Collector == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "Stripe card save unavailable")
		return
	}
	saved, err := r.State.Collector.ConfirmStripeCard(r.Request.Context(), id.UUID(), user, r.State.Rails)
	writeSavedCard(r, user, http.StatusOK, saved, err)
}

func writeSavedCard(r *httprequest.Request, user *checkout.CustomerIdentity, status int, saved checkout.SavedCard, err error) {
	var refused *payments.PaymentMethodError
	switch {
	case errors.As(err, &refused):
		recordCardFailure(r, abuse.CustomerSubject(user.ID), abuse.AddressSubject(r.ClientIP()), abuse.MerchantSubject)
		writePaymentMethodError(r, refused)
		return
	case errors.Is(err, payments.ErrPaymentMethodNotFound):
		r.ErrorCode(billing.CodeResourceNotFound, "Payment method not found")
		return
	case errors.Is(err, checkout.ErrPaymentMethodStale):
		writePaymentMethodStale(r)
		return
	case errors.Is(err, checkout.ErrCollectionValidation):
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid card save request").WithParam("psp_id"))
		return
	case errors.Is(err, checkout.ErrCardCaptureUnavailable):
		r.ErrorCode(billing.CodeServiceUnavailable, "card capture unavailable")
		return
	case errors.Is(err, checkout.ErrCollectionConflict):
		r.ErrorCode(billing.CodeResourceConflict, "card save conflicts with its accepted request")
		return
	case errors.Is(err, checkout.ErrCollectionExpired):
		r.ErrorCode(billing.CodePaymentMethodStale, "card save expired")
		return
	case err != nil:
		writeRefusal(r, err, "failed to save the card")
		return
	}
	customer, _ := billing.ParseCustomerID(user.ID)
	out, err := paymentMethodsView(r, customer, []*models.PaymentMethod{saved.Method}, false)
	if err != nil {
		r.InternalError("failed to read payment method", err)
		return
	}
	out[0].NextAction = saved.NextAction
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(status, out[0])
}

// createPaymentMethodProviderError is the refusal of a card save the provider
// may or may not have made; nil for any other error. The provider's own text
// is never echoed.
func createPaymentMethodProviderError(err error) *api.APIError {
	if !rails.IsTransportAmbiguous(err) {
		return nil
	}
	return api.Coded(billing.CodeProviderOutcomeUnknown, "The payment provider did not confirm whether the card was saved. Refresh your payment methods before trying again.")
}

// DeletePaymentMethod returns 204 only after synchronous provider confirmation.
func DeletePaymentMethod(r *httprequest.Request) {
	scope, ok := r.CustomerScope()
	if !ok {
		r.ErrorCode(billing.CodeAuthenticationRequired, "")
		return
	}
	deletePaymentMethod(r, scope.Customer())
}

// DeleteCustomerPaymentMethod retains the merchant actor and the same provider,
// in-use and destructive-admission guards as an authenticated customer request.
func DeleteCustomerPaymentMethod(r *httprequest.Request) {
	customer, ok := commerceCustomer(r, customerIDParam(r.Param("customer_id")))
	if !ok {
		return
	}
	deletePaymentMethod(r, customer)
}

func deletePaymentMethod(r *httprequest.Request, customer billing.CustomerID) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	id, _ := billing.ParsePaymentMethodID(r.Param("id"))
	if err := svc.DeletePaymentMethod(r.Request.Context(), customer, id); err != nil {
		writeRefusal(r, err, "Failed to delete payment method")
		return
	}
	r.SuccessJSON(billing.DeleteResult{ID: id.String(), Deleted: true})
}

// ownedPaymentMethod loads a method the customer owns; another customer's is
// indistinguishable from a missing one.
func ownedPaymentMethod(r *httprequest.Request, id uuid.UUID, customerID string) (*models.PaymentMethod, bool) {
	pm, err := payments.NewPaymentMethodRepo(r.State.DB).ValidatePaymentMethodOperation(r.Request.Context(), id, customerID)
	switch {
	case errors.Is(err, payments.ErrPaymentMethodNotFound), errors.Is(err, payments.ErrPaymentMethodAccessDenied):
		r.ErrorCode(billing.CodeResourceNotFound, "Payment method not found")
		return nil, false
	case err != nil:
		r.InternalError("Failed to validate payment method", err)
		return nil, false
	}
	return pm, true
}

// SetDefaultPaymentMethod (PUT /me/default-payment-method) makes one of the
// caller's cards their default: it collects their usage invoices in every
// fiat currency and pays every card subscription without a card of its own,
// which move onto it.
func SetDefaultPaymentMethod(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	var req billing.SetDefaultPaymentMethodParams
	if !r.BindJSON(&req) {
		return
	}
	if req.PaymentMethodID.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "payment_method_id is required").WithParam("payment_method_id"))
		return
	}
	ctx, cancel := r.Budget(30 * time.Second)
	defer cancel()
	mid, err := merchant.Require(ctx)
	if err != nil {
		r.InternalError("merchant scope", err)
		return
	}
	change := subscriptions.DefaultPaymentMethodChange{
		Customer: customer.UUID(), PaymentMethodID: req.PaymentMethodID.UUID(),
		Verify: r.State.RecurringVerifier(mid.UUID(), intents.OriginUser), Swaps: r.State.PaymentSourceUpdateIntents,
	}
	if err := r.State.SubscriptionLifecycleService.SetDefaultPaymentMethod(ctx, change); err != nil {
		writeMoveRefusal(r, err, "failed to set the default payment method")
		return
	}
	r.SuccessJSON(billing.DefaultPaymentMethod{PaymentMethodID: req.PaymentMethodID})
}

func writePaymentMethod(r *httprequest.Request, status int, customer billing.CustomerID, pm *models.PaymentMethod) {
	out, err := paymentMethodsView(r, customer, []*models.PaymentMethod{pm}, false)
	if err != nil {
		r.InternalError("failed to read payment method", err)
		return
	}
	r.JSON(status, out[0])
}

// paymentMethodsView is the service's PaymentMethodViews of the request's
// merchant.
func paymentMethodsView(r *httprequest.Request, customer billing.CustomerID, methods []*models.PaymentMethod, ended bool) ([]billing.PaymentMethod, error) {
	svc, err := billingservice.New(r.Log, r.State)
	if err != nil {
		return nil, err
	}
	return svc.PaymentMethodViews(r.Request.Context(), customer, methods, ended)
}

// admitBillingDetails applies the merchant's billing fields to the card's
// billing details (merchantconfig.AdmitBillingDetails); false: the refusal is
// written.
func admitBillingDetails(r *httprequest.Request, req *billing.CreatePaymentMethodParams) bool {
	fields, err := merchantconfig.NewStore(r.State.DB).BillingFields(r.Request.Context())
	if err != nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "merchant configuration is unavailable")
		return false
	}
	details, err := merchantconfig.AdmitBillingDetails(fields, req.BillingDetails, "billing_details")
	if err != nil {
		writeRefusal(r, err, "billing details")
		return false
	}
	req.BillingDetails = details
	return true
}

// billingInput is billing details as the provider takes them.
type billingInput struct {
	Name, Email, Phone, Line1, Line2, City, State, PostalCode, Country string
}

func billingDetailsInput(d *billing.BillingDetails) billingInput {
	var in billingInput
	if d == nil {
		return in
	}
	in.Name, in.Email, in.Phone = trimmed(d.Name), trimmed(d.Email), trimmed(d.Phone)
	if a := d.Address; a != nil {
		in.Line1, in.Line2, in.City, in.State = trimmed(a.Line1), trimmed(a.Line2), trimmed(a.City), trimmed(a.State)
		in.PostalCode, in.Country = trimmed(a.PostalCode), trimmed(a.Country)
	}
	return in
}

// stored is the billing details kept with the card.
func (in billingInput) stored() *billing.BillingDetails {
	text := func(v string) *string {
		if v == "" {
			return nil
		}
		return &v
	}
	return models.NormalizeBillingDetails(&billing.BillingDetails{Name: text(in.Name), Email: text(in.Email), Phone: text(in.Phone),
		Address: &billing.BillingAddress{Line1: text(in.Line1), Line2: text(in.Line2), City: text(in.City), State: text(in.State), PostalCode: text(in.PostalCode), Country: text(in.Country)}})
}

func trimmed(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}
