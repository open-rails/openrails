package intents

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/railresolve"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/modules/entitlements"

	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// TypeRefund is the rail-agnostic refund intent type; intent.Rail selects the
// rail adapter. The producer reserves a negative pending payment row; the
// handler's finalize completes it with the provider refund id on success (so
// the async drain repairs a producer that died mid-call) or releases it
// (status=failed) on a terminal refusal.
const (
	TypeRefund       = "refund"
	RefundUnresolved = incidents.OperationRefund
)

// RefundPayload is the stored payload for refund intents.
type RefundPayload struct {
	OriginalPaymentID uuid.UUID `json:"original_payment_id"`
	// ReservationID is the local negative pending payment row the finalize
	// completes (provider id recorded) or releases (terminal refusal).
	ReservationID uuid.UUID `json:"reservation_id"`
	// AmountCents is provider minor units (typed Cents), converted exactly
	// from the payment-currency native amount at the admin boundary.
	AmountCents moneyutil.Cents `json:"amount_cents"`
	Currency    string          `json:"currency"`
	Reason      string          `json:"reason,omitempty"`
	// RefundReason is why OpenRails refunds; it names the provider's reason.
	RefundReason billing.RefundReason `json:"refund_reason,omitempty"`
	RevokeAccess bool                 `json:"revoke_access"`
	// ProviderTarget is what the provider refunds against: the Stripe charge /
	// payment-intent id (ch_/pi_), the NMI transaction id of the original
	// payment, the CCBill subscription whose one charge it is.
	ProviderTarget string `json:"provider_target"`
	// ProviderTransactionID is the CCBill charge a subscription refund returns,
	// as evidence: DataLink's refund names no transaction.
	ProviderTransactionID string `json:"provider_transaction_id,omitempty"`
}

// RefundIdempotencyKey binds one caller operation to its original payment.
// Merchant scope is enforced by the intent ledger's unique key.
func RefundIdempotencyKey(paymentID uuid.UUID, clientKey string) string {
	return fmt.Sprintf("refund:%s:%x", paymentID, sha256.Sum256([]byte(strings.TrimSpace(clientKey))))
}

// refundReservations is the shared local-reservation surface of both refund
// handlers.
type refundReservations struct {
	DB    *db.DB
	Clock clockwork.Clock
}

func (r refundReservations) payments() *payments.PaymentService {
	return payments.NewPaymentService(r.DB, r.Clock)
}

// DecodeRefundPayload validates the accepted amount/currency and target for execution and portable replay.
func DecodeRefundPayload(intent gen.BillingProviderIntent) (RefundPayload, error) {
	var p RefundPayload
	if len(intent.Payload) == 0 {
		return p, errors.New("refund intent has no payload")
	}
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return p, fmt.Errorf("decode refund payload: %w", err)
	}
	if p.OriginalPaymentID == uuid.Nil || p.ReservationID == uuid.Nil || strings.TrimSpace(p.ProviderTarget) == "" || p.AmountCents <= 0 {
		return p, errors.New("refund payload is incomplete (original payment, reservation, provider target and amount are required)")
	}
	if _, ok := moneyutil.LookupCurrency(p.Currency); !ok || p.Currency == "" || p.Currency != strings.ToUpper(strings.TrimSpace(p.Currency)) {
		return p, errors.New("refund payload requires its canonical payment currency")
	}
	if err := moneyutil.RequireFiatCurrency(p.Currency); err != nil {
		return p, err
	}
	return p, nil
}

// checkRelevance: a refund intent applies while its local reservation is
// still open (pending). A completed reservation means the refund already
// finalized; a released/failed or deleted one means it was abandoned.
func (r refundReservations) checkRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error) {
	p, err := DecodeRefundPayload(intent)
	if err != nil {
		// Malformed payloads can never become executable; superseding surfaces
		// them in reconcile instead of re-parking forever.
		return SupersededBy("unusable refund intent: " + err.Error()), nil
	}
	reservation, err := r.payments().GetByID(ctx, p.ReservationID)
	if err != nil {
		if db.IsNotFound(err) {
			return SupersededBy("refund reservation no longer exists"), nil
		}
		return Relevance{}, err
	}
	switch strings.ToLower(strings.TrimSpace(reservation.Status)) {
	case payments.PaymentStatusPendingValue:
		return StillRelevant(), nil
	case payments.PaymentStatusSucceededValue, "":
		return SupersededBy("refund reservation already completed"), nil
	default:
		return SupersededBy(fmt.Sprintf("refund reservation released (status=%s)", reservation.Status)), nil
	}
}

// finalize completes the reservation with the provider refund id. Idempotent:
// an already-completed reservation is left alone. Metadata is carried over
// from the reservation (CompleteRefundReservation replaces it wholesale) with
// the completion stamped in. The intent's subject (the staff member who
// asked) is recorded as the actor on any access it revokes.
func (r refundReservations) finalize(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, providerRefundID string) error {
	// Keep the exact successful response even if the local transaction fails or
	// the caller is gone: it is the only safe automatic recovery evidence for
	// non-idempotent rails.
	receiptCtx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	if err := r.recordReceipt(receiptCtx, p, providerRefundID); err != nil {
		return err
	}
	return r.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := r.DB.NewWithPgxTx(tx)
		if _, err := incidents.ClearSubject(ctx, txDB.Gen(ctx), intent.MerchantID, incidents.OperationUnsettled, RefundUnresolved, intent.ID.String()); err != nil {
			return err
		}
		svc := payments.NewPaymentService(txDB, r.Clock)
		reservation, err := svc.GetByID(ctx, p.ReservationID)
		if err != nil {
			return err
		}
		if payments.PaymentStatusSucceeded(reservation.Status) {
			return nil
		}
		if p.RevokeAccess {
			if err := entitlements.NewEntitlementService(txDB, r.Clock).RevokeRefundedPaymentAccess(ctx, p.OriginalPaymentID); err != nil {
				return err
			}
		}
		// A provider notice recorded this refund first; keep that row and
		// release the reservation instead of colliding on the transaction id.
		original, err := svc.GetByID(ctx, p.OriginalPaymentID)
		if err != nil {
			return err
		}
		lookup := ctx
		if original.PspID != nil {
			lookup = db.WithPSPID(ctx, *original.PspID)
		}
		if existing, err := svc.GetByPSPTransactionID(lookup, original.Rail, providerRefundID); err == nil && existing.ID != reservation.ID {
			if existing.RefundedPaymentID == nil || *existing.RefundedPaymentID != original.ID {
				return fmt.Errorf("provider refund %s is recorded against another payment", providerRefundID)
			}
			return svc.MarkRefundFailed(ctx, p.ReservationID)
		} else if err != nil && !db.IsNotFound(err) {
			return err
		}
		metadata := reservation.Metadata
		if metadata == nil {
			metadata = map[string]any{}
		}
		metadata["admin_refund_status"] = "completed"
		metadata["provider_refund_id"] = providerRefundID
		if _, err := svc.CompleteRefundReservation(ctx, p.ReservationID, providerRefundID, metadata); err != nil {
			return err
		}
		// The engine's charge after a cancel is settled by its refund.
		if p.RefundReason == billing.RefundChargedAfterCancel {
			if _, err := incidents.ClearSubject(ctx, txDB.Gen(ctx), intent.MerchantID, incidents.ChargeUnexpected, ChargeAfterCancel, chargeAfterCancelSubject(p.OriginalPaymentID)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r refundReservations) recordReceipt(ctx context.Context, p RefundPayload, providerRefundID string) error {
	if strings.TrimSpace(providerRefundID) == "" {
		return errors.New("successful refund response has no transaction reference")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return r.DB.Gen(ctx).RecordRefundProviderReceipt(ctx, gen.RecordRefundProviderReceiptParams{
		MerchantID: mid.UUID(), ReservationID: p.ReservationID, ProviderRefundID: providerRefundID,
	})
}

// recoverReceipt never guesses ownership from an amount or subscription counter.
// A lost response without an exact stored receipt requires operator verification.
func (r refundReservations) recoverReceipt(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload) Outcome {
	ref, err := r.knownReceipt(ctx, intent, p)
	if err != nil {
		return Ambiguous("load refund receipt: " + err.Error())
	}
	if ref == "" {
		reason := "refund response has no exact operation receipt; operator must review provider records, and unavailable evidence keeps the refund unresolved"
		if intent.LastFailureReason != nil && *intent.LastFailureReason != "" {
			reason = *intent.LastFailureReason
		}
		r.raiseUnresolved(ctx, intent, p, reason, "NMI", "sale", "refund transaction id")
		return Ambiguous(reason)
	}
	return r.settle(ctx, intent, p, ref, map[string]any{"recovered_receipt": true})
}

// raiseUnresolved records the life.refund.unresolved finding of a refund
// the provider cannot confirm: nothing is resent, its amount stays held, and
// the action names the operator's resolve commands.
func (r refundReservations) raiseUnresolved(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, reason, provider, original, receipt string) {
	evidence := struct {
		OperationID string          `json:"operation_id"`
		PaymentID   string          `json:"payment_id"`
		Amount      moneyutil.Cents `json:"amount"`
		Currency    string          `json:"currency"`
		Reason      string          `json:"reason"`
	}{intent.ID.String(), billing.PaymentID(p.OriginalPaymentID).String(), p.AmountCents, p.Currency, reason}
	raw, _ := json.Marshal(evidence)
	action := fmt.Sprintf("%s cannot confirm the refund of %s on payment %s (%s). Nothing is resent, and the amount stays held so it cannot be refunded twice. Find this %s's refunds at %s: if this refund went through, run `openrails intents resolve --intent %s --receipt <%s>`; if %s shows no refund of the %s that OpenRails has not recorded, run `openrails intents resolve --intent %s --not-executed` with --actor and --reason.",
		provider, moneyutil.FormatRailMinor(p.AmountCents, p.Currency), evidence.PaymentID, reason, original, provider, intent.ID, receipt, provider, original, intent.ID)
	wctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	if _, err := incidents.Raise(wctx, r.DB.Gen(wctx), incidents.Incident{Merchant: intent.MerchantID, Type: incidents.OperationUnsettled, Subject: RefundUnresolved, Action: action, Evidence: raw}, incidents.Item{Key: intent.ID.String(), Body: raw}); err != nil {
		r.DB.Log.ErrorContext(ctx, "refund: could not record the unresolved-refund finding", logx.Err(err), "operation_id", intent.ID)
	}
}

// settle finalizes a refund the provider confirmed with the exact receipt ref.
// A failed local finalize keeps ref on the ambiguous outcome's evidence, so the
// unknown mark retains it even when the receipt write itself did not land.
func (r refundReservations) settle(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, ref string, evidence map[string]any) Outcome {
	if err := r.finalize(ctx, intent, p, ref); err != nil {
		return AmbiguousWithEvidence("provider refund "+ref+" succeeded, but local finalization failed: "+err.Error(), map[string]any{"provider_refund_id": ref})
	}
	evidence["provider_refund_id"] = ref
	return Succeeded(evidence)
}

// knownReceipt returns the exact provider refund id captured on the
// reservation or, when that local write failed, on the operation evidence.
func (r refundReservations) knownReceipt(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload) (string, error) {
	reservation, err := r.payments().GetByID(ctx, p.ReservationID)
	if err != nil {
		return "", err
	}
	if ref, _ := reservation.Metadata["provider_refund_id"].(string); ref != "" {
		return ref, nil
	}
	return EvidenceString(intent, "provider_refund_id"), nil
}

// terminally releases the reservation and reports the terminal outcome; a
// failed release keeps the outcome ambiguous so the lease/verifier retries
// the release rather than stranding an open reservation on a dead intent.
func (r refundReservations) terminally(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, reason string, evidence map[string]any) Outcome {
	if err := r.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := r.DB.NewWithPgxTx(tx)
		if err := payments.NewPaymentService(txDB, r.Clock).MarkRefundFailed(ctx, p.ReservationID); err != nil {
			return err
		}
		_, err := incidents.ClearSubject(ctx, txDB.Gen(ctx), intent.MerchantID, incidents.OperationUnsettled, RefundUnresolved, intent.ID.String())
		return err
	}); err != nil {
		return Ambiguous(reason + " (and reservation release failed: " + err.Error() + ")")
	}
	if evidence == nil {
		evidence = map[string]any{}
	}
	evidence["destructive_no_effect"] = true // canonical terminal decline/release, never an unknown provider outcome
	return TerminalWithEvidence(reason, evidence)
}

// errRefundDisputed: what disputes of the charge claim leaves too little for
// the refund, so it is not sent.
var errRefundDisputed = errors.New("a dispute of the charge claims what the refund would return; it is not sent")

// sendFence is a refund's send fence as fenceSend left it: first when this
// call stamped it, else another claim or an earlier attempt did, at at.
type sendFence struct {
	first bool
	at    time.Time
}

// fenceSend is a refund's last check before its provider call, under the
// charge's lock a chargeback's booking takes: its reservation is still
// pending and, on a first send, what the charge's open or lost disputes claim
// beyond their booked reversals (PaymentUnbookedDisputeAmount) leaves room for
// it beside every refund and reversal; the send fence (refund_sent_at, dated
// at) commits with the check. A won or closed dispute claims nothing. A
// chargeback booked first released the reservation; one booked after sees
// the fence and leaves the refund to its provider. A fence already stamped is
// another send's: its caller reads that send back instead of sending blind.
func (r refundReservations) fenceSend(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, at time.Time) (sendFence, error) {
	fence := sendFence{at: at}
	err := r.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeLock, Kind: intent.IntentType, Operation: intent.ID}); err != nil {
			return err
		}
		txDB := r.DB.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)
		if _, err := q.LockPaymentForRefund(ctx, gen.LockPaymentForRefundParams{MerchantID: intent.MerchantID, PaymentID: p.OriginalPaymentID}); err != nil {
			return fmt.Errorf("lock the refunded charge: %w", err)
		}
		reservation, err := payments.NewPaymentService(txDB, r.Clock).GetByID(ctx, p.ReservationID)
		if err != nil {
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(reservation.Status), payments.PaymentStatusPendingValue) {
			return fmt.Errorf("%w (reservation %s)", errReservationReleased, reservation.Status)
		}
		store := NewStore(txDB)
		current, err := store.Get(ctx, intent.ID)
		if err != nil {
			return err
		}
		if stamped := EvidenceString(current, refundSentKey); stamped != "" {
			// Fences of one charge are serialized by its lock: this reads the
			// stamp any other committed.
			if prior, err := time.Parse(time.RFC3339Nano, stamped); err == nil {
				fence.at = prior
			}
			return nil
		}
		svc := payments.NewPaymentService(txDB, r.Clock)
		original, err := svc.GetByID(ctx, p.OriginalPaymentID)
		if err != nil {
			return err
		}
		claimed, err := q.PaymentUnbookedDisputeAmount(ctx, gen.PaymentUnbookedDisputeAmountParams{MerchantID: intent.MerchantID, PaymentID: p.OriginalPaymentID, ChargeAmount: original.Amount})
		if err != nil {
			return err
		}
		// The reservation is among the refunds counted.
		returned, err := svc.GetRefundTotalByPaymentID(ctx, p.OriginalPaymentID)
		if err != nil {
			return err
		}
		if claimed > 0 && returned+claimed > original.Amount {
			return errRefundDisputed
		}
		fence.first, err = store.RecordProgressIfAbsent(ctx, intent.ID, refundSentKey, at.UTC().Format(time.RFC3339Nano))
		return err
	})
	return fence, err
}

// unsent takes back the send fence this claim stamped for a refund its gate
// refused before the wire, and answers out: nothing left, so a chargeback
// releases it and its next send checks the charge's disputes again.
func (r refundReservations) unsent(ctx context.Context, intent gen.BillingProviderIntent, out Outcome) Outcome {
	if err := NewStore(r.DB).TakeBackProgress(ctx, intent, refundSentKey); err != nil {
		r.DB.Log.WarnContext(ctx, "refund: the fence of an unsent refund stays", logx.Err(err), "operation_id", intent.ID)
	}
	return out
}

// errReservationReleased: the refund's reservation is no longer pending.
var errReservationReleased = errors.New("the refund's reservation is no longer pending; nothing is sent")

// refusedSend is the outcome of a refund fenceSend refused, err.
func (r refundReservations) refusedSend(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, err error) Outcome {
	switch {
	case errors.Is(err, errRefundDisputed):
		return r.terminally(ctx, intent, p, "refund not sent: "+err.Error(), nil)
	case errors.Is(err, errReservationReleased):
		return TerminalWithEvidence("refund not sent: "+err.Error(), map[string]any{"destructive_no_effect": true})
	}
	return parkedBeforeEffect("fence the refund's send: " + err.Error())
}

// RefundAdapter implements one rail's provider-specific refund behavior behind
// RefundHandler's shared reservation, send fence, and dispatch shell.
type RefundAdapter interface {
	Rail() string
	KeepRelevantAfterSend() bool
	BeforeFence(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload) (prepared any, stop *Outcome)
	Send(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, fence sendFence, prepared any) Outcome
	Verify(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload) Outcome
	Resolve(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, resolution Resolution) (Outcome, error)
}

// RefundHandler executes, verifies, and resolves refunds across rails by
// dispatching on intent.Rail after shared payload decoding and send-fence
// enforcement.
type RefundHandler struct {
	refundReservations
	Policy   BackoffPolicy
	adapters map[string]RefundAdapter
}

func NewRefundHandler(d *db.DB, clock clockwork.Clock, adapters ...RefundAdapter) *RefundHandler {
	byRail := make(map[string]RefundAdapter, len(adapters))
	for _, a := range adapters {
		if a == nil {
			panic("intents: NewRefundHandler(nil adapter)")
		}
		rail := strings.ToLower(strings.TrimSpace(a.Rail()))
		if rail == "" {
			panic("intents: NewRefundHandler(empty rail)")
		}
		if _, dup := byRail[rail]; dup {
			panic("intents: duplicate refund adapter for rail " + rail)
		}
		byRail[rail] = a
	}
	return &RefundHandler{
		refundReservations: refundReservations{DB: d, Clock: clock},
		Policy:             DefaultBackoff,
		adapters:           byRail,
	}
}

var (
	_ Handler          = (*RefundHandler)(nil)
	_ OperatorResolver = (*RefundHandler)(nil)
	_ resolveSupport   = (*RefundHandler)(nil)
	_ submissionDater  = (*RefundHandler)(nil)
	_ prunePolicy      = (*RefundHandler)(nil)
)

func (h *RefundHandler) adapter(rail string) (RefundAdapter, bool) {
	a, ok := h.adapters[strings.ToLower(strings.TrimSpace(rail))]
	return a, ok
}

func (h *RefundHandler) Type() string                         { return TypeRefund }
func (h *RefundHandler) Backoff(attempts int32) time.Duration { return h.Policy.Delay(attempts) }

// PrunePolicy retains the operation payload for replay. The forensic evidence
// is slimmed — the completed reservation row, not the intent, is the source of
// truth post-success.
func (h *RefundHandler) PrunePolicy() (keepPayload, keepEvidence bool) { return true, false }

// SubmittedAt is the refund's send, from which its reads back space out.
func (h *RefundHandler) SubmittedAt(intent gen.BillingProviderIntent) (time.Time, bool) {
	return evidenceTime(intent, refundSentKey)
}

func (h *RefundHandler) SupportsResolve(intent gen.BillingProviderIntent) bool {
	_, ok := h.adapter(intent.Rail)
	return ok
}

func (h *RefundHandler) CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error) {
	if adapter, ok := h.adapter(intent.Rail); ok && adapter.KeepRelevantAfterSend() && EvidenceString(intent, refundSentKey) != "" {
		return StillRelevant(), nil
	}
	return h.checkRelevance(ctx, intent)
}

func (h *RefundHandler) Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	p, err := DecodeRefundPayload(intent)
	if err != nil {
		return Terminal(err.Error())
	}
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Terminal(fmt.Sprintf("unsupported refund rail %q", intent.Rail))
	}
	prepared, stop := adapter.BeforeFence(ctx, intent, p)
	if stop != nil {
		return *stop
	}
	ctx, err = startProtectedEffect(ctx, h.DB, intent, h.Clock)
	if err != nil {
		return parkedBeforeEffect(err.Error())
	}
	if err := NewStore(h.DB).RequireClaim(ctx, intent.ID); err != nil {
		return Ambiguous("nothing sent: " + err.Error())
	}
	fence, err := h.fenceSend(ctx, intent, p, h.Clock.Now())
	if err != nil {
		return h.refusedSend(ctx, intent, p, err)
	}
	return adapter.Send(ctx, intent, p, fence, prepared)
}

func (h *RefundHandler) Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	p, err := DecodeRefundPayload(intent)
	if err != nil {
		return Terminal(err.Error())
	}
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Terminal(fmt.Sprintf("unsupported refund rail %q", intent.Rail))
	}
	return adapter.Verify(ctx, intent, p)
}

func (h *RefundHandler) Resolve(ctx context.Context, intent gen.BillingProviderIntent, resolution Resolution) (Outcome, error) {
	p, err := DecodeRefundPayload(intent)
	if err != nil {
		return Outcome{}, err
	}
	if resolution.Step != "" {
		return Outcome{}, fmt.Errorf("%w: a refund has no steps", ErrResolutionInvalid)
	}
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Outcome{}, fmt.Errorf("%w: unsupported refund rail %q", ErrResolutionUnsupported, intent.Rail)
	}
	return adapter.Resolve(ctx, intent, p, resolution)
}

// nmiRefundAdapter executes refunds against NMI-backed rails. NMI has no
// request-level idempotency, so effectively-once rests on the ledger: one
// intent per caller operation, never blind-retried — any outcome that
// MIGHT have moved money parks as unknown_needs_verify. Recovery requires a
// captured operation receipt or explicit operator verification.
type nmiRefundAdapter struct {
	refundReservations
	// Resolver arms the intent merchant's NMI client from the armed rail
	// state at drain time.
	Resolver railresolve.NMIClientResolver
}

func NewNMIRefundAdapter(d *db.DB, resolver railresolve.NMIClientResolver, clock clockwork.Clock) RefundAdapter {
	return &nmiRefundAdapter{
		refundReservations: refundReservations{DB: d, Clock: clock},
		Resolver:           resolver,
	}
}

func (*nmiRefundAdapter) Rail() string                { return string(models.RailNMI) }
func (*nmiRefundAdapter) KeepRelevantAfterSend() bool { return false }

func (a *nmiRefundAdapter) BeforeFence(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload) (any, *Outcome) {
	client, ok, err := resolveIntentNMIClient(ctx, a.Resolver, intent)
	if err != nil {
		out := beforeEffect(ParkedOn("nmi rail not armable (fail closed): "+err.Error(), err))
		return nil, &out
	}
	if !ok || client == nil {
		out := parkedBeforeEffect(fmt.Sprintf("nmi rail is not armed for provider %q", intent.Rail))
		return nil, &out
	}
	if client.ReadOnly {
		out := parkedBeforeEffect("nmi client is read-only (readonly write posture)")
		return nil, &out
	}
	if intent.Attempts > 1 {
		out := a.recoverReceipt(ctx, intent, p)
		return nil, &out
	}
	// Every gate that can hold the refund runs before its send fence: a held
	// refund stays unsent, so a chargeback releases it.
	if err := client.RequireWrite(ctx); err != nil {
		var out Outcome
		switch {
		case errors.Is(err, nmi.ErrProviderReadOnly):
			out = parkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
		case errors.Is(err, providerposture.ErrDisarmed):
			out = unprovenBeforeEffect(intent, "nmi refund held by sandbox posture gate: "+err.Error())
		default:
			out = parkedBeforeEffect("nmi refund not ready: " + err.Error())
		}
		return nil, &out
	}
	return client, nil
}

func (a *nmiRefundAdapter) Send(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, fence sendFence, prepared any) Outcome {
	if !fence.first {
		// Another claim fenced it: that claim's send is read back, not repeated.
		return a.recoverReceipt(ctx, intent, p)
	}
	client := prepared.(*nmi.NMIClient)
	result, err := client.Refund(ctx, nmi.RefundParams{TransactionID: p.ProviderTarget, Amount: p.AmountCents, Currency: p.Currency})
	if err != nil {
		if errors.Is(err, nmi.ErrProviderReadOnly) {
			return a.unsent(ctx, intent, parkedBeforeEffect("nmi provider writes blocked (readonly write posture)"))
		}
		if errors.Is(err, providerposture.ErrDisarmed) {
			// The posture gate refused before any bytes were sent.
			return a.unsent(ctx, intent, unprovenBeforeEffect(intent, "nmi refund held by sandbox posture gate: "+err.Error()))
		}
		var refusal *nmi.V5Error
		if errors.As(err, &refusal) && refusal.Code != "" && refusal.Status >= 400 && refusal.Status < 500 {
			if refusal.Status == 429 {
				return a.terminally(ctx, intent, p, "nmi refund refused: NMI rate limited the refund and nothing was refunded, so it can be requested again", map[string]any{"status_code": refusal.Status})
			}
			return a.terminally(ctx, intent, p, "nmi refund refused: "+err.Error(), map[string]any{"status_code": refusal.Status})
		}
		var rejection *nmi.CustomerVaultError
		if errors.Is(err, nmi.ErrSaleRefused) && errors.As(err, &rejection) {
			return a.terminally(ctx, intent, p, fmt.Sprintf("nmi refund refused by the gateway without processing it (response code %d)", rejection.ResponseCode), map[string]any{"response_code": rejection.ResponseCode})
		}
		if nmi.RequiresVerification(err) {
			// Processor communication/duplicate responses do not prove the
			// refund did not land; releasing the reservation could refund twice.
			return Ambiguous("nmi refund outcome unknown: " + err.Error())
		}
		var pmErr *nmi.CustomerVaultError
		if errors.As(err, &pmErr) {
			// The gateway answered with a decline: the refund definitively did
			// not happen and re-sending the identical request cannot succeed.
			return a.terminally(ctx, intent, p, "nmi refund declined: "+pmErr.Message, map[string]any{
				"response_code": pmErr.ResponseCode,
			})
		}
		// Transport-level failure: the refund MAY have been processed.
		return Ambiguous("nmi refund outcome unknown: " + err.Error())
	}

	return a.settle(ctx, intent, p, result.TransactionID, map[string]any{})
}

// Verify resumes known successful responses. NMI does not expose a caller
// operation key on refund actions: matching an amount can select an earlier
// partial refund, and absence in a read cannot prove a lost request never landed.
func (a *nmiRefundAdapter) Verify(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload) Outcome {
	return a.recoverReceipt(ctx, intent, p)
}

// Resolve accepts a confirmed receipt of the refund on the original sale, or
// an operator-attested release when NMI shows no unrecorded refunds of that sale.
// It never re-sends the refund.
func (a *nmiRefundAdapter) Resolve(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, resolution Resolution) (Outcome, error) {
	ref, err := a.knownReceipt(ctx, intent, p)
	if err != nil {
		return Outcome{}, err
	}
	if ref != "" {
		return Outcome{}, RejectResolution("operation already holds refund receipt %s; its verifier completes it", ref)
	}
	client, ok, err := resolveIntentNMIClient(ctx, a.Resolver, intent)
	if err != nil || !ok || client == nil {
		return Outcome{}, fmt.Errorf("nmi rail is not armed for provider %q: %v", intent.Rail, err)
	}
	if resolution.NotExecuted {
		reservation, err := a.payments().GetByID(ctx, p.ReservationID)
		if err != nil {
			return Outcome{}, RejectResolution("load refund reservation: %v", err)
		}
		original, err := a.payments().GetByID(ctx, p.OriginalPaymentID)
		if err != nil {
			return Outcome{}, RejectResolution("load original payment: %v", err)
		}
		ids, err := client.ReadRefundTransactions(ctx, p.ProviderTarget, reservation.CreatedAt.Add(-time.Hour).Truncate(time.Second))
		if err != nil {
			return Outcome{}, RejectResolution("read NMI refunds: %v", err)
		}
		lookup := ctx
		if original.PspID != nil {
			lookup = db.WithPSPID(ctx, *original.PspID)
		}
		for _, id := range ids {
			if _, err := a.payments().GetByPSPTransactionID(lookup, original.Rail, id); db.IsNotFound(err) {
				return Outcome{}, RejectResolution("NMI shows refund %s of this sale that OpenRails has not recorded; if it is this refund, resolve with --receipt %s", id, id)
			} else if err != nil {
				return Outcome{}, RejectResolution("look up NMI refund %s: %v", id, err)
			}
		}
		return a.terminally(ctx, intent, p, "operator attested release; NMI shows no unrecorded refund of the sale", map[string]any{"operator_resolution": OperatorResolutionRecord(ctx)}), nil
	}
	if err := client.ConfirmRefund(ctx, p.ProviderTarget, resolution.ProviderReference, p.AmountCents, p.Currency); err != nil {
		return Outcome{}, RejectResolution("%v", err)
	}
	if err := a.finalize(ctx, intent, p, resolution.ProviderReference); err != nil {
		return AmbiguousWithEvidence("confirmed refund retained but local finalization failed: "+err.Error(), map[string]any{"provider_refund_id": resolution.ProviderReference}), nil
	}
	return Succeeded(map[string]any{"provider_refund_id": resolution.ProviderReference}), nil
}

// stripeRefundAdapter reuses the intent's idempotency key during Stripe's
// retention window. The verifier finds receipts by the metadata copy of
// that key and can settle them after the safe replay window closes.
type stripeRefundAdapter struct {
	refundReservations
	Rails  railresolve.Source
	Stripe *subscriptions.StripeRefundService
}

func NewStripeRefundAdapter(d *db.DB, rails railresolve.Source, clock clockwork.Clock, clients *stripeapi.Factory) RefundAdapter {
	return &stripeRefundAdapter{
		refundReservations: refundReservations{DB: d, Clock: clock},
		Rails:              rails,
		Stripe:             &subscriptions.StripeRefundService{StripeClients: clients, Rails: rails},
	}
}

func (*stripeRefundAdapter) Rail() string                { return string(models.RailStripe) }
func (*stripeRefundAdapter) KeepRelevantAfterSend() bool { return false }

// refundSentKey fences a refund's first send, dated by the handler's clock
// before the request leaves: Stripe's replay window is measured on that one
// clock, as a collection's submitted_at is.
const refundSentKey = "refund_sent_at"

func (a *stripeRefundAdapter) replaySafe(intent gen.BillingProviderIntent) bool {
	raw := EvidenceString(intent, refundSentKey)
	if raw == "" {
		return true // never sent: Stripe holds no key to outlive
	}
	first, err := time.Parse(time.RFC3339Nano, raw)
	return err == nil && (SubmissionHistory{First: first}).StripeReplaySafe(a.Clock.Now())
}

func (a *stripeRefundAdapter) BeforeFence(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload) (any, *Outcome) {
	if intent.Attempts > 1 && !a.replaySafe(intent) {
		out := a.Verify(ctx, intent, p)
		return nil, &out
	}
	_, secretKey, err := subscriptions.RequireStripeSecretKey(ctx, a.Rails)
	if err != nil {
		out := parkedBeforeEffect("stripe not configured: " + err.Error())
		return nil, &out
	}
	// Every gate that can hold the refund runs before its send fence: a held
	// refund stays unsent, so a chargeback releases it.
	if (controls.View{DB: a.DB}).Posture(ctx, intent.MerchantID).ReadOnly() {
		out := parkedBeforeEffect("stripe provider writes blocked (readonly write posture)")
		return nil, &out
	}
	if err := a.Stripe.StripeClients.WriteDisarmed(ctx, secretKey); err != nil {
		out := unprovenBeforeEffect(intent, "stripe refund held by sandbox posture gate: "+err.Error())
		return nil, &out
	}
	return nil, nil
}

func (a *stripeRefundAdapter) Send(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, fence sendFence, _ any) Outcome {
	// Another claim's fence: its key is sent again only while Stripe holds it,
	// so the two are one refund; past that it is read back.
	if !fence.first && !(SubmissionHistory{First: fence.at}).StripeReplaySafe(a.Clock.Now()) {
		return a.Verify(ctx, intent, p)
	}
	result, err := a.Stripe.CreateRefund(ctx, subscriptions.RefundParams{
		ChargeID:       p.ProviderTarget,
		Amount:         p.AmountCents,
		Reason:         stripeRefundReason(p),
		IdempotencyKey: intent.IdempotencyKey,
	})
	if err != nil {
		// A refusal before the wire, or Stripe's 401 to the key, sent
		// nothing: a fence this claim stamped is taken back.
		gated := func(out Outcome) Outcome {
			if fence.first {
				return a.unsent(ctx, intent, out)
			}
			return out
		}
		if errors.Is(err, stripeapi.ErrProviderReadOnly) {
			return gated(parkedBeforeEffect("stripe provider writes blocked (readonly write posture)"))
		}
		if errors.Is(err, providerposture.ErrDisarmed) {
			return gated(unprovenBeforeEffect(intent, "stripe refund held by sandbox posture gate: "+err.Error()))
		}
		var apiErr *subscriptions.StripeAPICallError
		if errors.As(err, &apiErr) {
			switch {
			case apiErr.KeyConflict():
				// Another request under this key is running or ran: what it
				// did is read back by key, never released.
				return Ambiguous("stripe refused the refund over its idempotency key: " + apiErr.Message)
			case apiErr.StatusCode == 429:
				return Retryable("stripe rate limited: " + apiErr.Message)
			case apiErr.StatusCode >= 500:
				// Stripe answered 5xx: the refund may or may not exist.
				return Ambiguous("stripe server error: " + apiErr.Message)
			default:
				// 4xx: a clean refusal (already refunded, charge disputed...).
				return a.terminally(ctx, intent, p, "stripe refund refused: "+apiErr.Message, map[string]any{
					"status_code": apiErr.StatusCode,
				})
			}
		}
		return Ambiguous("stripe refund outcome unknown: " + err.Error())
	}

	if strings.EqualFold(result.Status, "failed") || strings.EqualFold(result.Status, "canceled") {
		return a.terminally(ctx, intent, p, "stripe refund failed: "+result.FailureReason, map[string]any{
			"provider_refund_id": result.ID,
			"failure_reason":     result.FailureReason,
		})
	}
	if !strings.EqualFold(result.Status, "succeeded") {
		return Ambiguous("stripe refund has not succeeded: " + result.Status)
	}
	return a.settle(ctx, intent, p, result.ID, map[string]any{"refund_status": result.Status})
}

func (a *stripeRefundAdapter) Verify(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload) Outcome {
	// A captured successful receipt is exact: settle from it instead of
	// depending on provider list visibility, whose miss would requeue the create
	// after the provider's idempotency window may have lapsed. An unreadable
	// reservation proves nothing either way — the provider read below decides.
	if ref, rerr := a.knownReceipt(ctx, intent, p); rerr == nil && ref != "" {
		return a.settle(ctx, intent, p, ref, map[string]any{"recovered_receipt": true})
	}
	result, found, err := a.Stripe.FindRefundByIdempotencyKey(ctx, p.ProviderTarget, intent.IdempotencyKey)
	if err != nil {
		return Ambiguous("provider read failed: " + err.Error())
	}
	if !found {
		if !a.replaySafe(intent) {
			reason := "refund not visible and the safe Stripe replay window has closed"
			a.raiseUnresolved(ctx, intent, p, reason, "Stripe", "charge", "re_ refund id")
			return Ambiguous(reason)
		}
		return Retryable("refund not visible; retry through provider-enforced idempotency key")
	}
	if strings.EqualFold(result.Status, "failed") || strings.EqualFold(result.Status, "canceled") {
		return a.terminally(ctx, intent, p, "stripe refund failed post-create: "+result.FailureReason, map[string]any{
			"provider_refund_id": result.ID,
			"failure_reason":     result.FailureReason,
		})
	}
	if !strings.EqualFold(result.Status, "succeeded") {
		return Ambiguous("stripe refund has not succeeded: " + result.Status)
	}
	return a.settle(ctx, intent, p, result.ID, map[string]any{"refund_status": result.Status, "verified_existing": true})
}

// Resolve closes a Stripe refund its verifier cannot settle. A receipt must be
// a succeeded refund of the original charge for the reserved amount; a release
// needs the replay window closed and Stripe listing no refund of the charge
// that OpenRails has not recorded. It never sends the refund again.
func (a *stripeRefundAdapter) Resolve(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, resolution Resolution) (Outcome, error) {
	ref, err := a.knownReceipt(ctx, intent, p)
	if err != nil {
		return Outcome{}, err
	}
	if ref != "" {
		return Outcome{}, RejectResolution("operation already holds refund receipt %s; its verifier completes it", ref)
	}
	if !resolution.NotExecuted {
		re, err := a.Stripe.GetRefund(ctx, resolution.ProviderReference)
		if err != nil {
			return Outcome{}, RejectResolution("read Stripe refund %s: %v", resolution.ProviderReference, err)
		}
		if err := confirmStripeRefund(re, p); err != nil {
			return Outcome{}, RejectResolution("%v", err)
		}
		// Another refund of the same charge and amount is no receipt of this
		// one: closing on it would mark this refund paid and never send it.
		if err := a.unclaimedRefund(ctx, intent, p, re); err != nil {
			return Outcome{}, err
		}
		if err := a.finalize(ctx, intent, p, re.ID); err != nil {
			return AmbiguousWithEvidence("confirmed refund retained but local finalization failed: "+err.Error(), map[string]any{"provider_refund_id": re.ID}), nil
		}
		return Succeeded(map[string]any{"provider_refund_id": re.ID}), nil
	}
	if a.replaySafe(intent) {
		return Outcome{}, RejectResolution("Stripe still holds this refund's idempotency key; its verifier settles or resends it")
	}
	original, err := a.payments().GetByID(ctx, p.OriginalPaymentID)
	if err != nil {
		return Outcome{}, RejectResolution("load original payment: %v", err)
	}
	refunds, err := a.Stripe.ListChargeRefunds(ctx, p.ProviderTarget)
	if err != nil {
		return Outcome{}, RejectResolution("read Stripe refunds: %v", err)
	}
	lookup := ctx
	if original.PspID != nil {
		lookup = db.WithPSPID(ctx, *original.PspID)
	}
	for _, re := range refunds {
		if re.Metadata[subscriptions.StripeRefundMetadataKey] == intent.IdempotencyKey {
			return Outcome{}, RejectResolution("Stripe shows this operation's refund %s; resolve with --receipt %s", re.ID, re.ID)
		}
		if strings.EqualFold(re.Status, "failed") || strings.EqualFold(re.Status, "canceled") {
			continue
		}
		if _, err := a.payments().GetByPSPTransactionID(lookup, original.Rail, re.ID); db.IsNotFound(err) {
			return Outcome{}, RejectResolution("Stripe lists refund %s of this charge that OpenRails has not recorded; if it is this refund, resolve with --receipt %s", re.ID, re.ID)
		} else if err != nil {
			return Outcome{}, RejectResolution("look up Stripe refund %s: %v", re.ID, err)
		}
	}
	return a.terminally(ctx, intent, p, "operator attested release; Stripe lists no unrecorded refund of the charge", map[string]any{"operator_resolution": OperatorResolutionRecord(ctx)}), nil
}

// unclaimedRefund refuses a receipt OpenRails already recorded, or one
// another operation created (its idempotency key in the refund's metadata).
func (a *stripeRefundAdapter) unclaimedRefund(ctx context.Context, intent gen.BillingProviderIntent, p RefundPayload, re *subscriptions.RefundResult) error {
	original, err := a.payments().GetByID(ctx, p.OriginalPaymentID)
	if err != nil {
		return RejectResolution("load original payment: %v", err)
	}
	lookup := ctx
	if original.PspID != nil {
		lookup = db.WithPSPID(ctx, *original.PspID)
	}
	recorded, err := a.payments().GetByPSPTransactionID(lookup, original.Rail, re.ID)
	switch {
	case err == nil:
		return RejectResolution("OpenRails already recorded Stripe refund %s as payment %s; it is not this operation's receipt", re.ID, billing.PaymentID(recorded.ID))
	case !db.IsNotFound(err):
		return RejectResolution("look up Stripe refund %s: %v", re.ID, err)
	}
	if key := re.Metadata[subscriptions.StripeRefundMetadataKey]; key != "" && key != intent.IdempotencyKey {
		return RejectResolution("Stripe refund %s is another OpenRails refund's (%s), not this operation's", re.ID, key)
	}
	return nil
}

// confirmStripeRefund checks that re is a succeeded refund of the payload's
// charge for its amount and currency.
func confirmStripeRefund(re *subscriptions.RefundResult, p RefundPayload) error {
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

// RefundIntentFor selects the rail while keeping one caller operation identity.
func RefundIntentFor(payment *models.Payment, clientKey string) (intentType, provider, idempotencyKey string, err error) {
	if payment == nil {
		return "", "", "", errors.New("payment is required")
	}
	return TypeRefund, strings.ToLower(string(payment.Rail)), RefundIdempotencyKey(payment.ID, clientKey), nil
}

// stripeRefundReason is the reason Stripe is told: a refund answering an
// issuer's fraud report is fraudulent there, which Radar learns from.
func stripeRefundReason(p RefundPayload) string {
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
