package handlers

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/http/middleware"
	httprequest "github.com/open-rails/openrails/internal/http/request"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/abuse"
)

// Every card save, purchase and confirmation consults the failure ledger
// before the provider sees the card, and every refused card is counted.

func cardAttemptLedger(r *httprequest.Request) (*abuse.FailureLedger, uuid.UUID, bool) {
	if r == nil || r.State == nil || r.State.CardFailureLedger == nil {
		return nil, uuid.Nil, false
	}
	id, ok := merchant.FromContext(r.Request.Context())
	if !ok || id.IsZero() {
		return nil, uuid.Nil, false
	}
	return r.State.CardFailureLedger, id.UUID(), true
}

// refuseBlockedCardAttempt answers 429 when the customer, the client address,
// or (in attack mode) any recently failing subject is blocked. Saved cards
// bypass it when the customer has no declines in either window.
func refuseBlockedCardAttempt(r *httprequest.Request, customerID string, saved bool) bool {
	ledger, merchantID, ok := cardAttemptLedger(r)
	if !ok {
		return false
	}
	if saved && !ledger.HasFailures(r.Request.Context(), merchantID, abuse.CustomerSubject(customerID)) {
		return false
	}
	wait, blocked := ledger.Blocked(r.Request.Context(), merchantID, abuse.CustomerSubject(customerID), abuse.AddressSubject(r.ClientIP()))
	if !blocked {
		return false
	}
	writeCardAttemptsBlocked(r, wait)
	return true
}

func writeCardAttemptsBlocked(r *httprequest.Request, wait time.Duration) {
	r.APIError(cardAttemptsBlocked(wait))
}

func cardAttemptsBlocked(wait time.Duration) *api.APIError {
	out := api.NewAPIError(http.StatusTooManyRequests, billing.ErrorTypeRateLimit, billing.CodeCardAttemptsBlocked,
		"Too many declined card attempts. Try again later.")
	out.RetryAfter = max(wait, time.Second)
	return out
}

// noteCardDecline counts a customer's refused card in the failure ledger; the
// operation's runner counts its captcha subjects.
func noteCardDecline(r *httprequest.Request, customerID string) {
	if ledger, merchantID, ok := cardAttemptLedger(r); ok {
		ledger.Record(r.Request.Context(), merchantID, abuse.CustomerSubject(customerID), abuse.AddressSubject(r.ClientIP()), abuse.MerchantSubject)
	}
}

// recordCardFailure counts one card the provider refused: against subjects in
// the ledger, then against this request's captcha subjects, with the ledger's
// attack verdict.
func recordCardFailure(r *httprequest.Request, subjects ...string) {
	if r == nil || r.State == nil {
		return
	}
	ctx := r.Request.Context()
	attack := false
	if ledger, merchantID, ok := cardAttemptLedger(r); ok {
		ledger.Record(ctx, merchantID, subjects...)
		if r.State.CardAbuseGuard != nil {
			attack = ledger.AttackMode(ctx, merchantID)
		}
	}
	id, _ := merchant.FromContext(ctx)
	r.State.CardAbuseGuard.RecordChargeFailure(ctx, id.UUID(), middleware.SubjectKeysFromContext(ctx), attack)
}
