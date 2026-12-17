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
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/abuse"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/paymentpage"
	"github.com/open-rails/openrails/internal/rails"
	billingservice "github.com/open-rails/openrails/internal/service"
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
	svc, ok := billingService(r)
	if !ok {
		return
	}
	// The NMI transport has a 25-second ceiling. Leave enough time for the
	// local write while still completing before the browser's 30-second cap.
	ctx, cancel := r.Budget(createPaymentMethodTimeout)
	defer cancel()

	var clientNetwork string
	if ledger, merchantID, ok := cardAttemptLedger(r); ok {
		clientNetwork = ledger.Network(ctx, merchantID, r.ClientIP())
	}
	var cardRefusedErr bool
	res, err := svc.SavePaymentMethod(ctx, billingservice.SavePaymentMethodInput{
		User:           user,
		Params:         req,
		IdempotencyKey: r.Header("Idempotency-Key"),
		ClientNetwork:  clientNetwork,
		AdmitCard: func(card *billing.Card, hasToken bool) error {
			if !cardFieldAdmitted(r, card, hasToken) {
				cardRefusedErr = true
				return errors.New("card field refused")
			}
			return nil
		},
	})
	if cardRefusedErr {
		return
	}
	if res != nil && res.SavedCard != nil {
		writeSavedCard(r, user, http.StatusCreated, *res.SavedCard, err)
		return
	}
	if err != nil {
		if out := billingservice.RefusalOf(err); out != nil {
			r.APIError(out)
			return
		}
		r.Log.ErrorContext(ctx, "Failed to create payment method", logx.Err(err), "request_id", r.RequestID(), "user_id", user.ID)
		switch {
		case errors.Is(err, payments.ErrPSPRequired), errors.Is(err, payments.ErrPSPUnavailable),
			errors.Is(err, payments.ErrPaymentMethodsUnsupportedOnRail):
			r.APIError(api.Coded(billing.CodeInvalidParam, err.Error()).WithParam("psp_id"))
			return
		case rails.IsTransportAmbiguous(err):
			r.APIError(api.Coded(billing.CodeProviderOutcomeUnknown, "The payment provider did not confirm whether the card was saved. Refresh your payment methods before trying again."))
			return
		}
		// Only a card the provider refused counts toward card-testing blocks.
		if payments.CardRefused(err) {
			recordCardFailure(r, abuse.CustomerSubject(user.ID), abuse.AddressSubject(r.ClientIP()), abuse.MerchantSubject)
		}
		r.ErrorCode(billing.CodePaymentProviderRejected, "failed to create payment method")
		return
	}
	customer, _ := billing.ParseCustomerID(user.ID)
	writePaymentMethod(r, http.StatusCreated, customer, res.Method)
}

// ConfirmPaymentMethod (POST /me/payment-methods/{id}/confirm) finishes a
// card save the bank asked the customer to authenticate.
func ConfirmPaymentMethod(r *httprequest.Request) {
	user := r.GetUser()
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
		writeRefusal(r, refused, "failed to save card")
		return
	case errors.Is(err, payments.ErrPaymentMethodNotFound):
		r.ErrorCode(billing.CodeResourceNotFound, "Payment method not found")
		return
	case errors.Is(err, checkout.ErrPaymentMethodStale):
		writeRefusal(r, err, "failed to save card")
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
		if db.IsNotFound(err) {
			r.ErrorCode(billing.CodeResourceNotFound, "Not found")
			return
		}
		writeRefusal(r, err, "failed to set the default payment method")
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
	svc, err := billingservice.For(r.Log, r.State)
	if err != nil {
		return nil, err
	}
	return svc.PaymentMethodViews(r.Request.Context(), customer, methods, ended)
}
