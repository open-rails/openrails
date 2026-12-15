package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// SubmissionUnresolved is the operation.unsettled subject of submitted
// engine charges the provider's reads cannot settle: the read is unavailable
// or contradictory, or the Stripe resend cap is spent. Active subscriptions
// keep the renewal allowance.
const SubmissionUnresolved = incidents.OperationSubmission

// RenewalVaultMissing is the card.missing subject of renewals whose saved NMI
// card no longer exists.
const RenewalVaultMissing = "renewal_vault"

const unresolvedRenewalGraceKey = "unresolved_renewal_grace_at"

const (
	nmiSubmissionResponseCode = "nmi_submission_response_code"
	nmiOrderResponseCode      = "nmi_order_response_code"
)

// keepUnresolvedRenewalAccess opens an active member's grace once a sent NMI
// charge is unresolved past the settle delay, under suspend only (keep already holds
// access). The marker and grant commit together under the completion path's
// lock order.
func (h *SubscriptionCollectionHandler) keepUnresolvedRenewalAccess(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload) error {
	if in.Rail != "nmi" || intents.EvidenceString(in, "submitted_at") == "" || intents.EvidenceString(in, unresolvedRenewalGraceKey) != "" {
		return nil
	}
	sub, err := subscriptions.NewSubscriptionRepo(h.DB).GetByID(ctx, p.Renewal.SubscriptionID)
	if err != nil {
		return err
	}
	if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd {
		return nil
	}
	if policy, err := subscriptions.DunningPolicy(ctx, h.DB); err != nil || !policy.SuspendWhenHeld {
		return err
	}
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	return h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.Renewal.CustomerID}); err != nil {
			return err
		}
		sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, p.Renewal.SubscriptionID)
		if err != nil {
			return err
		}
		if sub.Status != models.StatusActive || sub.CancelAtPeriodEnd || sub.CurrentPeriodEndsAt == nil || !sub.CurrentPeriodEndsAt.Equal(p.PreviousPeriodEnd) {
			return nil
		}
		if policy, err := subscriptions.DunningPolicy(ctx, d); err != nil || !policy.SuspendWhenHeld {
			return err
		}
		first, err := intents.NewStore(d).RecordProgressIfAbsent(ctx, in.ID, unresolvedRenewalGraceKey, h.now().Format(time.RFC3339Nano))
		if err != nil || !first {
			return err
		}
		return h.lifecycle(d).SetSubmittedRenewalGrace(ctx, d, sub, true)
	})
}

// lostSubmission keeps ambiguous NMI submissions pending. The Query API has
// no documented visibility bound, and dup_seconds is processor-dependent;
// absence cannot prove nonexecution. Stripe alone can replay its original
// provider idempotency key inside its retention window.
func (h *SubscriptionCollectionHandler) lostSubmission(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload) intents.Outcome {
	history, err := intents.LoadSubmissionHistory(in)
	if err != nil {
		return h.unresolved(ctx, in, p, err.Error())
	}
	if !history.Settled(h.now()) {
		return intents.Ambiguous("the provider has no transaction yet; waiting for receipt visibility")
	}
	if refused, ok := intents.DuplicateRefusedAt(in); ok {
		return h.duplicateUnresolved(ctx, in, p, refused)
	}
	if in.Rail != "stripe" {
		return h.unresolved(ctx, in, p, "NMI has no visible transaction for the submitted charge; provider evidence is required, never an automatic resend")
	}
	if history.Resends >= intents.MaxLostSubmissionResends {
		return h.unresolved(ctx, in, p, fmt.Sprintf("the provider has no transaction after %d resends", history.Resends))
	}
	store := intents.NewStore(h.DB)
	safe, err := store.StripeReplaySafe(ctx, in)
	if err != nil {
		return intents.Ambiguous("check Stripe idempotency retention window: " + err.Error())
	}
	if !safe {
		return h.unresolved(ctx, in, p, "Stripe idempotency retention window elapsed; provider receipt required")
	}
	next := history.Resends + 1
	if history.Armed < next {
		if err := store.ArmLostSubmissionResend(ctx, in, next); err != nil {
			return intents.Ambiguous("arm resend: " + err.Error())
		}
	}
	return intents.Retryable("the provider has no transaction for the submitted charge; resending under the same order")
}

// duplicateLookback bounds the vault read after a duplicate refusal: NMI's
// window is an account setting, so the read reaches well past any default.
const duplicateLookback = 24 * time.Hour

// duplicateUnresolved answers a duplicate refusal with nothing under this
// obligation's order: the matching charge is another order's or not yet
// visible, so the operation stays unknown and is never resent. The finding
// names the vault's matching charges for the operator.
func (h *SubscriptionCollectionHandler) duplicateUnresolved(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, refused time.Time) intents.Outcome {
	txns, err := intents.ReadNMIVaultTransactions(ctx, in, h.railRegistry(), refused.Add(-duplicateLookback))
	if err != nil {
		return h.unresolved(ctx, in, p, "NMI refused the charge as a duplicate and the vault read is inconclusive: "+err.Error())
	}
	var matches []string
	for _, txn := range txns {
		if txn.ApprovedMinor == int64(p.AmountMinor) {
			if txn.OrderID == p.OrderReference {
				// Indexed after the order read: the receipt read qualifies it.
				return intents.Ambiguous("the vault shows this obligation's charge; verifying its receipt")
			}
			matches = append(matches, txn.TransactionID+" (order "+txn.OrderID+")")
		}
	}
	if len(matches) == 0 {
		return h.unresolved(ctx, in, p, "NMI refused the charge as a duplicate but the vault shows no matching charge")
	}
	return h.unresolved(ctx, in, p, "NMI refused the charge as a duplicate of another order's charge: "+strings.Join(matches, ", "))
}

// armedResend returns the resend attempt the operation is armed for, or 0.
func armedResend(in gen.BillingAction) int {
	history, err := intents.LoadSubmissionHistory(in)
	if err != nil || history.Armed != history.Resends+1 {
		return 0
	}
	return history.Armed
}

// closeChangedResend ends a Stripe retry whose obligation changed after its
// provider lookup returned no payment inside the key retention window.
func (h *SubscriptionCollectionHandler) closeChangedResend(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, attempt int, cause error) intents.Outcome {
	if !errors.Is(cause, errEngineObligationChanged) && !errors.Is(cause, payments.ErrInstrumentChanged) {
		return intents.Parked("fence engine resend: " + cause.Error())
	}
	proof, first, err := intents.NewStore(h.DB).BeginLostSubmissionResend(ctx, in, attempt, h.now())
	if err != nil || !first {
		return h.Verify(ctx, in)
	}
	return h.completeNotExecuted(ctx, in, p, "instrument_changed", cause.Error(), proof)
}

// unresolved keeps the operation unknown. Once the settle delay has passed it
// is also a standing operator finding, closed when the operation completes.
func (h *SubscriptionCollectionHandler) unresolved(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, reason string) intents.Outcome {
	return h.unresolvedWithOrderCode(ctx, in, p, reason, 0)
}

func (h *SubscriptionCollectionHandler) unresolvedWithOrderCode(ctx context.Context, in gen.BillingAction, p subscriptions.SubscriptionCollectionPayload, reason string, orderCode int) intents.Outcome {
	outcome := intents.Ambiguous(reason)
	if orderCode != 0 {
		outcome.Evidence = map[string]any{nmiOrderResponseCode: orderCode}
	}
	if history, err := intents.LoadSubmissionHistory(in); err != nil || history.Settled(h.now()) {
		details := map[string]any{"operation_id": in.ID, "subscription_id": p.Renewal.SubscriptionID, "rail": in.Rail, "order_reference": p.OrderReference, "reason": reason}
		if in.Rail == "nmi" {
			var previous struct {
				SubmissionCode int `json:"nmi_submission_response_code"`
				OrderCode      int `json:"nmi_order_response_code"`
			}
			if json.Unmarshal(in.ResultEvidence, &previous) == nil {
				if previous.SubmissionCode != 0 {
					details[nmiSubmissionResponseCode] = previous.SubmissionCode
				}
				if orderCode == 0 {
					orderCode = previous.OrderCode
				}
			}
			if orderCode != 0 {
				details[nmiOrderResponseCode] = orderCode
			}
		}
		evidence, _ := json.Marshal(details)
		action := fmt.Sprintf("a submitted renewal charge for subscription %s cannot be settled from the provider (%s). No further charge is sent while this stands; confirm the charge at the provider and resolve the operation", p.Renewal.SubscriptionID, reason)
		if in.Rail == "nmi" {
			action += fmt.Sprintf(": `openrails intents resolve --intent %s --receipt <transaction id>` if charged, `--not-executed` once NMI shows the order declined or empty", in.ID)
		}
		q := h.DB.Gen(ctx)
		if _, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: in.MerchantID, Type: incidents.OperationUnsettled, Subject: SubmissionUnresolved,
			Action: action, Evidence: evidence}, incidents.Item{Key: in.ID.String(), Body: evidence}); err != nil {
			h.Log.ErrorContext(ctx, "engine collection: could not record the unresolved-submission finding", logx.Err(err), "operation_id", in.ID)
		} else if _, err := incidents.ClearSubject(ctx, q, in.MerchantID, incidents.OperationUnsettled, incidents.OperationStuck, in.ID.String()); err != nil {
			h.Log.ErrorContext(ctx, "engine collection: could not clear the stuck-operation finding", logx.Err(err), "operation_id", in.ID)
		}
		if err := h.keepUnresolvedRenewalAccess(ctx, in, p); err != nil {
			outcome.Reason = "keep access while the sent renewal is unresolved: " + err.Error()
		}
	}
	return outcome
}
