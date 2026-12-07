package stripe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// StripeResumeHandler reads, then resumes, through the cancel's Stripe reads
// and writes:
//
//   - relevance: applies while the local subscription is not canceled again;
//     a later cancel supersedes it.
//   - execute: read first. A subscription not set to cancel needs nothing; one
//     Stripe ended cannot be resumed (terminal). Otherwise
//     cancel_at_period_end is set false.
//   - an uncertain write is resolved by the verifier's read, never resent blind.
type StripeResumeHandler struct {
	stripeSubClient
	Policy intents.BackoffPolicy
}

func NewStripeResumeHandler(d *db.DB, rails railresolve.Source, clients *stripeapi.Factory, clock clockwork.Clock) *StripeResumeHandler {
	return &StripeResumeHandler{stripeSubClient: stripeSubClient{DB: d, Rails: rails, Clients: clients, Clock: clock}, Policy: intents.DefaultBackoff}
}

func (h *StripeResumeHandler) Type() string                         { return intents.TypeStripeResumeSubscription }
func (h *StripeResumeHandler) Backoff(attempts int32) time.Duration { return h.Policy.Delay(attempts) }

func (h *StripeResumeHandler) CheckRelevance(ctx context.Context, intent gen.BillingAction) (intents.Relevance, error) {
	sub, err := h.loadSubscription(ctx, intent)
	if err != nil {
		if db.IsNotFound(err) {
			return intents.SupersededBy("subscription row no longer exists"), nil
		}
		return intents.Relevance{}, err
	}
	if sub.Status == models.StatusCanceled || sub.CancelAtPeriodEnd {
		return intents.SupersededBy("subscription canceled again"), nil
	}
	return awaitEarlierStripeWrite(ctx, h.DB, intent, h.Clock)
}

func (h *StripeResumeHandler) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	_, key, err := RequireStripeSecretKey(ctx, h.Rails)
	if err != nil {
		return intents.ParkedBeforeEffect("stripe not configured: " + err.Error())
	}
	sub, err := h.loadSubscription(ctx, intent)
	if err != nil {
		return intents.Retryable("load subscription: " + err.Error())
	}
	psid := strings.TrimSpace(sub.RailSubscriptionID)
	if psid == "" {
		return intents.Succeeded(map[string]any{"no_rail_subscription_id": true})
	}
	rec, err := h.probe(ctx, key, psid)
	if err != nil {
		if errors.Is(err, stripeapi.ErrKeyRefused) {
			if intent.Attempts >= stripeCancelDenialMaxAttempts {
				return intents.Terminal("stripe read before resume refused credentials after bounded retries: " + err.Error())
			}
			return intents.Retryable("stripe read before resume refused credentials: " + err.Error())
		}
		return intents.Retryable("stripe read before resume failed: " + err.Error())
	}
	if outcome, settled := stripeResumeSettled(psid, rec); settled {
		return outcome
	}
	status, _, msg, err := h.write(ctx, key, http.MethodPost, psid, url.Values{"cancel_at_period_end": {"false"}}, intent.IdempotencyKey+":resume")
	return h.classifyResumeWrite(ctx, intent, key, psid, status, msg, err)
}

func (h *StripeResumeHandler) classifyResumeWrite(ctx context.Context, intent gen.BillingAction, key, psid string, status int, msg string, err error) intents.Outcome {
	switch {
	case errors.Is(err, stripeapi.ErrProviderReadOnly):
		return intents.ParkedBeforeEffect("stripe provider writes blocked (readonly write posture)")
	case errors.Is(err, providerposture.ErrDisarmed):
		return intents.UnprovenBeforeEffect(intent, "stripe resume held by sandbox posture gate: "+err.Error())
	case err != nil:
		return intents.Ambiguous("stripe resume outcome unknown: " + err.Error())
	case status < 300:
		return intents.Succeeded(map[string]any{"rail_subscription_id": psid, "cancel_at_period_end": false})
	case status == http.StatusTooManyRequests:
		return intents.Retryable("stripe rate limited: " + msg)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		if intent.Attempts >= stripeCancelDenialMaxAttempts {
			return intents.Terminal(fmt.Sprintf("stripe refused the resume after bounded retries (%d): %s", status, msg))
		}
		return intents.Retryable(fmt.Sprintf("stripe refused the resume (%d): %s", status, msg))
	case status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusConflict:
		// A permanent 4xx refusal may reflect a concurrent state change (ended
		// or already resumed); re-read once to settle. If the re-read itself
		// fails, stay Ambiguous; only fail terminally once confirmed unsettled.
		// HTTP 409 Conflict (idempotency_key_in_use) stays Ambiguous.
		rec, perr := h.probe(ctx, key, psid)
		if perr != nil {
			return intents.Ambiguous(fmt.Sprintf("stripe resume answered %d; status check failed: %v", status, perr))
		}
		if outcome, settled := stripeResumeSettled(psid, rec); settled {
			return outcome
		}
		return intents.Terminal(fmt.Sprintf("stripe refused the resume (%d): %s", status, msg))
	default:
		return intents.Ambiguous(fmt.Sprintf("stripe resume answered %d: %s", status, msg))
	}
}

// Verify reads: billing on is success; still set to cancel means the resume
// did not apply and may be retried.
func (h *StripeResumeHandler) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	_, key, err := RequireStripeSecretKey(ctx, h.Rails)
	if err != nil {
		return intents.Ambiguous("stripe not configured; cannot verify: " + err.Error())
	}
	sub, err := h.loadSubscription(ctx, intent)
	if err != nil {
		return intents.Ambiguous("load subscription: " + err.Error())
	}
	psid := strings.TrimSpace(sub.RailSubscriptionID)
	if psid == "" {
		return intents.Succeeded(map[string]any{"no_rail_subscription_id": true})
	}
	rec, err := h.probe(ctx, key, psid)
	if err != nil {
		return intents.Ambiguous("stripe read failed: " + err.Error())
	}
	if outcome, settled := stripeResumeSettled(psid, rec); settled {
		return outcome
	}
	return intents.Retryable("subscription still set to cancel at Stripe; resume verified not applied")
}

// stripeInvoiceWait is how long a Stripe cancel or resume waits for an earlier
// one of its subscription before it looks again.
const stripeInvoiceWait = time.Minute

// awaitEarlierStripeWrite keeps a Stripe cancel or resume unattempted while
// one of the same subscription committed before it is in flight or
// unresolved, so they reach Stripe in the order they were committed.
func awaitEarlierStripeWrite(ctx context.Context, d *db.DB, intent gen.BillingAction, clock clockwork.Clock) (intents.Relevance, error) {
	if intent.SubscriptionID == nil {
		return intents.StillRelevant(), nil
	}
	waiting, err := d.Gen(ctx).HasEarlierStripeScheduleWrite(ctx, gen.HasEarlierStripeScheduleWriteParams{
		MerchantID: intent.MerchantID, SubscriptionID: *intent.SubscriptionID, CreatedAt: intent.CreatedAt, ID: intent.ID,
	})
	if err != nil {
		return intents.Relevance{}, fmt.Errorf("read earlier Stripe operations of the subscription: %w", err)
	}
	if waiting {
		return intents.WaitUntil("an earlier Stripe cancel or resume of the subscription is unresolved", timeutil.FirstClock(clock).Now().Add(stripeInvoiceWait)), nil
	}
	return intents.StillRelevant(), nil
}

// stripeResumeSettled is what a read alone answers: Stripe bills the
// subscription on (resumed), or ended it (nothing to resume).
func stripeResumeSettled(psid string, rec StripeLivenessRecord) (intents.Outcome, bool) {
	switch {
	case !rec.Found, rec.Status == "canceled", rec.Status == "incomplete_expired":
		return intents.TerminalWithEvidence("stripe ended the subscription; nothing to resume", map[string]any{"rail_subscription_id": psid, "stripe_status": rec.Status, "found": rec.Found}), true
	case !rec.CancelAtPeriodEnd:
		return intents.Succeeded(map[string]any{"rail_subscription_id": psid, "stripe_status": rec.Status, "cancel_at_period_end": false}), true
	}
	return intents.Outcome{}, false
}
