package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	"github.com/open-rails/openrails/internal/modules/solana/solanasubs"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const maxCustomerCancelReasonChars = 500

// CustomerCancelSubscriptionParams is the customer's cancel, at period end.
// Reason optionally records a brief customer-provided cancellation reason
// (at most 500 characters). RevokeOnChain (Solana) also asks for the on-chain
// cancel the customer's wallet signs, answered as a solana_sign_transactions
// next action; Signature completes it with the signature of the transaction
// the wallet sent.
type CustomerCancelSubscriptionParams struct {
	Reason        string `json:"reason,omitempty"`
	RevokeOnChain bool   `json:"revoke_on_chain"`
	Signature     string `json:"signature"`
}

// CancelSubscription cancels one of the customer's subscriptions at period
// end and answers the subscription; its body is optional. A Solana cancel
// needs no wallet: the renewal is OpenRails' own pull. With revoke_on_chain
// the answer carries next_action, the wallet's optional on-chain cancel,
// which the customer completes by repeating the request with its signature.
func CancelSubscription(r *httprequest.Request) {
	var req CustomerCancelSubscriptionParams
	if !r.BindOptionalJSON(&req) {
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if strings.ContainsRune(reason, 0) {
		r.APIError(api.Coded(billing.CodeInvalidParam, "reason must not contain NUL bytes").WithParam("reason"))
		return
	}
	if utf8.RuneCountInString(reason) > maxCustomerCancelReasonChars {
		r.APIError(api.Coded(billing.CodeInvalidParam, "reason must be at most 500 characters").WithParam("reason"))
		return
	}
	if reason != "" && cardguard.ContainsPAN(reason) {
		r.APIError(api.Coded(billing.CodeInvalidParam, "reason must not contain a card number").WithParam("reason"))
		return
	}
	userID, sub, ok := ownSubscription(r)
	if !ok {
		return
	}
	ctx := db.WithPSPID(r.Request.Context(), sub.PspID)
	signature := strings.TrimSpace(req.Signature)
	if sub.Rail != models.RailSolana && (signature != "" || req.RevokeOnChain) {
		param := "signature"
		if signature == "" {
			param = "revoke_on_chain"
		}
		r.APIError(api.Coded(billing.CodeInvalidParam, "this subscription's rail has no on-chain cancel").WithParam(param))
		return
	}

	if signature != "" {
		if r.State.SolanaRPCResolver == nil || r.State.SubscriptionLifecycleService == nil {
			r.ErrorCode(billing.CodeServiceUnavailable, "Solana recurring billing is not configured")
			return
		}
		svc := recurring.NewConfirmCancelService(r.State.SolanaRPCResolver.ChainReader(), r.State.SubscriptionLifecycleService, solanasubs.NewSolanaSubscriptionRepo(r.State.DB), r.State.SolanaRPCResolver.ChainReader())
		if err := svc.Confirm(ctx, sub.ID, signature); err != nil {
			r.APIError(solanaClientError(r.Log, err))
			return
		}
		writeMySubscription(r, userID, sub.ID, nil)
		return
	}

	// The on-chain cancel is prepared before anything changes, so a failed
	// prepare leaves the subscription as it was.
	var next *billing.NextAction
	if req.RevokeOnChain {
		if r.State.SolanaPrepareCancelService == nil || !r.State.SolanaRebillingArmed() {
			r.ErrorCode(billing.CodeServiceUnavailable, "Solana recurring billing is not configured")
			return
		}
		prepared, err := r.State.SolanaPrepareCancelService.Prepare(ctx, sub.ID)
		if err != nil {
			r.APIError(solanaClientError(r.Log, err))
			return
		}
		next = &billing.NextAction{Type: "solana_sign_transactions", Transactions: []string{prepared.Transaction}}
	}
	// A revoke asked after the cancel needs no second cancel.
	if !req.RevokeOnChain || (sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd) {
		svc, ok := billingService(r)
		if !ok {
			return
		}
		if err := svc.CancelSubscriptionForCustomer(ctx, billing.CustomerID(sub.CustomerID), sub, reason); err != nil {
			writeRefusal(r, err, "failed to cancel subscription")
			return
		}
	}
	writeMySubscription(r, userID, sub.ID, next)
}

// ResumeSubscription undoes the customer's own scheduled cancel on a
// reversible rail before the paid period ends, and answers the subscription.
func ResumeSubscription(r *httprequest.Request) {
	userID, sub, ok := ownSubscription(r)
	if !ok {
		return
	}
	if !resume(r, sub, intents.OriginUser) {
		return
	}
	writeMySubscription(r, userID, sub.ID, nil)
}

// AdminResumeSubscription is the merchant's resume of a subscription.
func AdminResumeSubscription(r *httprequest.Request) {
	id, ok := subscriptionIDParam(r)
	if !ok {
		return
	}
	sub, err := r.State.SubscriptionRepo.GetByID(r.Request.Context(), id)
	if err != nil {
		writeSubscriptionLoadError(r, err)
		return
	}
	if !resume(r, sub, intents.OriginAdmin) {
		return
	}
	writeMerchantSubscription(r, sub.ID)
}

// AdminCancelSubscriptionRequest is the merchant's cancel body.
type AdminCancelSubscriptionRequest = billing.CancelSubscriptionParams

// AdminCancelSubscription is the merchant's cancel; it answers the
// subscription.
func AdminCancelSubscription(r *httprequest.Request) {
	id, ok := subscriptionIDParam(r)
	if !ok {
		return
	}
	var req AdminCancelSubscriptionRequest
	if !r.BindJSON(&req) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	sub, err := svc.CancelSubscription(r.Request.Context(), billing.SubscriptionID(id), req)
	if err != nil {
		writeRefusal(r, err, "failed to cancel subscription")
		return
	}
	r.SuccessJSON(sub)
}

// AdminUpdateSubscription handles PATCH /v1/subscriptions/{id}.
func AdminUpdateSubscription(r *httprequest.Request) {
	id, ok := subscriptionIDParam(r)
	if !ok {
		return
	}
	var req billing.UpdateSubscriptionParams
	if !r.BindJSON(&req) {
		return
	}
	svc, ok := billingService(r)
	if !ok {
		return
	}
	sub, err := svc.UpdateSubscription(r.Request.Context(), billing.SubscriptionID(id), req)
	if err != nil {
		writeRefusal(r, err, "failed to update subscription")
		return
	}
	r.SuccessJSON(sub)
}

// resume restores a resumable subscription, writing the refusal when it is
// not resumable or the resume fails. origin is who asked.
func resume(r *httprequest.Request, sub *models.Subscription, origin intents.Origin) bool {
	now := r.Clock.Now()
	if !subscriptions.Resumable(sub, now) {
		switch {
		case sub.Status != models.StatusEnded && !sub.CancelAtPeriodEnd:
			r.ErrorCode(billing.CodeInvalidParam, "subscription is not canceled")
		case sub.CancelFinal():
			r.ErrorCode(billing.CodeInvalidParam, subscriptions.ErrNotResumable.Error())
		case subscriptions.CancelModeFor(sub, now) != subscriptions.CancelModeReversible:
			r.ErrorCode(billing.CodeInvalidParam, "resume unsupported for rail")
		default:
			r.ErrorCode(billing.CodeInvalidParam, subscriptions.ErrNotResumable.Error())
		}
		return false
	}
	ctx := db.WithPSPID(r.Request.Context(), sub.PspID)
	if r.State.SubscriptionLifecycleService == nil {
		r.ErrorCode(billing.CodeServiceUnavailable, "subscriptions are not configured")
		return false
	}
	var err error
	switch {
	case sub.Rail == models.RailSolana:
		if refusal := solanaResumeRefusal(ctx, r, sub); refusal != nil {
			r.APIError(refusal)
			return false
		}
		_, err = r.State.SubscriptionLifecycleService.ResumeMembership(ctx, &subscriptions.ResumeMembershipParams{SubscriptionID: sub.ID})
	case sub.CollectionPolicy == models.CollectionPolicyEngine:
		_, err = r.State.SubscriptionLifecycleService.ResumeMembership(ctx, &subscriptions.ResumeMembershipParams{SubscriptionID: sub.ID})
	case intents.StripeOwned(sub):
		err = resumeStripe(ctx, r, sub, origin)
	case rails.IsNMI(sub.Rail):
		err = resumeNMI(ctx, r, sub)

	default:
		r.ErrorCode(billing.CodeInvalidParam, "resume unsupported for rail")
		return false
	}
	if err != nil {
		writeRefusal(r, err, "failed to resume subscription")
		return false
	}
	return true
}

// resumeStripe resumes a subscription Stripe bills: the local resume and the
// Stripe resume operation (cancel_at_period_end false) commit together, then
// the operation runs here; one that cannot finish now its worker carries out.
// A resume Stripe could not be told of now is refused before anything
// commits: provider writes off, or Stripe not configured for its PSP. Staff
// read why; a customer reads the customer-safe refusal, and why goes to the
// log.
func resumeStripe(ctx context.Context, r *httprequest.Request, sub *models.Subscription, origin intents.Origin) error {
	refuse := func(code billing.ErrorCode, why string) error {
		if origin != intents.OriginUser {
			return apperr.New(http.StatusServiceUnavailable, code, why)
		}
		r.Log.WarnContext(ctx, "customer resume refused", "subscription_id", sub.ID, "reason", why)
		return checkout.ErrProviderWritesDisabled
	}
	if posture := (controls.View{DB: r.State.DB}).Posture(ctx, sub.MerchantID); posture.ReadOnly() {
		return refuse(billing.CodeProviderWritesDisabled, "provider writes are off, so Stripe cannot be told of the resume: "+posture.Reason)
	}
	checker, ok := rails.As[rails.WriteReadinessChecker](r.State.Rails, models.RailStripe)
	if !ok {
		return refuse(billing.CodeProviderWritesDisabled, "stripe configuration is not available")
	}
	if err := checker.CheckWritable(ctx, rails.PSPTarget{MerchantID: billing.MerchantID(sub.MerchantID), ID: sub.PspID, Rail: models.RailStripe}); err != nil {
		if errors.Is(err, rails.ErrProviderReadOnly) {
			return refuse(billing.CodeProviderWritesDisabled, "the Stripe key cannot write, so Stripe cannot be told of the resume: "+strings.TrimPrefix(err.Error(), rails.ErrProviderReadOnly.Error()+": "))
		}
		if origin == intents.OriginUser {
			return refuse(billing.CodeProviderWritesDisabled, err.Error())
		}
		return err
	}
	var operation uuid.UUID
	_, err := r.State.SubscriptionLifecycleService.ResumeMembership(ctx, &subscriptions.ResumeMembershipParams{SubscriptionID: sub.ID,
		Within: func(ctx context.Context, tx pgx.Tx, resumed *models.Subscription, canceledAt time.Time) error {
			store := intents.NewStore(r.State.DB.NewWithPgxTx(tx))
			// A cancel that never reached Stripe is undone before it is sent.
			if _, err := store.SupersedeBySubject(ctx, intents.TypeProviderCancel, resumed.ID, "a later resume undoes it"); err != nil {
				return err
			}
			row, err := store.Enqueue(ctx, intents.EnqueueParams{
				MerchantID: resumed.MerchantID, Provider: string(models.RailStripe), IntentType: intents.TypeStripeResumeSubscription,
				SubscriptionID: &resumed.ID, PspID: resumed.PspID, Payload: intents.StripeResumePayload{RailSubscriptionID: resumed.RailSubscriptionID},
				IdempotencyKey: intents.StripeResumeIdempotencyKey(resumed.ID, canceledAt), NextAttemptAt: r.Clock.Now(), Origin: origin, OriginReason: "subscription resumed", Inline: true,
			})
			operation = row.ID
			return err
		}})
	if err != nil {
		return err
	}
	if _, err := r.State.IntentRunner().ExecuteFirstByID(ctx, operation); err != nil {
		r.Log.WarnContext(ctx, "the Stripe resume did not run with the request; its worker carries it out", logx.Err(err), "subscription_id", sub.ID)
	}
	return nil
}

// solanaResumeRefusal refuses resuming a subscription its subscriber also
// canceled in their wallet: the program would refuse the next pull.
func solanaResumeRefusal(ctx context.Context, r *httprequest.Request, sub *models.Subscription) *api.APIError {
	if r.State.SolanaRPCResolver == nil {
		return api.Coded(billing.CodeServiceUnavailable, "Solana recurring billing is not configured")
	}
	row, err := solanasubs.NewSolanaSubscriptionRepo(r.State.DB).GetBySubscriptionID(ctx, sub.ID)
	if err != nil {
		if db.IsNotFound(err) {
			return api.Coded(billing.CodeInvalidParam, "resume unsupported: the subscription has no on-chain record")
		}
		return api.Coded(billing.CodeInternalError, "failed to load the on-chain subscription")
	}
	renewable, err := recurring.RenewableOnChain(ctx, r.State.SolanaRPCResolver.ChainReader(), row)
	if err != nil {
		if refusal := solanaUnavailable(r.Log, err); refusal != nil {
			return refusal
		}
		r.Log.WarnContext(ctx, "solana: resume could not read the on-chain subscription", "detail", logx.RedactSecrets(err.Error()))
		return api.Coded(billing.CodeSolanaRPCUnavailable, "Solana RPC is temporarily unavailable; please retry")
	}
	if !renewable {
		return api.Coded(billing.CodeInvalidParam, "the subscription was canceled in the customer's wallet, so it ends with its paid period; subscribe again to continue")
	}
	return nil
}

// resumeNMI undoes an NMI cancel inside its undo window. The NMI schedule was
// never deleted (the delete is deferred), so nothing is sent to NMI: the
// pending delete intent is superseded, the subscription and its paid access
// are restored, and the deferred-delete schedule is cleared. The status flip
// to active is the guard that counts: the intent executor re-reads it and
// supersedes the delete on its own if the supersede here missed.
func resumeNMI(ctx context.Context, r *httprequest.Request, sub *models.Subscription) error {
	_, err := r.State.SubscriptionLifecycleService.ReactivateMembership(ctx, &subscriptions.ReactivateMembershipParams{
		Rail:                sub.Rail,
		RailSubscriptionID:  sub.RailSubscriptionID,
		CurrentPeriodEndsAt: sub.CurrentPeriodEndsAt,
		// A canceled subscription is terminal to the lifecycle guard; the
		// Resumable predicate, read again under the lock, is the gate.
		AllowTerminalReactivation: true,
		// Under the lock the deferred delete's last check takes: one that may
		// have reached NMI refuses the resume; one that has not is superseded
		// and the marker cleared with the reactivation.
		Guard: func(ctx context.Context, d *db.DB, locked *models.Subscription) error {
			if !subscriptions.Resumable(locked, r.Clock.Now()) {
				return subscriptions.ErrNotResumable
			}
			underway, err := d.Gen(ctx).SubscriptionNMIDeleteUnderway(ctx, gen.SubscriptionNMIDeleteUnderwayParams{MerchantID: locked.MerchantID, SubscriptionID: locked.ID, RailSubscriptionID: locked.RailSubscriptionID})
			if err != nil {
				return err
			}
			if underway {
				return subscriptions.ErrNotResumable
			}
			if _, err := intents.NewStore(d).SupersedeBySubject(ctx, intents.TypeProviderCancel, locked.ID, "cancellation undone (resume) for customer "+locked.CustomerID.String()); err != nil {
				return fmt.Errorf("supersede the deferred NMI delete: %w", err)
			}
			locked.DeletionScheduledAt = nil
			return nil
		},
	})
	if err != nil {
		return fmt.Errorf("reactivate NMI subscription: %w", err)
	}
	return nil
}

// subscriptionIDParam reads the {id} path parameter.
func subscriptionIDParam(r *httprequest.Request) (uuid.UUID, bool) {
	id, err := billing.ParseSubscriptionID(r.Param("id"))
	if err != nil || id.IsZero() {
		r.APIError(api.Coded(billing.CodeInvalidParam, "invalid subscription ID").WithParam("id"))
		return uuid.Nil, false
	}
	return id.UUID(), true
}

// ownSubscription loads the {id} subscription when it is the signed-in
// customer's; another customer's subscription is not found.
func ownSubscription(r *httprequest.Request) (string, *models.Subscription, bool) {
	user := r.GetUser()
	if user == nil || strings.TrimSpace(user.ID) == "" {
		r.ErrorCode(billing.CodeAuthenticationRequired, "User authentication required")
		return "", nil, false
	}
	id, ok := subscriptionIDParam(r)
	if !ok {
		return "", nil, false
	}
	sub, err := r.State.SubscriptionRepo.GetByID(r.Request.Context(), id)
	if err != nil {
		writeSubscriptionLoadError(r, err)
		return "", nil, false
	}
	if sub.CustomerID.String() != user.ID {
		writeRefusal(r, subscriptions.ErrSubscriptionNotFound, "subscription not found")
		return "", nil, false
	}
	return user.ID, sub, true
}

func writeSubscriptionLoadError(r *httprequest.Request, err error) {
	if db.IsNotFound(err) {
		err = subscriptions.ErrSubscriptionNotFound
	}
	writeRefusal(r, err, "failed to load subscription")
}

// writeMySubscription answers the customer's subscription as GET
// /v1/me/subscriptions/{id} serves it, with an optional next action.
func writeMySubscription(r *httprequest.Request, userID string, id uuid.UUID, next *billing.NextAction) {
	out, ok := mySubscription(r, userID, id)
	if !ok {
		return
	}
	out.NextAction = next
	r.SuccessJSON(out)
}

func mySubscription(r *httprequest.Request, userID string, id uuid.UUID) (billing.Subscription, bool) {
	subscription, err := r.State.CustomerSubscriptionService.GetCustomerSubscriptionByID(r.Request.Context(), userID, id)
	if err != nil {
		if errors.Is(err, subscriptions.ErrSubscriptionNotFound) {
			writeRefusal(r, err, "subscription not found")
		} else {
			r.InternalError("failed to retrieve subscription", err)
		}
		return billing.Subscription{}, false
	}
	customer, ok := selfAccountCustomer(r)
	if !ok {
		return billing.Subscription{}, false
	}
	svc, ok := billingService(r)
	if !ok {
		return billing.Subscription{}, false
	}
	view, err := subscription.View()
	if err != nil {
		r.InternalError("failed to show the subscription", err)
		return billing.Subscription{}, false
	}
	one := []billing.Subscription{view}
	if err := svc.SubscriptionMandates(r.Request.Context(), one); err != nil {
		r.InternalError("failed to read subscription mandates", err)
		return billing.Subscription{}, false
	}
	out := one[0]
	if out.Recovery, err = svc.SubscriptionRecovery(r.Request.Context(), customer, id); err != nil {
		r.InternalError("subscription recovery unavailable", err)
		return billing.Subscription{}, false
	}
	return out, true
}

// writeMerchantSubscription answers the subscription as GET
// /v1/subscriptions/{id} serves it.
func writeMerchantSubscription(r *httprequest.Request, id uuid.UUID) {
	svc, ok := billingService(r)
	if !ok {
		return
	}
	sub, err := svc.GetSubscription(r.Request.Context(), billing.SubscriptionID(id))
	if err != nil {
		writeRefusal(r, err, "failed to load subscription")
		return
	}
	r.SuccessJSON(sub)
}
