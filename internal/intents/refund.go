package intents

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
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

// RefundSentKey fences a refund's first send, dated by the handler's clock
// before the request leaves: Stripe's replay window is measured on that one
// clock, as a collection's submitted_at is.
const RefundSentKey = "refund_sent_at"

const refundSentKey = RefundSentKey

// EvidenceTime is an instant the operation recorded under key.
func EvidenceTime(intent gen.BillingAction, key string) (time.Time, bool) {
	raw := EvidenceString(intent, key)
	if raw == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	return at, err == nil
}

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
	// KeepAccess records that staff chose to keep the payment's access
	// even if settled reversals reach the original charge amount.
	KeepAccess bool `json:"keep_access,omitempty"`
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

// DuplicateResolutionRefundMetadata links a conversion reservation to the credit it withdrew.
const DuplicateResolutionRefundMetadata = "duplicate_resolution_id"

// RefundReservations is the shared local-reservation surface of refund
// handlers and rail refund adapters.
type RefundReservations struct {
	DB    *db.DB
	Clock clockwork.Clock
}

func (r RefundReservations) Payments() *payments.PaymentService {
	return payments.NewPaymentService(r.DB, r.Clock)
}

// DecodeRefundPayload validates the accepted amount/currency and target for execution and portable replay.
func DecodeRefundPayload(intent gen.BillingAction) (RefundPayload, error) {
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
func (r RefundReservations) checkRelevance(ctx context.Context, intent gen.BillingAction) (Relevance, error) {
	p, err := DecodeRefundPayload(intent)
	if err != nil {
		// Malformed payloads can never become executable; superseding surfaces
		// them in reconcile instead of re-parking forever.
		return SupersededBy("unusable refund intent: " + err.Error()), nil
	}
	reservation, err := r.Payments().GetByID(ctx, p.ReservationID)
	if err != nil {
		if db.IsNotFound(err) {
			return SupersededBy("refund reservation no longer exists"), nil
		}
		return Relevance{}, err
	}
	status := payments.StatusOf(reservation)
	switch strings.ToLower(strings.TrimSpace(status)) {
	case payments.PaymentStatusPendingValue:
		return StillRelevant(), nil
	case payments.PaymentStatusSucceededValue, "":
		return SupersededBy("refund reservation already completed"), nil
	default:
		return SupersededBy(fmt.Sprintf("refund reservation released (status=%s)", status)), nil
	}
}

// Finalize completes the reservation with the provider refund id. Idempotent:
// an already-completed reservation is left alone. Metadata is carried over
// from the reservation (CompleteRefundReservation replaces it wholesale) with
// the completion stamped in. The intent's subject (the staff member who
// asked) is recorded as the actor on any access it revokes.
func (r RefundReservations) Finalize(ctx context.Context, intent gen.BillingAction, p RefundPayload, providerRefundID string) error {
	// Keep the exact successful response even if the local transaction fails or
	// the caller is gone: it is the only safe automatic recovery evidence for
	// non-idempotent rails.
	receiptCtx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	if err := r.RecordReceipt(receiptCtx, p, providerRefundID); err != nil {
		return err
	}
	return r.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := r.DB.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)
		if _, err := incidents.ClearSubject(ctx, q, intent.MerchantID, incidents.OperationUnsettled, RefundUnresolved, intent.ID.String()); err != nil {
			return err
		}
		svc := payments.NewPaymentService(txDB, r.Clock)
		original, err := svc.GetByID(ctx, p.OriginalPaymentID)
		if err != nil {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: intent.MerchantID, ID: original.CustomerID}); err != nil {
			return err
		}
		if _, err := q.LockPaymentSubscriptions(ctx, gen.LockPaymentSubscriptionsParams{MerchantID: intent.MerchantID, PaymentID: p.OriginalPaymentID}); err != nil {
			return err
		}
		if _, err := q.LockPaymentForRefund(ctx, gen.LockPaymentForRefundParams{MerchantID: intent.MerchantID, PaymentID: p.OriginalPaymentID}); err != nil {
			return err
		}
		reservation, err := svc.GetByID(ctx, p.ReservationID)
		if err != nil {
			return err
		}
		if payments.PaymentStatusSucceeded(payments.StatusOf(reservation)) {
			return nil
		}
		// A provider notice recorded this refund first; keep that row and
		// release the reservation instead of colliding on the transaction id.
		lookup := ctx
		if original.PspID != nil {
			lookup = db.WithPSPID(ctx, *original.PspID)
		}
		existingRecorded := false
		if existing, err := svc.GetByPSPTransactionID(lookup, payments.RailOf(original), providerRefundID); err == nil && existing.ID != reservation.ID {
			if existing.RefundedPaymentID == nil || *existing.RefundedPaymentID != original.ID {
				return fmt.Errorf("provider refund %s is recorded against another payment", providerRefundID)
			}
			if _, err := svc.MarkRefundFailed(ctx, p.ReservationID); err != nil {
				return err
			}
			existingRecorded = true
		} else if err != nil && !db.IsNotFound(err) {
			return err
		}
		if !existingRecorded {
			metadata := payments.MetadataOf(reservation)
			if metadata == nil {
				metadata = map[string]any{}
			}
			metadata["admin_refund_status"] = "completed"
			metadata["provider_refund_id"] = providerRefundID
			if _, err := svc.CompleteRefundReservation(ctx, p.ReservationID, providerRefundID, metadata); err != nil {
				return err
			}
		}
		if !p.KeepAccess && original.Amount > 0 {
			settledNet, err := svc.GetSettledRefundTotalByPaymentID(ctx, p.OriginalPaymentID)
			if err != nil {
				return err
			}
			if settledNet >= original.Amount {
				if err := entitlements.NewEntitlementService(txDB, r.Clock).RevokeRefundedPaymentAccess(ctx, p.OriginalPaymentID); err != nil {
					return err
				}
			}
		}
		if existingRecorded {
			return nil
		}
		if reservation.InvoiceID != nil {
			if inv, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: intent.MerchantID, ID: *reservation.InvoiceID}); err == nil && inv.TaxProvider == string(billing.TaxProviderExternal) {
				linked, lerr := q.IsRefundLinkedToCreditNote(ctx, gen.IsRefundLinkedToCreditNoteParams{
					MerchantID: intent.MerchantID,
					PaymentID:  p.ReservationID,
				})
				if lerr != nil {
					return lerr
				}
				if !linked {
					pmtID := p.ReservationID
					if err := jobargs.QueueTaxReverse(ctx, q, jobargs.TaxReverseArgs{
						MerchantID: intent.MerchantID,
						InvoiceID:  inv.ID,
						PaymentID:  &pmtID,
					}); err != nil {
						return err
					}
				}
			} else if err != nil && !db.IsNotFound(err) {
				return err
			}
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

func (r RefundReservations) RecordReceipt(ctx context.Context, p RefundPayload, providerRefundID string) error {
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

// RecoverReceipt never guesses ownership from an amount or subscription counter.
// A lost response without an exact stored receipt requires operator verification.
func (r RefundReservations) RecoverReceipt(ctx context.Context, intent gen.BillingAction, p RefundPayload) Outcome {
	ref, err := r.KnownReceipt(ctx, intent, p)
	if err != nil {
		return Ambiguous("load refund receipt: " + err.Error())
	}
	if ref == "" {
		reason := "refund response has no exact operation receipt; operator must review provider records, and unavailable evidence keeps the refund unresolved"
		if intent.LastFailureReason != nil && *intent.LastFailureReason != "" {
			reason = *intent.LastFailureReason
		}
		r.RaiseUnresolved(ctx, intent, p, reason, "NMI", "sale", "refund transaction id")
		return Ambiguous(reason)
	}
	return r.Settle(ctx, intent, p, ref, map[string]any{"recovered_receipt": true})
}

// RaiseUnresolved records the life.refund.unresolved finding of a refund
// the provider cannot confirm: nothing is resent, its amount stays held, and
// the action names the operator's resolve commands.
func (r RefundReservations) RaiseUnresolved(ctx context.Context, intent gen.BillingAction, p RefundPayload, reason, provider, original, receipt string) {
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

// Settle finalizes a refund the provider confirmed with the exact receipt ref.
// A failed local finalize keeps ref on the ambiguous outcome's evidence, so the
// unknown mark retains it even when the receipt write itself did not land.
func (r RefundReservations) Settle(ctx context.Context, intent gen.BillingAction, p RefundPayload, ref string, evidence map[string]any) Outcome {
	if err := r.Finalize(ctx, intent, p, ref); err != nil {
		return AmbiguousWithEvidence("provider refund "+ref+" succeeded, but local finalization failed: "+err.Error(), map[string]any{"provider_refund_id": ref})
	}
	evidence["provider_refund_id"] = ref
	return Succeeded(evidence)
}

// KnownReceipt returns the exact provider refund id captured on the
// reservation or, when that local write failed, on the operation evidence.
func (r RefundReservations) KnownReceipt(ctx context.Context, intent gen.BillingAction, p RefundPayload) (string, error) {
	reservation, err := r.Payments().GetByID(ctx, p.ReservationID)
	if err != nil {
		return "", err
	}
	if ref, _ := payments.MetadataOf(reservation)["provider_refund_id"].(string); ref != "" {
		return ref, nil
	}
	return EvidenceString(intent, "provider_refund_id"), nil
}

// returnConversionCredit restores a released conversion slice under the credit owner's lock.
func returnConversionCredit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, now time.Time, reservation gen.BillingPayment) error {
	raw, ok := payments.MetadataOf(&reservation)[DuplicateResolutionRefundMetadata].(string)
	if !ok {
		return nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse duplicate resolution ID: %w", err)
	}
	res, err := q.LockDuplicateResolution(ctx, gen.LockDuplicateResolutionParams{MerchantID: merchantID, ID: id})
	if err != nil {
		return fmt.Errorf("lock duplicate resolution: %w", err)
	}
	book := ledger.NewBook(q, merchantID, func() time.Time { return now })
	original, err := book.Grant(ctx, res.CreditGrantID)
	if err != nil {
		return fmt.Errorf("load duplicate resolution grant: %w", err)
	}
	amount := -reservation.Amount
	key := "dupr-return:" + res.ID.String() + ":" + reservation.ID.String()
	if err := book.RestoreDuplicateRefund(ctx, original, amount, key); err != nil {
		return fmt.Errorf("return duplicate refund credit: %w", err)
	}
	status, refundedAt := billing.DuplicateResolutionPartiallyRefunded, res.RefundedAt
	if res.RefundedAmount == amount {
		status, refundedAt = billing.DuplicateResolutionCredited, nil
	}
	if _, err := q.ReturnDuplicateResolutionRefund(ctx, gen.ReturnDuplicateResolutionRefundParams{
		MerchantID: merchantID, ID: res.ID, Delta: amount,
		Status: string(status), RefundedAt: refundedAt, Now: now,
	}); err != nil {
		return fmt.Errorf("update duplicate resolution refund: %w", err)
	}
	return nil
}

// Terminally releases the reservation and reports the terminal outcome; a
// failed release keeps the outcome ambiguous so the lease/verifier retries
// the release rather than stranding an open reservation on a dead intent.
func (r RefundReservations) Terminally(ctx context.Context, intent gen.BillingAction, p RefundPayload, reason string, evidence map[string]any) Outcome {
	if err := r.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := r.DB.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)
		if _, err := q.LockConversionRefundCustomers(ctx, gen.LockConversionRefundCustomersParams{MerchantID: intent.MerchantID, Ids: []uuid.UUID{intent.ID}}); err != nil {
			return fmt.Errorf("lock conversion refund customers: %w", err)
		}
		svc := payments.NewPaymentService(txDB, r.Clock)
		released, err := svc.MarkRefundFailed(ctx, p.ReservationID)
		if err != nil {
			return err
		}
		if released != nil {
			if err := returnConversionCredit(ctx, q, intent.MerchantID, r.Clock.Now(), *released); err != nil {
				return err
			}
		}
		_, err = incidents.ClearSubject(ctx, q, intent.MerchantID, incidents.OperationUnsettled, RefundUnresolved, intent.ID.String())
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

// SendFence is a refund's send fence as fenceSend left it: First when this
// call stamped it, else another claim or an earlier attempt did, at At.
type SendFence struct {
	First bool
	At    time.Time
}

// fenceSend is a refund's last check before its provider call, under the
// charge's lock a chargeback's booking takes: its reservation is still
// pending and, on a first send, what the charge's open, lost or unreported
// disputes claim beyond their booked reversals (PaymentUnbookedDisputeAmount)
// leaves room for it beside every refund and reversal; the send fence
// (refund_sent_at, dated at) commits with the check. A won or closed dispute
// claims nothing. A chargeback booked first released the reservation; one
// booked after sees the fence and leaves the refund to its provider. A fence
// already stamped is another send's: its caller reads that send back instead
// of sending blind.
func (r RefundReservations) fenceSend(ctx context.Context, intent gen.BillingAction, p RefundPayload, at time.Time) (SendFence, error) {
	fence := SendFence{At: at}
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
		if status := payments.StatusOf(reservation); !strings.EqualFold(strings.TrimSpace(status), payments.PaymentStatusPendingValue) {
			return fmt.Errorf("%w (reservation %s)", errReservationReleased, status)
		}
		store := NewStore(txDB)
		current, err := store.Get(ctx, intent.ID)
		if err != nil {
			return err
		}
		if stamped := EvidenceString(current, RefundSentKey); stamped != "" {
			// Fences of one charge are serialized by its lock: this reads the
			// stamp any other committed.
			if prior, err := time.Parse(time.RFC3339Nano, stamped); err == nil {
				fence.At = prior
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
		fence.First, err = store.RecordProgressIfAbsent(ctx, intent.ID, RefundSentKey, at.UTC().Format(time.RFC3339Nano))
		return err
	})
	return fence, err
}

// Unsent takes back the send fence this claim stamped for a refund its gate
// refused before the wire, and answers out: nothing left, so a chargeback
// releases it and its next send checks the charge's disputes again.
func (r RefundReservations) Unsent(ctx context.Context, intent gen.BillingAction, out Outcome) Outcome {
	if err := NewStore(r.DB).TakeBackProgress(ctx, intent, RefundSentKey); err != nil {
		r.DB.Log.WarnContext(ctx, "refund: the fence of an unsent refund stays", logx.Err(err), "operation_id", intent.ID)
	}
	return out
}

// errReservationReleased: the refund's reservation is no longer pending.
var errReservationReleased = errors.New("the refund's reservation is no longer pending; nothing is sent")

// refusedSend is the outcome of a refund fenceSend refused, err.
func (r RefundReservations) refusedSend(ctx context.Context, intent gen.BillingAction, p RefundPayload, err error) Outcome {
	switch {
	case errors.Is(err, errRefundDisputed):
		return r.Terminally(ctx, intent, p, "refund not sent: "+err.Error(), nil)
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
	BeforeFence(ctx context.Context, intent gen.BillingAction, p RefundPayload) (prepared any, stop *Outcome)
	Send(ctx context.Context, intent gen.BillingAction, p RefundPayload, fence SendFence, prepared any) Outcome
	Verify(ctx context.Context, intent gen.BillingAction, p RefundPayload) Outcome
	Resolve(ctx context.Context, intent gen.BillingAction, p RefundPayload, resolution Resolution) (Outcome, error)
}

// RefundHandler executes, verifies, and resolves refunds across rails by
// dispatching on intent.Rail after shared payload decoding and send-fence
// enforcement.
type RefundHandler struct {
	RefundReservations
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
		RefundReservations: RefundReservations{DB: d, Clock: clock},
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
func (h *RefundHandler) SubmittedAt(intent gen.BillingAction) (time.Time, bool) {
	return EvidenceTime(intent, RefundSentKey)
}

func (h *RefundHandler) SupportsResolve(intent gen.BillingAction) bool {
	_, ok := h.adapter(intent.Rail)
	return ok
}

func (h *RefundHandler) CheckRelevance(ctx context.Context, intent gen.BillingAction) (Relevance, error) {
	if adapter, ok := h.adapter(intent.Rail); ok && adapter.KeepRelevantAfterSend() && EvidenceString(intent, RefundSentKey) != "" {
		return StillRelevant(), nil
	}
	return h.checkRelevance(ctx, intent)
}

func (h *RefundHandler) Execute(ctx context.Context, intent gen.BillingAction) Outcome {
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

func (h *RefundHandler) Verify(ctx context.Context, intent gen.BillingAction) Outcome {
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

func (h *RefundHandler) Resolve(ctx context.Context, intent gen.BillingAction, resolution Resolution) (Outcome, error) {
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

// RefundIntentFor selects the rail while keeping one caller operation identity.
func RefundIntentFor(payment *gen.BillingPayment, clientKey string) (intentType, provider, idempotencyKey string, err error) {
	if payment == nil {
		return "", "", "", errors.New("payment is required")
	}
	return TypeRefund, strings.ToLower(string(payments.RailOf(payment))), RefundIdempotencyKey(payment.ID, clientKey), nil
}
