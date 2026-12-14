package nmi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
)

// resolveIntentClient arms the intent merchant's NMI client from the armed
// rail state: the stamped provenance account when present, else the
// merchant's pull scope. ok=false = no declared NMI account; err = declared
// but not armable (fail closed: the caller parks, never charges).
func resolveIntentClient(ctx context.Context, r NMIClientResolver, intent gen.BillingAction) (*nmiint.NMIClient, bool, error) {
	if r == nil {
		return nil, false, errors.New("nmi client resolver is not configured")
	}
	return r.ResolveNMIClient(ctx, intent.MerchantID, intent.PspID)
}

// refundAdapter executes refunds against NMI-backed rails. NMI has no
// request-level idempotency, so effectively-once rests on the ledger: one
// intent per caller operation, never blind-retried — any outcome that
// MIGHT have moved money parks as unknown_needs_verify. Recovery requires a
// captured operation receipt or explicit operator verification.
type refundAdapter struct {
	intents.RefundReservations
	// Resolver arms the intent merchant's NMI client from the armed rail
	// state at drain time.
	Resolver NMIClientResolver
}

// RefundReleaseWait is how long after its send an NMI refund the search does
// not show may be released: a stalled send can still land, and NMI's search
// can lag it.
const RefundReleaseWait = 2 * time.Hour

// NewRefundAdapter constructs the NMI RefundAdapter.
func NewRefundAdapter(d *db.DB, resolver NMIClientResolver, clock clockwork.Clock) intents.RefundAdapter {
	return &refundAdapter{
		RefundReservations: intents.RefundReservations{DB: d, Clock: clock},
		Resolver:           resolver,
	}
}

func (*refundAdapter) Rail() string                { return string(models.RailNMI) }
func (*refundAdapter) KeepRelevantAfterSend() bool { return false }

func (a *refundAdapter) BeforeFence(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload) (any, *intents.Outcome) {
	client, ok, err := resolveIntentClient(ctx, a.Resolver, intent)
	if err != nil {
		out := intents.BeforeEffect(intents.ParkedOn("nmi rail not armable (fail closed): "+err.Error(), err))
		return nil, &out
	}
	if !ok || client == nil {
		out := intents.ParkedBeforeEffect(fmt.Sprintf("nmi rail is not armed for provider %q", intent.Rail))
		return nil, &out
	}
	if client.ReadOnly {
		out := intents.ParkedBeforeEffect("nmi client is read-only (readonly write posture)")
		return nil, &out
	}
	if intent.Attempts > 1 {
		out := a.RecoverReceipt(ctx, intent, p)
		return nil, &out
	}
	// Every gate that can hold the refund runs before its send fence: a held
	// refund stays unsent, so a chargeback releases it.
	if err := client.RequireWrite(ctx); err != nil {
		var out intents.Outcome
		switch classifyNMIWriteError(err, nmiWriteReadOnly|nmiWriteDisarmed|nmiWriteCredentialsRejected) {
		case nmiWriteReadOnly:
			out = intents.ParkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
		case nmiWriteDisarmed:
			out = intents.UnprovenBeforeEffect(intent, "nmi refund held by sandbox posture gate: "+err.Error())
		case nmiWriteCredentialsRejected:
			out = nmiAuthDenialOutcome(intent, "nmi refund", err)
		default:
			out = intents.ParkedBeforeEffect("nmi refund not ready: " + err.Error())
		}
		return nil, &out
	}
	return client, nil
}

func (a *refundAdapter) Send(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload, fence intents.SendFence, prepared any) intents.Outcome {
	if !fence.First {
		// Another claim fenced it: that claim's send is read back, not repeated.
		return a.RecoverReceipt(ctx, intent, p)
	}
	client := prepared.(*nmiint.NMIClient)
	result, err := client.Refund(ctx, nmiint.RefundParams{TransactionID: p.ProviderTarget, Amount: p.AmountCents, Currency: p.Currency})
	if err != nil {
		switch classifyNMIWriteError(err, nmiWriteReadOnly|nmiWriteDisarmed|nmiWriteCredentialsRejected) {
		case nmiWriteReadOnly:
			return a.Unsent(ctx, intent, intents.ParkedBeforeEffect("nmi provider writes blocked (readonly write posture)"))
		case nmiWriteDisarmed:
			return a.Unsent(ctx, intent, intents.UnprovenBeforeEffect(intent, "nmi refund held by sandbox posture gate: "+err.Error()))
		case nmiWriteCredentialsRejected:
			return a.Unsent(ctx, intent, nmiAuthDenialOutcome(intent, "nmi refund", err))
		}
		var refusal *nmiint.V5Error
		if errors.As(err, &refusal) && refusal.Code != "" && refusal.Status >= 400 && refusal.Status < 500 {
			if refusal.Status == 429 {
				return a.Terminally(ctx, intent, p, "nmi refund refused: NMI rate limited the refund and nothing was refunded, so it can be requested again", map[string]any{"status_code": refusal.Status})
			}
			return a.Terminally(ctx, intent, p, "nmi refund refused: "+err.Error(), map[string]any{"status_code": refusal.Status})
		}
		var rejection *nmiint.CustomerVaultError
		if errors.Is(err, nmiint.ErrSaleRefused) && errors.As(err, &rejection) {
			return a.Terminally(ctx, intent, p, fmt.Sprintf("nmi refund refused by the gateway without processing it (response code %d)", rejection.ResponseCode), map[string]any{"response_code": rejection.ResponseCode})
		}
		if nmiint.RequiresVerification(err) {
			// Processor communication/duplicate responses do not prove the
			// refund did not land; releasing the reservation could refund twice.
			return intents.Ambiguous("nmi refund outcome unknown: " + err.Error())
		}
		var pmErr *nmiint.CustomerVaultError
		if errors.As(err, &pmErr) {
			// The gateway answered with a decline: the refund definitively did
			// not happen and re-sending the identical request cannot succeed.
			return a.Terminally(ctx, intent, p, "nmi refund declined: "+pmErr.Message, map[string]any{
				"response_code": pmErr.ResponseCode,
			})
		}
		// Transport-level failure: the refund MAY have been processed.
		return intents.Ambiguous("nmi refund outcome unknown: " + err.Error())
	}

	return a.Settle(ctx, intent, p, result.TransactionID, map[string]any{})
}

// Verify resumes known successful responses. NMI does not expose a caller
// operation key on refund actions: matching an amount can select an earlier
// partial refund, and absence in a read cannot prove a lost request never landed.
func (a *refundAdapter) Verify(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload) intents.Outcome {
	return a.RecoverReceipt(ctx, intent, p)
}

// Resolve accepts a confirmed receipt of the refund on the original sale, or
// an operator-attested release when NMI shows no unrecorded refunds of that sale
// and RefundReleaseWait has passed since its send.
// It never re-sends the refund.
func (a *refundAdapter) Resolve(ctx context.Context, intent gen.BillingAction, p intents.RefundPayload, resolution intents.Resolution) (intents.Outcome, error) {
	ref, err := a.KnownReceipt(ctx, intent, p)
	if err != nil {
		return intents.Outcome{}, err
	}
	if ref != "" {
		return intents.Outcome{}, intents.RejectResolution("operation already holds refund receipt %s; its verifier completes it", ref)
	}
	client, ok, err := resolveIntentClient(ctx, a.Resolver, intent)
	if err != nil || !ok || client == nil {
		return intents.Outcome{}, fmt.Errorf("nmi rail is not armed for provider %q: %v", intent.Rail, err)
	}
	if resolution.NotExecuted {
		reservation, err := a.Payments().GetByID(ctx, p.ReservationID)
		if err != nil {
			return intents.Outcome{}, intents.RejectResolution("load refund reservation: %v", err)
		}
		original, err := a.Payments().GetByID(ctx, p.OriginalPaymentID)
		if err != nil {
			return intents.Outcome{}, intents.RejectResolution("load original payment: %v", err)
		}
		ids, err := client.ReadRefundTransactions(ctx, p.ProviderTarget, reservation.CreatedAt.Add(-time.Hour).Truncate(time.Second))
		if err != nil {
			return intents.Outcome{}, intents.RejectResolution("read NMI refunds: %v", err)
		}
		lookup := ctx
		if original.PspID != nil {
			lookup = db.WithPSPID(ctx, *original.PspID)
		}
		for _, id := range ids {
			if _, err := a.Payments().GetByPSPTransactionID(lookup, models.Rail(models.DerefStr(original.Rail)), id); db.IsNotFound(err) {
				return intents.Outcome{}, intents.RejectResolution("NMI shows refund %s of this sale that OpenRails has not recorded; if it is this refund, resolve with --receipt %s", id, id)
			} else if err != nil {
				return intents.Outcome{}, intents.RejectResolution("look up NMI refund %s: %v", id, err)
			}
		}
		if sent, ok := intents.EvidenceTime(intent, intents.RefundSentKey); ok {
			if after := sent.Add(RefundReleaseWait); a.Clock.Now().Before(after) {
				return intents.Outcome{}, intents.RejectResolution("NMI's search may not show a refund sent at %s yet; release it after %s", sent.UTC().Format(time.RFC3339), after.UTC().Format(time.RFC3339))
			}
		}
		return a.Terminally(ctx, intent, p, "operator attested release; NMI shows no unrecorded refund of the sale", map[string]any{"operator_resolution": intents.OperatorResolutionRecord(ctx)}), nil
	}
	if err := client.ConfirmRefund(ctx, p.ProviderTarget, resolution.ProviderReference, p.AmountCents, p.Currency); err != nil {
		return intents.Outcome{}, intents.RejectResolution("%v", err)
	}
	if err := a.Finalize(ctx, intent, p, resolution.ProviderReference); err != nil {
		return intents.AmbiguousWithEvidence("confirmed refund retained but local finalization failed: "+err.Error(), map[string]any{"provider_refund_id": resolution.ProviderReference}), nil
	}
	return intents.Succeeded(map[string]any{"provider_refund_id": resolution.ProviderReference}), nil
}
