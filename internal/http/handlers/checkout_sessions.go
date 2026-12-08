package handlers

import (
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/http/middleware"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/paymentpage"
	billingservice "github.com/open-rails/openrails/internal/service"
)

func checkoutSessionID(r *httprequest.Request) (billing.CheckoutSessionID, bool) {
	id, err := billing.ParseCheckoutSessionID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeResourceNotFound, "checkout session not found"))
		return billing.CheckoutSessionID{}, false
	}
	return id, true
}

func PreviewMyCheckoutSession(r *httprequest.Request) {
	var p billing.PreviewMyCheckoutSessionParams
	if !r.BindJSON(&p) {
		return
	}
	actor, svc := invoiceActor(r, false), invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	preview, err := svc.PreviewCheckoutSession(r.Request.Context(), *actor, p)
	writeCheckoutPreview(r, preview, err)
}

func PreviewMerchantCheckoutSession(r *httprequest.Request) {
	var p billing.PreviewParams
	if !r.BindJSON(&p) {
		return
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	preview, err := svc.PreviewMerchantCheckoutSession(r.Request.Context(), p)
	writeCheckoutPreview(r, preview, err)
}

func writeCheckoutPreview(r *httprequest.Request, view *billing.Preview, err error) {
	if err != nil {
		writeRefusal(r, err, "invoice request failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, view)
}

// MyCheckoutSessionListQuery filters the customer's own checkout sessions.
type MyCheckoutSessionListQuery struct {
	billing.PageRequest
	Status billing.CheckoutSessionStatus `form:"status"`
	Origin billing.CheckoutSessionOrigin `form:"origin"`
}

func ListMyCheckoutSessions(r *httprequest.Request) {
	actor := invoiceActor(r, false)
	if actor == nil || actor.Customer.IsZero() {
		return
	}
	var q MyCheckoutSessionListQuery
	if !r.BindQuery(&q) {
		return
	}
	listCheckoutSessions(r, actor.Customer, billing.CheckoutSessionListParams{
		PageRequest: q.PageRequest,
		Status:      q.Status,
		Origin:      q.Origin,
	})
}

func ListCheckoutSessions(r *httprequest.Request) {
	var p billing.CheckoutSessionListParams
	if !r.BindQuery(&p) {
		return
	}
	listCheckoutSessions(r, billing.CustomerID{}, p)
}

func listCheckoutSessions(r *httprequest.Request, customer billing.CustomerID, p billing.CheckoutSessionListParams) {
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	page, err := svc.ListCheckoutSessions(r.Request.Context(), customer, p)
	if err != nil {
		writeRefusal(r, err, "invoice request failed")
		return
	}
	if customer.IsZero() {
		customers := make([]billing.CustomerID, 0, len(page.Items))
		for _, session := range page.Items {
			customers = append(customers, session.CustomerID)
		}
		contacts := customerContacts(r, customers)
		for i := range page.Items {
			page.Items[i].CustomerContact = contacts[page.Items[i].CustomerID]
		}
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, page)
}

func CreateMyCheckoutSession(r *httprequest.Request) {
	var p billing.CreateMyCheckoutSessionParams
	defer func() {
		if p.Payment != nil {
			p.Payment.Card.Zero()
		}
	}()
	if !r.BindJSON(&p) {
		return
	}
	// Attribution drops a card number field by field; it never refuses a sale.
	scanned := p
	scanned.Attribution = nil
	if refuseCardNumber(r, scanned) {
		return
	}
	if p.Payment != nil && !cardPaymentAdmitted(r, *p.Payment) {
		return
	}
	if p.PayURL != nil && !signedInPerson(r) {
		return
	}
	actor := invoiceActor(r, p.Payment != nil)
	if actor == nil {
		return
	}
	var key string
	if p.Payment != nil || strings.TrimSpace(r.Header("Idempotency-Key")) != "" {
		if key = invoiceKey(r); key == "" {
			return
		}
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	ctx := intents.WithInvoiceCaptchaSubjects(r.Request.Context(), middleware.SubjectKeysFromContext(r.Request.Context()))
	session, replay, failed, err := svc.CreateMyCheckoutSession(ctx, *actor, p, key)
	if failed && err == nil {
		writeCheckoutPaymentFailure(r, session)
		return
	}
	writeCheckoutCreated(r, session, replay, err)
}

func CreateMerchantCheckoutSession(r *httprequest.Request) {
	var p billing.CreateCheckoutSessionParams
	if !r.BindJSON(&p) {
		return
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	session, replay, err := svc.CreateMerchantCheckoutSession(r.Request.Context(), p, r.Header("Idempotency-Key"))
	writeCheckoutCreated(r, session, replay, err)
}

func writeCheckoutCreated(r *httprequest.Request, session *billing.CheckoutSession, replay bool, err error) {
	if err != nil {
		writeRefusal(r, err, "invoice request failed")
		return
	}
	status := http.StatusCreated
	if replay {
		status = http.StatusOK
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(status, session)
}

func checkoutActor(r *httprequest.Request, id billing.CheckoutSessionID, present bool) *billingservice.InvoiceActor {
	if _, ok := r.CustomerScope(); ok {
		return invoiceActor(r, present)
	}
	if page, ok := paymentpage.FromContext(r.Request.Context()); ok && page.CheckoutSessionID == id && page.CustomerID.IsZero() {
		return &billingservice.InvoiceActor{
			Principal: verifiedPrincipal(r),
			ClientIP:  r.ClientIP(),
			Present:   true,
			Country:   r.ClientCountry(),
			Language:  r.ClientLanguage(),
		}
	}
	r.ErrorCode(billing.CodeAuthenticationRequired, "")
	return nil
}

func GetMyCheckoutSession(r *httprequest.Request) {
	id, ok := checkoutSessionID(r)
	if !ok {
		return
	}
	actor := checkoutActor(r, id, false)
	svc := invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	session, err := svc.GetCheckoutSession(r.Request.Context(), *actor, id)
	writeCheckout(r, session, err)
}

func UpdateMyCheckoutSession(r *httprequest.Request) {
	id, ok := checkoutSessionID(r)
	if !ok {
		return
	}
	var p billing.UpdateCheckoutSessionParams
	if !r.BindJSON(&p) {
		return
	}
	if refuseCardNumber(r, p) {
		return
	}
	actor := checkoutActor(r, id, false)
	svc := invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	session, err := svc.UpdateMyCheckoutSession(r.Request.Context(), *actor, id, p)
	writeCheckout(r, session, err)
}

func UpdateMerchantCheckoutSession(r *httprequest.Request) {
	id, ok := checkoutSessionID(r)
	if !ok {
		return
	}
	var p billing.UpdateMerchantCheckoutSessionParams
	if !r.BindJSON(&p) {
		return
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	session, err := svc.UpdateMerchantCheckoutSession(r.Request.Context(), id, p)
	writeCheckout(r, session, err)
}

func GetCheckoutSession(r *httprequest.Request) {
	id, ok := checkoutSessionID(r)
	svc := invoiceService(r)
	if !ok || svc == nil {
		return
	}
	session, err := svc.GetMerchantCheckoutSession(r.Request.Context(), id)
	writeCheckout(r, session, err)
}

func ExpireMyCheckoutSession(r *httprequest.Request) {
	actor := invoiceActor(r, false)
	if actor != nil {
		expireCheckoutSession(r, actor.Customer.UUID())
	}
}

func ExpireMerchantCheckoutSession(r *httprequest.Request) {
	expireCheckoutSession(r, uuid.Nil)
}

func expireCheckoutSession(r *httprequest.Request, customer uuid.UUID) {
	id, ok := checkoutSessionID(r)
	svc := invoiceService(r)
	if !ok || svc == nil {
		return
	}
	session, err := svc.ExpireCheckoutSession(r.Request.Context(), id, customer)
	writeCheckout(r, session, err)
}

func PayMyCheckoutSession(r *httprequest.Request) {
	id, ok := checkoutSessionID(r)
	if !ok {
		return
	}
	actor := checkoutActor(r, id, true)
	if actor == nil {
		return
	}
	p, ok := readPaymentRequest(r)
	if !ok {
		return
	}
	defer p.Payment.Card.Zero()
	if !payURLPayment(r, p) {
		return
	}
	key := invoiceKey(r)
	if key == "" {
		return
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	ctx := intents.WithInvoiceCaptchaSubjects(r.Request.Context(), middleware.SubjectKeysFromContext(r.Request.Context()))
	session, failed, err := svc.PayCheckoutSession(ctx, *actor, id, p, key)
	if err != nil {
		writeRefusal(r, err, "invoice request failed")
		return
	}
	if failed {
		writeCheckoutPaymentFailure(r, session)
		return
	}
	writeCheckout(r, session, nil)
}

func writeCheckoutPaymentFailure(r *httprequest.Request, session *billing.CheckoutSession) {
	r.SetHeader("Cache-Control", "no-store")
	failure := api.Coded(billing.CodePaymentFailed, "The payment could not be completed.")
	failure.CheckoutSession = session
	r.APIError(failure)
}

func ConfirmMyCheckoutSession(r *httprequest.Request) {
	id, ok := checkoutSessionID(r)
	if !ok {
		return
	}
	actor := invoiceActor(r, true)
	svc := invoiceService(r)
	if actor == nil || svc == nil {
		return
	}
	var p billing.ConfirmParams
	if !r.BindOptionalJSON(&p) {
		return
	}
	session, failed, err := svc.ConfirmCheckoutSession(r.Request.Context(), *actor, id, p)
	if failed && err == nil {
		writeCheckoutPaymentFailure(r, session)
		return
	}
	writeCheckout(r, session, err)
}

// ReportMyCheckoutPayURLFailure records a frame load failure from the customer's app.
func ReportMyCheckoutPayURLFailure(r *httprequest.Request) {
	actor := invoiceActor(r, false)
	if actor == nil {
		return
	}
	id, ok := checkoutSessionID(r)
	svc := invoiceService(r)
	if !ok || svc == nil {
		return
	}
	if err := svc.ReportCheckoutPayURLFailure(r.Request.Context(), *actor, id); err != nil {
		writeRefusal(r, err, "invoice request failed")
		return
	}
	r.NoContent()
}

// ReportMyPortalFailure records a structured client-side payment portal failure.
func ReportMyPortalFailure(r *httprequest.Request) {
	actor := invoiceActor(r, false)
	if actor == nil {
		return
	}
	var p billing.ReportPortalFailureParams
	if !r.BindJSON(&p) {
		return
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	if err := svc.ReportPortalFailure(r.Request.Context(), actor.ClientIP, p); err != nil {
		writeRefusal(r, err, "portal failure report failed")
		return
	}
	r.NoContent()
}

func writeCheckout(r *httprequest.Request, session *billing.CheckoutSession, err error) {
	if err != nil {
		writeRefusal(r, err, "invoice request failed")
		return
	}
	r.SetHeader("Cache-Control", "no-store")
	r.JSON(http.StatusOK, session)
}
