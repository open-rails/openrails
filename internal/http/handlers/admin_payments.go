package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/logx"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/money"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/rails"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

type paymentPath struct {
	PaymentID string `uri:"id" binding:"required"`
}

// RefundRequest names either an exact native amount or the full remaining
// refundable amount; exactly one is required.
type RefundRequest = billing.RefundPaymentParams

func validateRefund(req RefundRequest) error {
	switch {
	case req.Full && req.Amount != 0:
		return api.Coded(billing.CodeInvalidParam, "amount and full are mutually exclusive").WithParam("amount")
	case !req.Full && req.Amount <= 0:
		return api.Coded(billing.CodeInvalidParam, "amount must be a positive native amount, or full must be true").WithParam("amount")
	case req.RefundReason != "" && !req.RefundReason.Valid():
		return api.Coded(billing.CodeInvalidParam, "refund_reason is not a refund reason").WithParam("refund_reason")
	}
	return nil
}

const adminRefundIdempotencyHeader = "Idempotency-Key"

func adminRefundLockKey(paymentID string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("admin_refund:" + paymentID))
	// Mask to 63 bits so the FNV hash is always a non-negative int64. Advisory-lock
	// keys are opaque, so dropping the top bit is harmless and avoids any overflow.
	key, _ := safecast.Convert[int64](h.Sum64() & math.MaxInt64)
	return key
}

// RefundPayment (POST /admin/payments/{id}/refunds) refunds a charge.
func RefundPayment(r *httprequest.Request) {
	var path paymentPath
	if err := r.ShouldBindURI(&path); err != nil {
		r.ErrorCode(billing.CodeInvalidParam, err.Error())
		return
	}
	typedPaymentID, err := billing.ParsePaymentID(path.PaymentID)
	if err != nil || typedPaymentID.IsZero() {
		r.ErrorCode(billing.CodeInvalidParam, "invalid payment ID")
		return
	}
	paymentID := typedPaymentID.UUID()
	var req RefundRequest
	if !r.BindJSON(&req) {
		return
	}
	if err := validateRefund(req); err != nil {
		writeAdminRefundError(r, err)
		return
	}
	idempotencyKey := strings.TrimSpace(strings.TrimSpace(r.Header("Idempotency-Key")))
	if idempotencyKey == "" {
		r.ErrorCode(billing.CodeInvalidParam, adminRefundIdempotencyHeader+" is required")
		return
	}
	refund, status, err := executeAdminRefund(r.Request.Context(), r, paymentID, req, idempotencyKey)
	if err != nil {
		r.Log.WarnContext(r.Request.Context(), "admin refund request failed", logx.Err(err), "payment_id", paymentID)
		writeAdminRefundError(r, err)
		return
	}
	if err := r.State.PaymentService.AttachRelations(r.Request.Context(), refund); err != nil {
		r.InternalError("read refund price", err)
		return
	}
	r.JSON(status, PaymentToAPI(refund, nil))
}

// writeAdminRefundError answers a refused refund by its code; anything else
// is an internal failure.
func writeAdminRefundError(r *httprequest.Request, err error) {
	var refusal *api.APIError
	if errors.As(err, &refusal) {
		r.APIError(refusal)
		return
	}
	writeRefusal(r, err, "refund request failed")
}

func executeAdminRefund(ctx context.Context, r *httprequest.Request, paymentID uuid.UUID, req RefundRequest, idempotencyKey string) (*models.Payment, int, error) {
	if r.State.DB == nil {
		// The provider-side mutation rides the intent ledger, which lives in
		// the database; without one there is nothing durable to execute.
		return nil, 0, errors.New("refund ledger unavailable: runtime has no database")
	}
	command, err := adminRefundCommand(ctx, r, paymentID, req, idempotencyKey)
	if err != nil {
		return nil, 0, err
	}
	if r.State.DestructiveAdmissions == nil {
		return nil, 0, errors.New("destructive refund admission is not wired")
	}
	if prior, found, err := preparedRefundReplay(ctx, r, paymentID, idempotencyKey); err != nil {
		return nil, 0, err
	} else if found {
		return issuePreparedAdminRefund(ctx, r, prior)
	}
	ctx, action, err := destructive.AdmitCommand(ctx, r.State.DestructiveAdmissions, command)
	if errors.Is(err, destructive.ErrConflict) {
		return nil, 0, admittedKeyReused(ctx, r, paymentID, idempotencyKey, command, err)
	}
	if err != nil {
		return nil, 0, err
	}
	var prepared *adminRefundPrepared
	callbackCompleted := false
	err = r.State.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := gen.New(tx).LockAdminRefund(ctx, adminRefundLockKey(paymentID.String())); err != nil {
			return fmt.Errorf("lock refund: %w", err)
		}
		txDB := db.NewWithPgxTx(r.Log, tx)
		paymentService := payments.NewPaymentService(txDB, r.Clock)
		result, err := prepareAdminRefund(ctx, r, txDB, paymentService, paymentID, req, idempotencyKey)
		if err != nil {
			return err
		}
		prepared = result
		callbackCompleted = true
		return nil
	})
	if err != nil {
		outcome := destructive.OutcomeNoEffect
		if callbackCompleted && !errors.Is(err, pgx.ErrTxCommitRollback) {
			outcome = destructive.OutcomeUncertain
		}
		writeCtx, cancel := intents.LedgerWriteContext(ctx)
		defer cancel()
		return nil, 0, errors.Join(err, r.State.DestructiveAdmissions.Finish(writeCtx, action.MerchantID, action.ID, outcome, ""))
	}
	return issuePreparedAdminRefund(ctx, r, prepared)
}

// checkAdminRefundRail refuses a new refund whose rail cannot execute it,
// before anything is reserved. Provider credentials are resolved outside the
// reservation transaction: custody loads commit independently. A replay of an
// accepted key skips the check and reports the recorded refund.
func checkAdminRefundRail(ctx context.Context, r *httprequest.Request, paymentID uuid.UUID, idempotencyKey string) error {
	paymentService := payments.NewPaymentService(r.State.DB, r.Clock)
	if _, err := paymentService.GetRefundByAdminIdempotencyKey(ctx, paymentID, idempotencyKey); err == nil {
		return nil
	} else if !db.IsNotFound(err) {
		return fmt.Errorf("load existing refund request: %w", err)
	}
	payment, err := paymentService.GetByID(ctx, paymentID)
	if err != nil {
		return api.Coded(billing.CodePaymentNotFound, "")
	}

	switch {
	case payment.Rail == models.RailCCBill:
		return api.Coded(billing.CodeRefundUnsupported, ccbill.ErrRefundUnsupported.Error())
	case payment.Rail == models.RailStripe:
		if _, _, err := subscriptions.RequireStripeSecretKey(ctx, r.State.RailConfigs); err != nil {
			return api.Coded(billing.CodeRefundRailUnavailable, "stripe refunds are unavailable: rail is not configured")
		}
	case rails.IsNMI(payment.Rail):
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		client, ok, err := r.State.CollectionResolver.ResolveNMIClient(ctx, mid.UUID(), payment.PspID)
		if err != nil || !ok || client == nil {
			r.Log.WarnContext(ctx, "nmi refund rail unavailable", logx.Err(err), "payment_id", paymentID)
			return api.Coded(billing.CodeRefundRailUnavailable, "nmi refunds are unavailable: the payment's rail account is not armed")
		}
		// A credential set already known to fail its environment check refuses
		// here; an unverified one is verified by the dispatch gate itself.
		if !client.Live() && !client.LoopbackFixture {
			if status, known := providerposture.Process().Lookup(client.PostureKey()); known && !status.Armed() {
				return api.Coded(billing.CodeRefundRailUnavailable, "nmi refunds are unavailable: the account's "+client.Environment+" environment is not verified ("+status.Verdict.String()+")")
			}
		}
	default:
		return api.Coded(billing.CodeRefundUnsupported, fmt.Sprintf("refunds not supported for rail: %s", payment.Rail))
	}
	return nil
}

type adminRefundPrepared struct {
	reservationID uuid.UUID
	intentID      uuid.UUID
}

// refundAmountCents converts a refund amount at the payment's currency scale to
// the provider minor amount, exactly: a sub-minor remainder or an unregistered
// currency is an error, never rounded or guessed.
func refundAmountCents(currency string, amountNative int64) (moneyutil.Cents, error) {
	cents, err := moneyutil.NativeToRailMinorExact(currency, amountNative)
	if err != nil {
		return 0, fmt.Errorf("refund amount must be a whole number of minor units: %w", err)
	}
	return cents, nil
}

func prepareAdminRefund(ctx context.Context, r *httprequest.Request, txDB *db.DB, paymentService *payments.PaymentService, paymentID uuid.UUID, req RefundRequest, idempotencyKey string) (*adminRefundPrepared, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	payment, err := paymentService.GetByID(ctx, paymentID)
	if err != nil {
		return nil, api.Coded(billing.CodePaymentNotFound, "")
	}
	if existing, err := paymentService.GetRefundByAdminIdempotencyKey(ctx, paymentID, idempotencyKey); err == nil {
		if !adminRefundMatchesRequest(existing, req) {
			return nil, refundKeyReused(existing)
		}
		intent, err := txDB.Gen(ctx).GetProviderIntentByIdempotencyKey(ctx, gen.GetProviderIntentByIdempotencyKeyParams{
			MerchantID: mid.UUID(), IdempotencyKey: intents.RefundIdempotencyKey(paymentID, idempotencyKey),
		})
		if err == nil && (intent.PaymentID == nil || *intent.PaymentID != paymentID) {
			err = pgx.ErrNoRows
		}
		if err != nil {
			return nil, fmt.Errorf("load refund intent: %w", err)
		}
		return &adminRefundPrepared{reservationID: existing.ID, intentID: intent.ID}, nil
	} else if !db.IsNotFound(err) {
		return nil, fmt.Errorf("load existing refund request: %w", err)
	}
	if req.Full {
		refunded, err := paymentService.GetRefundTotalByPaymentID(ctx, paymentID)
		if err != nil {
			return nil, fmt.Errorf("load refunded total: %w", err)
		}
		if req.Amount = payment.Amount - refunded; req.Amount <= 0 {
			return nil, api.Coded(billing.CodePaymentNotRefundable, "payment has no remaining refundable amount")
		}
	}
	if err := paymentService.ValidateRefund(ctx, payment, req.Amount); err != nil {
		return nil, api.Coded(billing.CodePaymentNotRefundable, err.Error())
	}
	amountCents, err := refundAmountCents(payment.Currency, req.Amount)
	if err != nil {
		return nil, api.Coded(billing.CodeInvalidParam, err.Error()).WithParam("amount")
	}

	if payment.Rail == models.RailCCBill {
		return nil, api.Coded(billing.CodeRefundUnsupported, ccbill.ErrRefundUnsupported.Error())
	}
	var stripeRefundTargetID string
	if payment.Rail == models.RailStripe {
		refundTargetID, err := subscriptions.ResolveStripeRefundTarget(payment)
		if err != nil {
			return nil, api.Coded(billing.CodePaymentNotRefundable, "payment cannot be refunded: "+err.Error())
		}
		stripeRefundTargetID = refundTargetID
	}

	reservationMetadata := adminRefundMetadata(idempotencyKey, req, "pending", "")
	reservation, err := paymentService.ReserveRefund(ctx, paymentID, adminRefundReservationTransactionID(paymentID, idempotencyKey), req.Amount, adminRefundReason(req), reservationMetadata)
	if err != nil {
		if refusal := refusalOf(err); refusal != nil && refusal.HTTPStatus < http.StatusInternalServerError {
			return nil, refusal
		}
		return nil, fmt.Errorf("reserve refund: %w", err)
	}
	if payment.PspID == nil {
		return nil, api.Coded(billing.CodeRefundUnsupported, "payment carries no PSP; it cannot be refunded on a rail")
	}
	providerTarget := payment.TransactionID
	if payment.Rail == models.RailStripe {
		providerTarget = stripeRefundTargetID
	}
	intentType, provider, intentKey, err := intents.RefundIntentFor(payment, idempotencyKey)
	if err != nil {
		return nil, err
	}
	intent, err := intents.NewStore(txDB).Enqueue(ctx, intents.EnqueueParams{
		MerchantID: mid.UUID(), Provider: provider, IntentType: intentType,
		SubscriptionID: payment.SubscriptionID, PaymentID: &payment.ID, PspID: *payment.PspID,
		Payload: intents.RefundPayload{OriginalPaymentID: payment.ID, ReservationID: reservation.ID,
			AmountCents: amountCents, Currency: payment.Currency, Reason: strings.TrimSpace(req.Reason), RevokeAccess: req.RevokeAccess,
			ProviderTarget: providerTarget},
		IdempotencyKey: intentKey, NextAttemptAt: r.Clock.Now().UTC(),
		Origin: intents.OriginAdmin, OriginReason: "admin refund request", Inline: true,
	})
	if err != nil {
		return nil, fmt.Errorf("enqueue refund intent: %w", err)
	}
	return &adminRefundPrepared{reservationID: reservation.ID, intentID: intent.ID}, nil
}

// refundKeyReused refuses a key sent before with other terms, naming the
// refund it made and what that did: a declined refund moved no money.
func refundKeyReused(refund *models.Payment) *api.APIError {
	state := billing.RefundKeyRefunded
	if refund.Status == payments.PaymentStatusFailedValue {
		state = billing.RefundKeyNoEffect
	}
	return api.Coded(billing.CodeIdempotencyKeyReused, "idempotency key was already used for another refund").
		WithMetadata(map[string]any{"refund_id": billing.PaymentID(refund.ID), "state": state})
}

// admittedKeyReused answers conflict, a key whose admission names other
// terms. Read after the admission, a refund booked under the key answers as
// refundKeyReused; with none, the key moved no money once its admission
// ended with no effect, and until then its first try may still book one.
func admittedKeyReused(ctx context.Context, r *httprequest.Request, paymentID uuid.UUID, idempotencyKey string, command destructive.Command, conflict error) error {
	action, err := r.State.DestructiveAdmissions.GetActionByKey(ctx, command.MerchantID, command.Key)
	switch {
	case db.IsNotFound(err):
		return conflict
	case err != nil:
		return fmt.Errorf("read refund admission: %w", err)
	}
	refund, err := r.State.PaymentService.GetRefundByAdminIdempotencyKey(ctx, paymentID, idempotencyKey)
	switch {
	case err == nil:
		return refundKeyReused(refund)
	case !db.IsNotFound(err):
		return fmt.Errorf("load existing refund request: %w", err)
	}
	state := billing.RefundKeyInProgress
	if action.State == destructive.StateNoEffect {
		state = billing.RefundKeyNoEffect
	}
	return api.Coded(billing.CodeIdempotencyKeyReused, "idempotency key was already used for another refund").
		WithMetadata(map[string]any{"state": state})
}

func adminRefundMatchesRequest(existing *models.Payment, req RefundRequest) bool {
	if existing == nil {
		return false
	}
	full, _ := existing.Metadata["admin_refund_full"].(bool)
	if full != req.Full {
		return false
	}
	amount := existing.Amount
	if amount < 0 {
		amount = -amount
	}
	if !req.Full && amount != req.Amount {
		return false
	}
	revoke, _ := existing.Metadata["admin_refund_revoke_access"].(bool)
	// A refund booked before reasons were recorded is unknown: a replay that
	// names no reason is the same request.
	sameReason := existing.RefundReason != nil && (*existing.RefundReason == string(adminRefundReason(req)) ||
		req.RefundReason == "" && *existing.RefundReason == string(billing.RefundUnknown))
	return revoke == req.RevokeAccess && sameReason && strings.TrimSpace(adminRefundMetadataString(existing.Metadata, "admin_refund_reason")) == strings.TrimSpace(req.Reason)
}

// adminRefundReason is a staff refund's reason: requested_by_customer unless
// the request names another.
func adminRefundReason(req RefundRequest) billing.RefundReason {
	if req.RefundReason == "" {
		return billing.RefundRequestedByCustomer
	}
	return req.RefundReason
}

func adminRefundMetadataString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, ok := metadata[key]
	if !ok || value == nil {
		return ""
	}
	str, ok := value.(string)
	if !ok {
		return ""
	}
	return str
}

// The reservation and intent are already committed. Request cancellation cannot
// discard the work; the scheduled executor can finish the same operation.
func issuePreparedAdminRefund(ctx context.Context, r *httprequest.Request, prepared *adminRefundPrepared) (*models.Payment, int, error) {
	intent, err := r.State.IntentRunner().ExecuteFirstByID(ctx, prepared.intentID)
	if err != nil {
		return nil, 0, fmt.Errorf("execute refund intent: %w", err)
	}
	paymentService := r.State.PaymentService
	// Finalization and access revocation commit together, before the intent's
	// success transition. Recover that outcome even if its lease expired there.
	refund, err := paymentService.GetByID(ctx, prepared.reservationID)
	if err != nil {
		return nil, 0, err
	}
	if err := paymentService.AttachRelations(ctx, refund); err != nil {
		return nil, 0, err
	}
	if payments.PaymentStatusSucceeded(refund.Status) {
		return refund, http.StatusCreated, nil
	}
	switch intent.Status {
	case intents.StatusSucceeded:
		return nil, 0, errors.New("successful refund intent has an incomplete reservation")
	case intents.StatusFailedTerminal:
		message := "refund failed"
		if intent.LastFailureReason != nil && *intent.LastFailureReason != "" {
			message = "refund failed: " + *intent.LastFailureReason
		}
		return nil, 0, api.Coded(billing.CodeRefundFailed, message)
	default:
		// Parked (mode/kill switch — deliberately not an error), ambiguous
		// (verifier resolving) or retryable: the durable intent finishes the
		// job and its finalize completes the reservation. Report 202 with the
		// pending reservation.
		r.Log.WarnContext(ctx, "admin refund queued on the provider intent ledger (not completed inline)", "intent_id", intent.ID, "intent_status", intent.Status, "reason", func() string {
			if intent.LastFailureReason != nil {
				return *intent.LastFailureReason
			}
			return ""
		}())
		return refund, http.StatusAccepted, nil
	}
}

func adminRefundReservationTransactionID(paymentID uuid.UUID, idempotencyKey string) string {
	return "admin_refund_reservation:" + paymentID.String() + ":" + adminRefundHash(idempotencyKey)
}

func adminRefundHash(value string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(value)))
	return hex.EncodeToString(sum[:16])
}

func adminRefundMetadata(idempotencyKey string, req RefundRequest, status string, refundTransactionID string) map[string]any {
	metadata := map[string]any{
		"admin_refund_idempotency_key": strings.TrimSpace(idempotencyKey),
		"admin_refund_status":          status,
		"admin_refund_amount":          req.Amount,
		"admin_refund_revoke_access":   req.RevokeAccess,
	}
	if req.Full {
		metadata["admin_refund_full"] = true
	}
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		metadata["admin_refund_reason"] = reason
	}
	if refundTransactionID != "" {
		metadata["provider_refund_id"] = refundTransactionID
	}
	return metadata
}

// ListPayments (GET /admin/payments) is one page of the merchant's
// payments, newest first.
func ListPayments(r *httprequest.Request) {
	var params billing.PaymentListParams
	if !bindList(r, &params, &params.PageRequest) || !checkPaymentList(r, &params) {
		return
	}
	var ok bool
	if params.IDs, ok = listIDs(r, params.IDs); !ok {
		return
	}
	writePaymentPage(r, params, true)
}

// MyPaymentListQuery is a customer's own payments' query.
type MyPaymentListQuery struct {
	billing.PageRequest
	SubscriptionID billing.SubscriptionID `form:"subscription_id"`
	InvoiceID      billing.InvoiceID      `form:"invoice_id"`
	Status         billing.PaymentStatus  `form:"status"`
	Rail           string                 `form:"rail"`
	Kind           billing.PaymentKind    `form:"kind"`
	TransactionID  string                 `form:"transaction_id"`
}

// ListMyPayments (GET /me/payments) is one page of the caller's payments,
// newest first.
func ListMyPayments(r *httprequest.Request) {
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return
	}
	var query MyPaymentListQuery
	if !bindList(r, &query, &query.PageRequest) {
		return
	}
	params := billing.PaymentListParams{PageRequest: query.PageRequest, CustomerID: billing.CustomerID(customer), SubscriptionID: query.SubscriptionID,
		InvoiceID: query.InvoiceID, Status: query.Status, Rail: billing.Rail(query.Rail), Kind: query.Kind, TransactionID: query.TransactionID}
	if !checkPaymentList(r, &params) {
		return
	}
	writePaymentPage(r, params, false)
}

// checkPaymentList refuses a filter naming no status or kind there is.
func checkPaymentList(r *httprequest.Request, params *billing.PaymentListParams) bool {
	params.Rail, params.TransactionID = billing.Rail(strings.TrimSpace(string(params.Rail))), strings.TrimSpace(params.TransactionID)
	switch params.Status {
	case "", billing.PaymentPending, billing.PaymentSucceeded, billing.PaymentFailed, billing.PaymentRefunded, billing.PaymentPartiallyRefunded:
	default:
		r.APIError(api.Coded(billing.CodeInvalidQuery, "status is invalid").WithParam("status"))
		return false
	}
	switch params.Kind {
	case "", billing.PaymentCharge, billing.PaymentRefund, billing.PaymentChargeback, billing.PaymentDisputeReversal:
	default:
		r.APIError(api.Coded(billing.CodeInvalidQuery, "kind is invalid").WithParam("kind"))
		return false
	}
	return true
}

// writePaymentPage answers one page of payments; a staff page names each
// payment's customer.
func writePaymentPage(r *httprequest.Request, params billing.PaymentListParams, staff bool) {
	page, err := r.State.PaymentService.ListPage(r.Request.Context(), params)
	if err != nil {
		writeRefusal(r, err, "failed to list payments")
		return
	}
	charges := make([]uuid.UUID, 0, len(page.Items))
	for _, p := range page.Items {
		if p.Amount > 0 && p.RefundedPaymentID == nil {
			charges = append(charges, p.ID)
		}
	}
	refunded, err := r.State.PaymentService.RefundTotals(r.Request.Context(), charges)
	if err != nil {
		r.InternalError("failed to read payment refunds", err)
		return
	}
	out := billing.ListPage[billing.Payment]{Items: make([]billing.Payment, 0, len(page.Items)), Next: page.Next}
	for _, p := range page.Items {
		out.Items = append(out.Items, paymentView(p, refunded[p.ID]))
	}
	if staff {
		customers := make([]billing.CustomerID, len(out.Items))
		for i, p := range out.Items {
			customers[i] = p.CustomerID
		}
		contacts := customerContacts(r, customers)
		for i := range out.Items {
			out.Items[i].CustomerContact = contacts[out.Items[i].CustomerID]
		}
	}
	r.SuccessJSON(out)
}

// GetPayment (GET /admin/payments/{id}) reads one payment with its
// refunds.
func GetPayment(r *httprequest.Request) {
	id, err := billing.ParsePaymentID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid payment id").WithParam("id"))
		return
	}
	payment, refunds, err := r.State.PaymentService.GetByIDWithDetails(r.Request.Context(), id.UUID())
	if err != nil {
		r.ErrorCode(billing.CodeResourceNotFound, "payment not found")
		return
	}
	if refunds == nil {
		refunds = []*models.Payment{}
	}
	r.SuccessJSON(PaymentToAPI(payment, refunds))
}

// RecordExternalPayment (POST /admin/payments) records money received outside
// OpenRails for one invoice: 201 with the payment, 200 when the
// same transaction_id was already recorded with the same terms, and 422
// idempotency_key_reused when it was recorded with other terms.
func RecordExternalPayment(r *httprequest.Request) {
	var req billing.RecordExternalPaymentParams
	if !r.BindJSON(&req) {
		return
	}
	req.TransactionID = strings.TrimSpace(req.TransactionID)
	switch {
	case req.InvoiceID.IsZero():
		r.APIError(api.Coded(billing.CodeInvalidParam, "invoice_id required").WithParam("invoice_id"))
		return
	case req.Amount <= 0:
		r.APIError(api.Coded(billing.CodeInvalidParam, "amount must be positive").WithParam("amount"))
		return
	case req.TransactionID == "" || len(req.TransactionID) > 255 || cardguard.ContainsPAN(req.TransactionID):
		r.APIError(api.Coded(billing.CodeInvalidParam, "transaction_id of 1-255 bytes without card data is required").WithParam("transaction_id"))
		return
	case req.PaidAt != nil && req.PaidAt.After(r.Clock.Now().Add(time.Minute)):
		r.APIError(api.Coded(billing.CodeInvalidParam, "paid_at must not be in the future").WithParam("paid_at"))
		return
	}
	svc := invoiceService(r)
	if svc == nil {
		return
	}
	payment, created, err := svc.RecordPayment(r.Request.Context(), req)
	switch {
	case err == nil:
	case db.IsNotFound(err):
		r.ErrorCode(billing.CodeResourceNotFound, "invoice not found")
		return
	case errors.Is(err, billing.ErrIdempotencyKeyReused):
		r.ErrorCode(billing.CodeIdempotencyKeyReused, "transaction_id was already recorded with other terms")
		return
	case errors.Is(err, money.ErrPaymentExceedsDue):
		r.ErrorCode(billing.CodePaymentExceedsDue, err.Error())
		return
	default:
		writeInvoiceError(r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeRecordedPayment(r, status, payment.ID)
}

func writeRecordedPayment(r *httprequest.Request, status int, id uuid.UUID) {
	payment, refunds, err := r.State.PaymentService.GetByIDWithDetails(r.Request.Context(), id)
	if err != nil {
		r.InternalError("failed to read the recorded payment", err)
		return
	}
	if refunds == nil {
		refunds = []*models.Payment{}
	}
	r.JSON(status, PaymentToAPI(payment, refunds))
}

func adminRefundCommand(ctx context.Context, r *httprequest.Request, paymentID uuid.UUID, req RefundRequest, key string) (destructive.Command, error) {
	if err := validateRefund(req); err != nil {
		return destructive.Command{}, err
	}
	if err := checkAdminRefundRail(ctx, r, paymentID, key); err != nil {
		return destructive.Command{}, err
	}
	svc := r.State.PaymentService
	prior, err := svc.GetRefundByAdminIdempotencyKey(ctx, paymentID, key)
	if err == nil {
		if !adminRefundMatchesRequest(prior, req) {
			return destructive.Command{}, refundKeyReused(prior)
		}
	} else {
		if !db.IsNotFound(err) {
			return destructive.Command{}, err
		}
		payment, err := svc.GetByID(ctx, paymentID)
		if err != nil {
			return destructive.Command{}, err
		}
		amount := req.Amount
		if req.Full {
			refunded, err := svc.GetRefundTotalByPaymentID(ctx, paymentID)
			if err != nil {
				return destructive.Command{}, err
			}
			amount = payment.Amount - refunded
		}
		if err := svc.ValidateRefund(ctx, payment, amount); err != nil {
			return destructive.Command{}, api.Coded(billing.CodePaymentNotRefundable, err.Error())
		}
		if _, err := refundAmountCents(payment.Currency, amount); err != nil {
			return destructive.Command{}, api.Coded(billing.CodeInvalidParam, err.Error())
		}
		if payment.PspID == nil {
			return destructive.Command{}, api.Coded(billing.CodeRefundUnsupported, "payment carries no PSP")
		}
	}
	return destructive.CommandFromContextExplicit(ctx, destructive.Refund, paymentID.String(), "refund:"+paymentID.String()+":"+key, req)
}

// An existing reservation owns its accepted admission and provider operation,
// including a terminal decline. Replaying it must not allocate a new receipt.
func preparedRefundReplay(ctx context.Context, r *httprequest.Request, paymentID uuid.UUID, key string) (*adminRefundPrepared, bool, error) {
	reservation, err := r.State.PaymentService.GetRefundByAdminIdempotencyKey(ctx, paymentID, key)
	if db.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	operation, err := r.State.DB.Gen(ctx).GetProviderIntentByIdempotencyKey(ctx, gen.GetProviderIntentByIdempotencyKeyParams{MerchantID: mid.UUID(), IdempotencyKey: intents.RefundIdempotencyKey(paymentID, key)})
	if err != nil {
		return nil, false, err
	}
	if operation.PaymentID == nil || *operation.PaymentID != paymentID || operation.DestructiveActionID == nil {
		return nil, false, errors.New("refund replay has no original destructive admission")
	}
	return &adminRefundPrepared{reservationID: reservation.ID, intentID: operation.ID}, true, nil
}
