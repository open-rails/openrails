package stripe

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// refundAdapter reuses the intent's idempotency key during Stripe's retention
// window. The verifier finds receipts by the metadata copy of that key and can
// settle them after the safe replay window closes.
type refundAdapter struct {
	intents.RefundReservations
	Rails  railresolve.Source
	Stripe *subscriptions.StripeRefundService
}

// NewRefundAdapter constructs the Stripe RefundAdapter.
func NewRefundAdapter(d *db.DB, rails railresolve.Source, clock clockwork.Clock, clients *stripeapi.Factory) intents.RefundAdapter {
	return &refundAdapter{
		RefundReservations: intents.RefundReservations{DB: d, Clock: clock},
		Rails:              rails,
		Stripe:             &subscriptions.StripeRefundService{StripeClients: clients, Rails: rails},
	}
}

func (*refundAdapter) Rail() string                { return string(models.RailStripe) }
func (*refundAdapter) KeepRelevantAfterSend() bool { return false }

func (a *refundAdapter) replaySafe(intent gen.BillingProviderIntent) bool {
	raw := intents.EvidenceString(intent, intents.RefundSentKey)
	if raw == "" {
		return true // never sent: Stripe holds no key to outlive
	}
	first, err := time.Parse(time.RFC3339Nano, raw)
	return err == nil && (intents.SubmissionHistory{First: first}).StripeReplaySafe(a.Clock.Now())
}

func (a *refundAdapter) BeforeFence(ctx context.Context, intent gen.BillingProviderIntent, p intents.RefundPayload) (any, *intents.Outcome) {
	if intent.Attempts > 1 && !a.replaySafe(intent) {
		out := a.Verify(ctx, intent, p)
		return nil, &out
	}
	_, secretKey, err := subscriptions.RequireStripeSecretKey(ctx, a.Rails)
	if err != nil {
		out := intents.ParkedBeforeEffect("stripe not configured: " + err.Error())
		return nil, &out
	}
	// Every gate that can hold the refund runs before its send fence: a held
	// refund stays unsent, so a chargeback releases it.
	if (controls.View{DB: a.DB}).Posture(ctx, intent.MerchantID).ReadOnly() {
		out := intents.ParkedBeforeEffect("stripe provider writes blocked (readonly write posture)")
		return nil, &out
	}
	if err := a.Stripe.StripeClients.WriteDisarmed(ctx, secretKey); err != nil {
		out := intents.UnprovenBeforeEffect(intent, "stripe refund held by sandbox posture gate: "+err.Error())
		return nil, &out
	}
	return nil, nil
}

func (a *refundAdapter) Send(ctx context.Context, intent gen.BillingProviderIntent, p intents.RefundPayload, fence intents.SendFence, _ any) intents.Outcome {
	// Another claim's fence: its key is sent again only while Stripe holds it,
	// so the two are one refund; past that it is read back.
	if !fence.First && !(intents.SubmissionHistory{First: fence.At}).StripeReplaySafe(a.Clock.Now()) {
		return a.Verify(ctx, intent, p)
	}
	result, err := a.Stripe.CreateRefund(ctx, subscriptions.RefundParams{
		ChargeID:       p.ProviderTarget,
		Amount:         p.AmountCents,
		Reason:         refundReasonForStripe(p),
		IdempotencyKey: intent.IdempotencyKey,
	})
	if err != nil {
		// A refusal before the wire, or Stripe's 401 to the key, sent
		// nothing: a fence this claim stamped is taken back.
		gated := func(out intents.Outcome) intents.Outcome {
			if fence.First {
				return a.Unsent(ctx, intent, out)
			}
			return out
		}
		if errors.Is(err, stripeapi.ErrProviderReadOnly) {
			return gated(intents.ParkedBeforeEffect("stripe provider writes blocked (readonly write posture)"))
		}
		if errors.Is(err, providerposture.ErrDisarmed) {
			return gated(intents.UnprovenBeforeEffect(intent, "stripe refund held by sandbox posture gate: "+err.Error()))
		}
		var apiErr *subscriptions.StripeAPICallError
		if errors.As(err, &apiErr) {
			switch {
			case apiErr.KeyConflict():
				// Another request under this key is running or ran: what it
				// did is read back by key, never released.
				return intents.Ambiguous("stripe refused the refund over its idempotency key: " + apiErr.Message)
			case apiErr.StatusCode == 429:
				return intents.Retryable("stripe rate limited: " + apiErr.Message)
			case apiErr.StatusCode >= 500:
				// Stripe answered 5xx: the refund may or may not exist.
				return intents.Ambiguous("stripe server error: " + apiErr.Message)
			default:
				// 4xx: a clean refusal (already refunded, charge disputed...).
				return a.Terminally(ctx, intent, p, "stripe refund refused: "+apiErr.Message, map[string]any{
					"status_code": apiErr.StatusCode,
				})
			}
		}
		return intents.Ambiguous("stripe refund outcome unknown: " + err.Error())
	}

	if strings.EqualFold(result.Status, "failed") || strings.EqualFold(result.Status, "canceled") {
		return a.Terminally(ctx, intent, p, "stripe refund failed: "+result.FailureReason, map[string]any{
			"provider_refund_id": result.ID,
			"failure_reason":     result.FailureReason,
		})
	}
	if !strings.EqualFold(result.Status, "succeeded") {
		return intents.Ambiguous("stripe refund has not succeeded: " + result.Status)
	}
	return a.Settle(ctx, intent, p, result.ID, map[string]any{"refund_status": result.Status})
}

func (a *refundAdapter) Verify(ctx context.Context, intent gen.BillingProviderIntent, p intents.RefundPayload) intents.Outcome {
	// A captured successful receipt is exact: settle from it instead of
	// depending on provider list visibility, whose miss would requeue the create
	// after the provider's idempotency window may have lapsed. An unreadable
	// reservation proves nothing either way — the provider read below decides.
	if ref, rerr := a.KnownReceipt(ctx, intent, p); rerr == nil && ref != "" {
		return a.Settle(ctx, intent, p, ref, map[string]any{"recovered_receipt": true})
	}
	result, found, err := a.Stripe.FindRefundByIdempotencyKey(ctx, p.ProviderTarget, intent.IdempotencyKey)
	if err != nil {
		return intents.Ambiguous("provider read failed: " + err.Error())
	}
	if !found {
		if !a.replaySafe(intent) {
			reason := "refund not visible and the safe Stripe replay window has closed"
			a.RaiseUnresolved(ctx, intent, p, reason, "Stripe", "charge", "re_ refund id")
			return intents.Ambiguous(reason)
		}
		return intents.Retryable("refund not visible; retry through provider-enforced idempotency key")
	}
	if strings.EqualFold(result.Status, "failed") || strings.EqualFold(result.Status, "canceled") {
		return a.Terminally(ctx, intent, p, "stripe refund failed post-create: "+result.FailureReason, map[string]any{
			"provider_refund_id": result.ID,
			"failure_reason":     result.FailureReason,
		})
	}
	if !strings.EqualFold(result.Status, "succeeded") {
		return intents.Ambiguous("stripe refund has not succeeded: " + result.Status)
	}
	return a.Settle(ctx, intent, p, result.ID, map[string]any{"refund_status": result.Status, "verified_existing": true})
}

// Resolve closes a Stripe refund its verifier cannot settle. A receipt must be
// a succeeded refund of the original charge for the reserved amount; a release
// needs the replay window closed and Stripe listing no refund of the charge
// that OpenRails has not recorded. It never sends the refund again.
func (a *refundAdapter) Resolve(ctx context.Context, intent gen.BillingProviderIntent, p intents.RefundPayload, resolution intents.Resolution) (intents.Outcome, error) {
	ref, err := a.KnownReceipt(ctx, intent, p)
	if err != nil {
		return intents.Outcome{}, err
	}
	if ref != "" {
		return intents.Outcome{}, intents.RejectResolution("operation already holds refund receipt %s; its verifier completes it", ref)
	}
	if !resolution.NotExecuted {
		re, err := a.Stripe.GetRefund(ctx, resolution.ProviderReference)
		if err != nil {
			return intents.Outcome{}, intents.RejectResolution("read Stripe refund %s: %v", resolution.ProviderReference, err)
		}
		if err := confirmStripeRefund(re, p); err != nil {
			return intents.Outcome{}, intents.RejectResolution("%v", err)
		}
		// Another refund of the same charge and amount is no receipt of this
		// one: closing on it would mark this refund paid and never send it.
		if err := a.unclaimedRefund(ctx, intent, p, re); err != nil {
			return intents.Outcome{}, err
		}
		if err := a.Finalize(ctx, intent, p, re.ID); err != nil {
			return intents.AmbiguousWithEvidence("confirmed refund retained but local finalization failed: "+err.Error(), map[string]any{"provider_refund_id": re.ID}), nil
		}
		return intents.Succeeded(map[string]any{"provider_refund_id": re.ID}), nil
	}
	if a.replaySafe(intent) {
		return intents.Outcome{}, intents.RejectResolution("Stripe still holds this refund's idempotency key; its verifier settles or resends it")
	}
	original, err := a.Payments().GetByID(ctx, p.OriginalPaymentID)
	if err != nil {
		return intents.Outcome{}, intents.RejectResolution("load original payment: %v", err)
	}
	refunds, err := a.Stripe.ListChargeRefunds(ctx, p.ProviderTarget)
	if err != nil {
		return intents.Outcome{}, intents.RejectResolution("read Stripe refunds: %v", err)
	}
	lookup := ctx
	if original.PspID != nil {
		lookup = db.WithPSPID(ctx, *original.PspID)
	}
	for _, re := range refunds {
		if re.Metadata[subscriptions.StripeRefundMetadataKey] == intent.IdempotencyKey {
			return intents.Outcome{}, intents.RejectResolution("Stripe shows this operation's refund %s; resolve with --receipt %s", re.ID, re.ID)
		}
		if strings.EqualFold(re.Status, "failed") || strings.EqualFold(re.Status, "canceled") {
			continue
		}
		if _, err := a.Payments().GetByPSPTransactionID(lookup, original.Rail, re.ID); db.IsNotFound(err) {
			return intents.Outcome{}, intents.RejectResolution("Stripe lists refund %s of this charge that OpenRails has not recorded; if it is this refund, resolve with --receipt %s", re.ID, re.ID)
		} else if err != nil {
			return intents.Outcome{}, intents.RejectResolution("look up Stripe refund %s: %v", re.ID, err)
		}
	}
	return a.Terminally(ctx, intent, p, "operator attested release; Stripe lists no unrecorded refund of the charge", map[string]any{"operator_resolution": intents.OperatorResolutionRecord(ctx)}), nil
}

// unclaimedRefund refuses a receipt OpenRails already recorded, or one
// another operation created (its idempotency key in the refund's metadata).
func (a *refundAdapter) unclaimedRefund(ctx context.Context, intent gen.BillingProviderIntent, p intents.RefundPayload, re *subscriptions.RefundResult) error {
	original, err := a.Payments().GetByID(ctx, p.OriginalPaymentID)
	if err != nil {
		return intents.RejectResolution("load original payment: %v", err)
	}
	lookup := ctx
	if original.PspID != nil {
		lookup = db.WithPSPID(ctx, *original.PspID)
	}
	recorded, err := a.Payments().GetByPSPTransactionID(lookup, original.Rail, re.ID)
	switch {
	case err == nil:
		return intents.RejectResolution("OpenRails already recorded Stripe refund %s as payment %s; it is not this operation's receipt", re.ID, billing.PaymentID(recorded.ID))
	case !db.IsNotFound(err):
		return intents.RejectResolution("look up Stripe refund %s: %v", re.ID, err)
	}
	if key := re.Metadata[subscriptions.StripeRefundMetadataKey]; key != "" && key != intent.IdempotencyKey {
		return intents.RejectResolution("Stripe refund %s is another OpenRails refund's (%s), not this operation's", re.ID, key)
	}
	return nil
}

// confirmStripeRefund checks that re is a succeeded refund of the payload's
// charge for its amount and currency.
func confirmStripeRefund(re *subscriptions.RefundResult, p intents.RefundPayload) error {
	target := strings.TrimSpace(p.ProviderTarget)
	of := re.ChargeID
	if strings.HasPrefix(target, "pi_") {
		of = re.PaymentIntent
	}
	switch {
	case of != target:
		return fmt.Errorf("Stripe refund %s is not a refund of %s", re.ID, target)
	case !strings.EqualFold(re.Status, "succeeded"):
		return fmt.Errorf("Stripe refund %s is %s, not succeeded", re.ID, re.Status)
	case p.AmountCents > 0 && moneyutil.Cents(re.Amount) != p.AmountCents:
		return fmt.Errorf("Stripe refund %s returned %s, not the reserved %s", re.ID, moneyutil.FormatRailMinor(moneyutil.Cents(re.Amount), p.Currency), moneyutil.FormatRailMinor(p.AmountCents, p.Currency))
	case !strings.EqualFold(re.Currency, p.Currency):
		return fmt.Errorf("Stripe refund %s is in %s, not %s", re.ID, strings.ToUpper(re.Currency), p.Currency)
	}
	return nil
}

// refundReasonForStripe is the reason Stripe is told: a refund answering an
// issuer's fraud report is fraudulent there, which Radar learns from.
func refundReasonForStripe(p intents.RefundPayload) string {
	switch p.RefundReason {
	case billing.RefundFraudWarning, billing.RefundFraudulent:
		return "fraudulent"
	case billing.RefundDuplicate:
		return "duplicate"
	case billing.RefundRequestedByCustomer:
		return "requested_by_customer"
	}
	return p.Reason
}
