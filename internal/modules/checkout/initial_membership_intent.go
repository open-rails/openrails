package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const TypeInitialMembership = subscriptions.TypeInitialMembership

type InitialMembershipPayload = subscriptions.InitialMembershipPayload

func InitialMembershipIdempotencyKey(key string) string {
	return TypeInitialMembership + ":" + strings.TrimSpace(key)
}
func decodeInitialMembershipPayload(in gen.BillingAction) (InitialMembershipPayload, error) {
	return subscriptions.DecodeInitialMembershipPayload(in)
}

type InitialMembershipIntentHandler struct {
	Collector *Collector
	Rails     *rails.Registry
	Policy    intents.BackoffPolicy
	Log       *slog.Logger
}

func NewInitialMembershipIntentHandler(logger *slog.Logger, s *Collector, railRegs ...*rails.Registry) *InitialMembershipIntentHandler {
	h := &InitialMembershipIntentHandler{Collector: s, Policy: intents.DefaultBackoff, Log: logger}
	if len(railRegs) > 0 && railRegs[0] != nil {
		h.Rails = railRegs[0]
	} else if s != nil && s.deps != nil {
		h.Rails = s.deps.railsRegistry
	}
	return h
}

func (h *InitialMembershipIntentHandler) railRegistry() *rails.Registry {
	if h == nil {
		return nil
	}
	if h.Rails != nil {
		return h.Rails
	}
	if h.Collector != nil && h.Collector.deps != nil {
		return h.Collector.deps.railsRegistry
	}
	return nil
}

func (h *InitialMembershipIntentHandler) cardCheckout(in gen.BillingAction) (rails.CardCheckoutAdapter, rails.PSPTarget, error) {
	reg := h.railRegistry()
	if reg == nil {
		return nil, rails.PSPTarget{}, errors.New("initial membership account resolver unavailable")
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return nil, rails.PSPTarget{}, errors.New("initial membership account unavailable")
	}
	adapter, ok := rails.As[rails.CardCheckoutAdapter](reg, models.Rail(in.Rail))
	if !ok {
		return nil, rails.PSPTarget{}, errors.New("initial membership account resolver unavailable")
	}
	return adapter, rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         *in.PspID,
		Rail:       models.Rail(in.Rail),
	}, nil
}
func (h *InitialMembershipIntentHandler) Type() string { return TypeInitialMembership }
func (h *InitialMembershipIntentHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}
func (h *InitialMembershipIntentHandler) PrunePolicy() (bool, bool)    { return true, true }
func (h *InitialMembershipIntentHandler) CommitsTerminalOutcome() bool { return true }
func (h *InitialMembershipIntentHandler) CheckRelevance(context.Context, gen.BillingAction) (intents.Relevance, error) {
	return intents.StillRelevant(), nil
}
func (h *InitialMembershipIntentHandler) database() *db.DB {
	if h.Collector == nil || h.Collector.deps == nil {
		return nil
	}
	return h.Collector.deps.db
}

func (h *InitialMembershipIntentHandler) Execute(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if h.database() == nil || h.Collector.deps.lifecycle == nil {
		return intents.Parked("initial membership services unavailable")
	}
	current, err := intents.NewStore(h.database()).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	var progress map[string]any
	if len(current.ResultEvidence) > 0 && json.Unmarshal(current.ResultEvidence, &progress) != nil {
		return intents.Ambiguous("invalid enrollment progress")
	}
	if value, present := progress["initial_submitted"]; present && value != true {
		return intents.Ambiguous("invalid initial submission fence")
	}
	if _, refused, err := intents.LoadInitialMembershipRefusal(current); err != nil {
		return intents.Ambiguous(err.Error())
	} else if refused {
		return h.Verify(ctx, current)
	}
	if current.Status == intents.StatusSucceeded || current.Status == intents.StatusFailedTerminal {
		return h.Verify(ctx, current)
	}
	if progress["initial_submitted"] == true {
		if current.Rail == "stripe" {
			return h.executeStripeInitialDecline(ctx, current)
		}
		return h.Verify(ctx, current)
	}
	in = current
	p, err := decodeInitialMembershipPayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if in.Rail == "stripe" {
		return h.executeStripeInitial(ctx, in, p)
	}
	checkoutRail, target, err := h.cardCheckout(in)
	if err != nil {
		return intents.Parked(err.Error())
	}
	if err := checkoutRail.CheckWritable(ctx, target); err != nil {
		if errors.Is(err, rails.ErrCredentialsRejected) {
			return holdNMICollection(ctx, h.database(), in, "NMI enrollment refused credentials")
		}
		if errors.Is(err, rails.ErrProviderReadOnly) {
			return intents.Parked("native enrollment account is read-only")
		}
		return intents.Parked(err.Error())
	}
	var proxy *proxyChargeBridge
	var direct rails.RecurringCharger
	if desc, ok := custodians.DescriptorOf(p.Instrument.Custodian); ok && !desc.Bound {
		var transports custodians.Transports
		if h.Collector != nil && h.Collector.deps != nil {
			transports = h.Collector.deps.custodianTransports
		}
		proxyTarget, err := checkoutRail.ProxyTarget(ctx, target)
		if err != nil {
			return intents.Parked(err.Error())
		}
		proxy, err = armCustodianProxyFromInstrument(ctx, h.Collector.deps.custodians, h.railRegistry(), h.Collector.deps.config, h.database(), transports, p.CustodianBinding, p.Instrument, target, proxyTarget, true, true)
		if err != nil {
			return intents.Parked(err.Error())
		}
	} else if _, err = checkoutRail.VerifySingleCardVault(ctx, target, p.Instrument.RailCustomerRef, p.Instrument.RailMethodRef); err != nil {
		if errors.Is(err, rails.ErrCredentialsRejected) {
			return holdNMICollection(ctx, h.database(), in, "NMI enrollment refused credentials")
		}
		return intents.Parked("enrollment instrument readback unavailable or unqualified")
	} else {
		// Its vault read precedes the fence: a failure sent nothing.
		engine, ok := rails.As[rails.RecurringEngineAdapter](h.railRegistry(), target.Rail)
		if !ok {
			return intents.Parked("initial native charge adapter unavailable")
		}
		if direct, err = engine.PrepareRecurringCharge(ctx, target, p.Instrument.RailCustomerRef, p.Instrument.RailMethodRef); err != nil {
			if errors.Is(err, rails.ErrCredentialsRejected) {
				return holdNMICollection(ctx, h.database(), in, "NMI enrollment refused credentials")
			}
			return intents.Parked("prepare initial native charge: " + err.Error())
		}
	}
	proof, submitted, err := h.fenceInitialMembership(ctx, in, p)
	if err != nil {
		return intents.Ambiguous("enrollment could not retain its submission fence: " + err.Error())
	}
	if !submitted {
		return h.Verify(ctx, in)
	}
	minor, err := moneyutil.NativeToRailMinorExact(p.Terms.Currency, p.Terms.Amount)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	mode := p.Instrument.Cites(p.Initiator(), charge.AgreementRecurring)
	if proxy != nil {
		// A staff change is merchant-initiated under the card's agreement.
		execute := proxy.ChargeInitialRecurring
		if p.Staff != nil {
			execute = proxy.ChargeRecurringMIT
		}
		result, refusal, err := execute(ctx, charge.Request{Instrument: charge.Instrument{Rail: "nmi", CustomerRef: p.Instrument.RailCustomerRef, MethodRef: p.Instrument.RailMethodRef}, AmountMinor: minor, Currency: p.Terms.Currency, OrderRef: payments.NMISaleOrderReference(in.ID, p.E2ERunID), Context: mode})
		if errors.Is(err, charge.ErrNotDispatched) && errors.Is(err, rails.ErrCredentialsRejected) {
			return holdNMICollection(ctx, h.database(), in, "NMI enrollment refused credentials", "initial_submitted", "submitted_at", intents.SubmittedDBAtKey)
		}
		if errors.Is(err, charge.ErrNotDispatched) {
			return h.completeInitialNonexecution(ctx, in, proof)
		}
		if err != nil {
			return intents.Ambiguous("initial membership charge requires provider verification")
		}
		if refusal != nil {
			if err := intents.NewStore(h.database()).RetainInitialMembershipDecline(ctx, in, h.railRegistry(), refusal); err != nil {
				return intents.Ambiguous(err.Error())
			}
		} else {
			if result.TransactionID == "" || result.Declined {
				return intents.Ambiguous("initial membership has no qualified charge candidate")
			}
			if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, map[string]any{"transaction_id": result.TransactionID}); err != nil {
				return intents.Ambiguous(err.Error())
			}
		}
		return h.Verify(ctx, in)
	}
	if direct != nil {
		execute := direct.ChargeInitialRecurring
		if p.Staff != nil {
			execute = direct.ChargeRecurringMIT
		}
		result, refusal, err := execute(ctx, charge.Request{Instrument: charge.Instrument{Rail: "nmi", CustomerRef: p.Instrument.RailCustomerRef, MethodRef: p.Instrument.RailMethodRef}, AmountMinor: minor, Currency: p.Terms.Currency, OrderRef: payments.NMISaleOrderReference(in.ID, p.E2ERunID), Context: mode})
		if errors.Is(err, charge.ErrNotDispatched) && errors.Is(err, rails.ErrCredentialsRejected) {
			return holdNMICollection(ctx, h.database(), in, "NMI enrollment refused credentials", "initial_submitted", "submitted_at", intents.SubmittedDBAtKey)
		}
		if errors.Is(err, charge.ErrNotDispatched) {
			return h.completeInitialNonexecution(ctx, in, proof)
		}
		if err != nil {
			return intents.Ambiguous("initial native charge requires verification")
		}
		if refusal != nil {
			if err := intents.NewStore(h.database()).RetainInitialMembershipDecline(ctx, in, h.railRegistry(), refusal); err != nil {
				return intents.Ambiguous(err.Error())
			}
		} else {
			if result.TransactionID == "" || result.Declined {
				return intents.Ambiguous("initial native payment has no qualified candidate")
			}
			if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, map[string]any{"transaction_id": result.TransactionID}); err != nil {
				return intents.Ambiguous(err.Error())
			}
		}
		return h.Verify(ctx, in)
	}
	return intents.Ambiguous("initial membership has no charge executor")
}

func (h *InitialMembershipIntentHandler) Verify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if h.database() == nil || h.Collector.deps.lifecycle == nil {
		return intents.Ambiguous("initial membership recovery unavailable")
	}
	current, err := intents.NewStore(h.database()).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	in = current
	p, err := decodeInitialMembershipPayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	_, paid, err := intents.LoadCollectedReceipt(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if p.Terms.Amount == 0 || paid {
		return h.complete(ctx, in, intents.Succeeded(nil))
	}
	var progress map[string]any
	if len(in.ResultEvidence) > 0 && json.Unmarshal(in.ResultEvidence, &progress) != nil {
		return intents.Ambiguous("invalid enrollment progress")
	}
	refusal, refused, err := intents.LoadInitialMembershipRefusal(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if refused {
		return h.complete(ctx, in, refusal.Outcome())
	}
	if value, present := progress["initial_submitted"]; present && value != true {
		return intents.Ambiguous("invalid initial submission fence")
	}
	if progress["initial_submitted"] != true {
		return intents.Retryable("unsubmitted payment awaits gated execution")
	}
	if in.Rail == "stripe" {
		return h.verifyStripeInitial(ctx, in, p)
	}
	checkoutRail, target, err := h.cardCheckout(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if p.Terms.Amount > 0 && !paid {
		if err := h.retainInitialPayment(ctx, in, p, checkoutRail, target); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	return h.complete(ctx, in, intents.Succeeded(nil))
}

func (h *InitialMembershipIntentHandler) retainInitialPayment(ctx context.Context, in gen.BillingAction, p InitialMembershipPayload, checkoutRail rails.CardCheckoutAdapter, target rails.PSPTarget) error {
	var err error
	ref := intents.EvidenceString(in, "transaction_id")
	if ref == "" {
		var found bool
		ref, found, err = checkoutRail.FindSuccessfulSaleByOrder(ctx, target, payments.NMISaleOrderReference(in.ID, p.E2ERunID))
		if err != nil || !found {
			return errors.New("initial payment has no qualified transaction candidate")
		}
	}
	receipt, found, err := intents.ReadNMICollectionReceipt(ctx, in, h.railRegistry(), ref)
	if err != nil || !found {
		return errors.New("initial payment does not match accepted money and instrument")
	}
	if _, err = intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt); err != nil {
		return err
	}
	return nil
}

func (h *InitialMembershipIntentHandler) Resolve(ctx context.Context, in gen.BillingAction, resolution intents.Resolution) (intents.Outcome, error) {
	if resolution.Step != "" {
		return intents.Outcome{}, intents.RejectResolution("initial enrollment has no steps")
	}
	if _, err := decodeInitialMembershipPayload(in); err != nil {
		return intents.Outcome{}, err
	}
	if resolution.NotExecuted {
		current, err := intents.NewStore(h.database()).Get(ctx, in.ID)
		if err != nil {
			return intents.Outcome{}, err
		}
		var progress map[string]any
		if len(current.ResultEvidence) > 0 && json.Unmarshal(current.ResultEvidence, &progress) != nil {
			return intents.Outcome{}, errors.New("invalid enrollment progress")
		}
		if progress["initial_submitted"] == true {
			if current.Rail == "stripe" {
				return h.resolveStripeInitialNotExecuted(ctx, current)
			}
			return intents.Outcome{}, intents.RejectResolution("submitted NMI enrollment has no positive nonexecution proof contract")
		}
		return h.complete(ctx, current, intents.TerminalWithEvidence("enrollment was never submitted", map[string]any{"not_executed": true})), nil
	}
	if strings.TrimSpace(resolution.ProviderReference) == "" {
		return intents.Outcome{}, intents.RejectResolution("exact payment reference required")
	}
	if in.Rail == "stripe" {
		if _, _, err := h.stripeEngine(in); err != nil {
			return intents.Outcome{}, err
		}
		receipt, found, err := intents.ReadStripeEngineReceipt(ctx, in, h.railRegistry(), resolution.ProviderReference)
		if err != nil || !found {
			return intents.Outcome{}, intents.RejectResolution("payment does not prove accepted membership")
		}
		if _, err := intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt); err != nil {
			return intents.Outcome{}, err
		}
		return h.Verify(ctx, in), nil
	}
	if _, _, err := h.cardCheckout(in); err != nil {
		return intents.Outcome{}, err
	}
	receipt, found, err := intents.ReadNMICollectionReceipt(ctx, in, h.railRegistry(), resolution.ProviderReference)
	if err != nil || !found {
		return intents.Outcome{}, intents.RejectResolution("payment does not prove accepted membership")
	}
	if _, err := intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt); err != nil {
		return intents.Outcome{}, err
	}
	return h.Verify(ctx, in), nil
}

func (h *InitialMembershipIntentHandler) complete(ctx context.Context, in gen.BillingAction, outcome intents.Outcome) intents.Outcome {
	p, err := decodeInitialMembershipPayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	ctx = db.WithPSPID(ctx, *in.PspID)
	err = h.database().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.database().NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.Terms.CustomerID}); err != nil {
			return err
		}
		current, err := d.Gen(ctx).LockActionForInitialEnrollmentCompletion(ctx, gen.LockActionForInitialEnrollmentCompletionParams{MerchantID: in.MerchantID, ID: in.ID})
		if err != nil {
			return err
		}
		if current.PspID == nil || *current.PspID != *in.PspID || current.IdempotencyKey != in.IdempotencyKey || !bytes.Equal(current.Payload, in.Payload) {
			return errors.New("initial completion differs from accepted operation")
		}
		receipt, paid, err := intents.LoadCollectedReceipt(current)
		if err != nil {
			return err
		}
		refusal, refused, err := intents.LoadInitialMembershipRefusal(current)
		if err != nil {
			return err
		}
		success := outcome.Class == intents.OutcomeSucceeded
		if !success && !refused && outcome.Evidence["not_executed"] == true {
			if err := intents.NewStore(d).RetainUnsubmittedInitialMembership(ctx, current); err != nil {
				return err
			}
			current, err = intents.NewStore(d).Get(ctx, current.ID)
			if err != nil {
				return err
			}
			refusal, refused, err = intents.LoadInitialMembershipRefusal(current)
			if err != nil {
				return err
			}
		}
		if success && refused || !success && !refused {
			return errors.New("initial terminal decision has no matching qualified custody")
		}
		if !success {
			outcome = refusal.Outcome()
		}

		if success && (p.Terms.Amount > 0) != paid {
			return errors.New("initial completion lacks exact required payment receipt")
		}
		if !success && paid {
			return errors.New("qualified provider effects cannot be refused")
		}
		var evidence map[string]any
		if len(current.ResultEvidence) > 0 && json.Unmarshal(current.ResultEvidence, &evidence) != nil {
			return errors.New("invalid initial completion evidence")
		}
		if evidence == nil {
			evidence = map[string]any{}
		}
		// Generic diagnostic progress is not financial authority. Only the
		// validated private refusal above may populate terminal refusal fields.
		for _, key := range []string{"authentication_required", "declined", "not_executed", "request_refused", "response_code", "localization_id"} {
			delete(evidence, key)
		}

		status := intents.StatusFailedTerminal
		if success {
			status = intents.StatusSucceeded
		}
		if current.Status == intents.StatusSucceeded || current.Status == intents.StatusFailedTerminal {
			if current.Status != status {
				return errors.New("initial terminal replay conflicts")
			}
			outcome.Evidence = saleResultEvidence(evidence)
			return nil
		}
		if current.Status != intents.StatusInFlight && current.Status != intents.StatusUnknownNeedsVerify {
			return intents.ErrClaimLost
		}
		claimToken, err := intents.ClaimTokenForRow(ctx, in)
		if err != nil {
			return err
		}
		if current.ClaimToken != claimToken {
			return intents.ErrClaimLost
		}
		if success && p.Terms.ItemChange != nil {
			transaction := ""
			if paid {
				transaction = receipt.TransactionID()
			}
			evidence["subscription_id"], evidence["subscription_item_id"], evidence["provider_subscription_id"], evidence["transaction_id"], evidence["status"] = p.Terms.SubscriptionID.String(), p.Terms.ItemChange.ItemID.String(), "", transaction, "success"
			if p.Terms.ItemChange.Action == subscriptions.ItemMutationAdd {
				evidence["message"] = "Added " + p.Terms.ProductName
			} else {
				evidence["message"] = "Updated " + p.Terms.ProductName
			}
			if receipt.ReversalKind() != "" {
				evidence["message"] = "Payment reversed by the provider; subscription items unchanged"
			} else if _, err := h.Collector.deps.lifecycle.ApplyItemMutationTx(ctx, d, p.Terms, models.Rail(in.Rail), transaction, p.Instrument.Custodian, p.PurchaseIdempotencyKey, p.Staff); err != nil {
				return err
			}
			if paid {
				if err := recordInitialAttempt(ctx, d, in, p, payments.Attempt{Approved: true, TransactionID: transaction, PaymentID: &p.Terms.PaymentID}, h.Collector.now()); err != nil {
					return err
				}
			}
		} else if success && p.Terms.Adds != nil {
			transaction := ""
			if paid {
				transaction = receipt.TransactionID()
			}
			evidence["subscription_id"], evidence["provider_subscription_id"], evidence["transaction_id"], evidence["status"] = p.Terms.SubscriptionID.String(), "", transaction, "success"
			evidence["message"] = fmt.Sprintf("Now %d seats", *p.Terms.Quantity)
			if receipt.ReversalKind() != "" {
				// The provider already reversed the charge: no seats were bought.
				evidence["message"] = "Payment reversed by the provider; seats unchanged"
				if p.Terms.CreditedAmount > 0 {
					if err := restoreFiatCredit(ctx, d, h.Collector.Clock(), p.Terms.CustomerID, p.Terms.Currency,
						upgradeCreditDraw(p.PurchaseIdempotencyKey), p.Terms.CreditedAmount, p.Terms.CreditedAmount, "upgrade_void", "upgrade_void:"+in.ID.String(), nil); err != nil {
						return err
					}
				}
			} else if err := h.Collector.deps.lifecycle.AddSeatsTx(ctx, d, p.Terms, models.Rail(in.Rail), transaction, p.Instrument.Custodian, p.Staff); err != nil {
				return err
			}
			if paid {
				if err := recordInitialAttempt(ctx, d, in, p, payments.Attempt{Approved: true, TransactionID: transaction, PaymentID: &p.Terms.PaymentID}, h.Collector.now()); err != nil {
					return err
				}
			}
		} else if success && p.Upgrade() {
			transaction := ""
			if paid {
				transaction = receipt.TransactionID()
			}
			order := payments.NMISaleOrderReference(in.ID, p.E2ERunID)
			metadata := map[string]any{"order_id": order, "provider_transaction_id": transaction}
			evidence["subscription_id"], evidence["provider_subscription_id"], evidence["transaction_id"], evidence["status"] = p.Terms.Membership().String(), "", transaction, "success"
			evidence["message"] = "Upgraded to " + p.Terms.ProductName
			var attemptPaymentID *uuid.UUID
			if receipt.ReversalKind() != "" {
				// The provider already reversed the charge: the subscription stays unchanged.
				evidence["message"] = "Payment reversed by the provider; plan unchanged"
				if p.Terms.CreditedAmount > 0 {
					if err := restoreFiatCredit(ctx, d, h.Collector.Clock(), p.Terms.CustomerID, p.Terms.Currency,
						upgradeCreditDraw(p.PurchaseIdempotencyKey), p.Terms.CreditedAmount, p.Terms.CreditedAmount, "upgrade_void", "upgrade_void:"+in.ID.String(), nil); err != nil {
						return err
					}
				}
			} else {
				upgraded, err := h.Collector.deps.lifecycle.UpgradeEngineInPlaceTx(ctx, d, p.Terms, models.Rail(in.Rail), transaction, p.Instrument.Custodian, "", p.Staff, metadata)
				if err != nil {
					return err
				}
				attemptPaymentID = &p.Terms.PaymentID
				if upgraded.Status == models.StatusEnded {
					if p.Terms.CreditedAmount > 0 {
						if err := restoreFiatCredit(ctx, d, h.Collector.Clock(), p.Terms.CustomerID, p.Terms.Currency,
							upgradeCreditDraw(p.PurchaseIdempotencyKey), p.Terms.CreditedAmount, p.Terms.CreditedAmount, "upgrade_void", "upgrade_void:"+in.ID.String(), nil); err != nil {
							return err
						}
					}
					evidence["message"] = "Subscription ended before the upgrade settled; nothing was charged"
					if paid {
						clock := h.Collector.Clock()
						payment, err := payments.NewPaymentService(d, clock).GetByID(ctx, p.Terms.PaymentID)
						if err != nil {
							return err
						}
						refundQueued, err := intents.RefundChargeAfterCancel(ctx, d, payment, clock)
						if err != nil {
							return err
						}
						if refundQueued {
							evidence["message"] = "Subscription ended before the upgrade settled; this charge is being refunded"
						} else {
							evidence["message"] = "Subscription ended before the upgrade settled; the merchant will refund this charge"
						}
					}
				} else if paid && p.Initiator() == charge.InitiatorCustomer {
					// The customer agreed to the new amount: its charge refreshes
					// the membership's mandate, as a new enrollment's records one.
					if err := payments.RecordNetworkTransactionID(ctx, d.Gen(ctx), in.MerchantID, p.Terms.PaymentMethodID, receipt.NetworkTransactionID(), h.Collector.now()); err != nil {
						return err
					}
					if _, err := payments.ReplaceMandate(ctx, d.Gen(ctx), enrollmentMandate(in, p, receipt, paid, transaction), h.Collector.now()); err != nil {
						return err
					}
				}
			}
			if paid {
				if err := recordInitialAttempt(ctx, d, in, p, payments.Attempt{Approved: true, TransactionID: transaction, PaymentID: attemptPaymentID}, h.Collector.now()); err != nil {
					return err
				}
			}
		} else if success {
			transaction := ""
			if paid {
				transaction = receipt.TransactionID()
			}
			order := payments.NMISaleOrderReference(in.ID, p.E2ERunID)
			metadata := p.Staff.Metadata(map[string]any{"order_id": order, "provider_transaction_id": transaction})
			if reversal := receipt.ReversalKind(); reversal != "" {
				metadata["initial_payment_reversal"] = reversal
			}
			created, _, err := h.Collector.deps.lifecycle.CreateMembershipTx(ctx, d, &subscriptions.CreateMembershipParams{Prepared: &p.Terms, PaymentCustodian: p.Instrument.Custodian, InitialPaymentReversal: receipt.ReversalKind(), UserID: p.Terms.CustomerID.String(), PriceID: p.Terms.PriceID, Rail: models.Rail(in.Rail), TransactionID: transaction, Amount: p.Terms.Amount, AmountProvided: true, Currency: p.Terms.Currency, PurchasedAt: &p.Terms.AcceptedAt, PaymentMetadata: metadata})
			if err != nil {
				return err
			}
			if p.Staff != nil && created != nil {
				if _, err := subscriptions.QueueStaffChangeNotice(ctx, d, created, subscriptions.StaffChangeNotice{
					Key: p.Terms.PaymentID.String(), PriceID: p.Terms.PriceID, ProductName: p.Terms.ProductName, Quantity: p.Terms.Quantity,
					Charged: p.Terms.Amount, Currency: p.Terms.Currency, TransactionID: transaction, NextAmount: p.Terms.RecurringAmount, EffectiveAt: p.Terms.AcceptedAt,
				}); err != nil {
					return err
				}
			}
			if paid {
				if err := recordInitialAttempt(ctx, d, in, p, payments.Attempt{Approved: true, TransactionID: transaction, PaymentID: &p.Terms.PaymentID}, h.Collector.now()); err != nil {
					return err
				}
			}
			if paid && p.Initiator() == charge.InitiatorCustomer {
				if err := payments.RecordNetworkTransactionID(ctx, d.Gen(ctx), in.MerchantID, p.Terms.PaymentMethodID, receipt.NetworkTransactionID(), h.Collector.now()); err != nil {
					return err
				}
			}
			if _, err := payments.CreateMandate(ctx, d.Gen(ctx), enrollmentMandate(in, p, receipt, paid, transaction)); err != nil {
				return err
			}
			evidence["subscription_id"], evidence["provider_subscription_id"], evidence["transaction_id"], evidence["status"], evidence["message"] = p.Terms.SubscriptionID.String(), "", transaction, "success", "Subscription created successfully"
			if receipt.ReversalKind() != "" {
				evidence["message"] = "Payment recorded; enrollment canceled after provider reversal"
			}
		} else {
			if p.Terms.CreditedAmount > 0 {
				if err := restoreFiatCredit(ctx, d, h.Collector.Clock(), p.Terms.CustomerID, p.Terms.Currency,
					upgradeCreditDraw(p.PurchaseIdempotencyKey), p.Terms.CreditedAmount, p.Terms.CreditedAmount, "upgrade_void", "upgrade_void:"+in.ID.String(), nil); err != nil {
					return err
				}
			}
			if answer, transaction, declined := refusal.Declined(); declined && p.Terms.Amount > 0 {
				if err := recordInitialAttempt(ctx, d, in, p, payments.Attempt{Answer: answer, TransactionID: transaction}, h.Collector.now()); err != nil {
					return err
				}
			}
			for key, value := range outcome.Evidence {
				evidence[key] = value
			}
		}
		if record := intents.OperatorResolutionRecord(ctx); record != nil {
			evidence["operator_resolution"] = record
		}
		raw, err := json.Marshal(evidence)
		if err != nil {
			return err
		}
		reason := outcome.Reason
		n, err := d.Gen(ctx).CompleteInitialEnrollmentOutcome(ctx, gen.CompleteInitialEnrollmentOutcomeParams{MerchantID: in.MerchantID, ID: in.ID, ClaimToken: claimToken, Status: status, Evidence: raw, Reason: &reason, Now: h.Collector.now()})
		if err != nil {
			return err
		}
		if n != 1 {
			return intents.ErrClaimLost
		}
		outcome.Evidence = saleResultEvidence(evidence)
		return nil
	})
	if err != nil {
		return intents.Ambiguous("initial receipts retained; local completion pending: " + err.Error())
	}
	return outcome
}

// nmiIntentClientName picks the client-resolution name for an NMI intent: the
// payload's pinned PSP, else the intent's rail (active account).
func nmiIntentClientName(psp, rail string) string {
	if name := strings.ToLower(strings.TrimSpace(psp)); name != "" {
		return name
	}
	return strings.ToLower(strings.TrimSpace(rail))
}

// finalize registers the confirmed remote subscription locally through the
// standard registration path (idempotent: existing rows are activated /
// answered, not duplicated) and completes the request-level idempotency
// record so client replays get the cached response.

type initialMembershipFence func(context.Context, *intents.Store) (intents.InitialMembershipNonexecutionProof, bool, error)

func (h *InitialMembershipIntentHandler) fenceInitialMembership(ctx context.Context, in gen.BillingAction, p InitialMembershipPayload) (intents.InitialMembershipNonexecutionProof, bool, error) {
	return h.fenceInitialMembershipWith(ctx, in, p, func(ctx context.Context, s *intents.Store) (intents.InitialMembershipNonexecutionProof, bool, error) {
		return s.BeginInitialMembershipPayment(ctx, in, h.Collector.now())
	})
}

func (h *InitialMembershipIntentHandler) fenceInitialMembershipResend(ctx context.Context, in gen.BillingAction, p InitialMembershipPayload, attempt int) (intents.InitialMembershipNonexecutionProof, bool, error) {
	return h.fenceInitialMembershipWith(ctx, in, p, func(ctx context.Context, s *intents.Store) (intents.InitialMembershipNonexecutionProof, bool, error) {
		return s.BeginLostInitialMembershipResend(ctx, in, attempt, h.Collector.now())
	})
}

func (h *InitialMembershipIntentHandler) fenceInitialMembershipWith(ctx context.Context, in gen.BillingAction, p InitialMembershipPayload, fence initialMembershipFence) (intents.InitialMembershipNonexecutionProof, bool, error) {
	var proof intents.InitialMembershipNonexecutionProof
	submitted := false
	err := h.database().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.database().NewWithPgxTx(tx)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.Terms.CustomerID}); err != nil {
			return err
		}
		method, err := d.Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: in.MerchantID, ID: p.Terms.PaymentMethodID})
		if err != nil {
			return err
		}
		if method.CustomerID != p.Terms.CustomerID || !payments.Chargeable(method) {
			return payments.ErrInstrumentChanged
		}
		if err = p.Instrument.Matches(method); err != nil {
			return err
		}
		if err = payments.RecheckMandate(ctx, d.Gen(ctx), in.MerchantID, p.Instrument.Mandate); err != nil {
			return errors.Join(payments.ErrInstrumentChanged, err)
		}
		var deploymentURL string
		if h.Collector != nil && h.Collector.deps != nil {
			if cfg := h.Collector.deps.effectiveConfig(); cfg != nil {
				deploymentURL = cfg.HyperSwitch.APIBaseURL
			}
		}
		var reg *custodians.Registry
		if h.Collector != nil && h.Collector.deps != nil {
			reg = h.Collector.deps.custodians
		}
		if err := payments.RecheckCustodianBinding(ctx, reg, d.Gen(ctx), payments.CustodyOf(d), method, p.Instrument.PSPID, deploymentURL, p.CustodianBinding); err != nil {
			return err
		}
		proof, submitted, err = fence(ctx, intents.NewStore(d))
		return err
	})
	return proof, submitted, err
}

func (h *InitialMembershipIntentHandler) completeInitialNonexecution(ctx context.Context, in gen.BillingAction, proof intents.InitialMembershipNonexecutionProof) intents.Outcome {
	if err := intents.NewStore(h.database()).RetainInitialMembershipNonexecution(ctx, in, proof); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.Verify(ctx, in)
}

// recordInitialAttempt records the enrollment charge's answer in its
// completion transaction.
func recordInitialAttempt(ctx context.Context, d *db.DB, in gen.BillingAction, p InitialMembershipPayload, a payments.Attempt, at time.Time) error {
	a.MerchantID, a.CustomerID, a.PSPID, a.Rail = in.MerchantID, p.Terms.CustomerID, *in.PspID, in.Rail
	a.Kind, a.Owner, a.At, a.Target, a.Step = payments.AttemptKindInitial, payments.OwnerOf(p.Terms.CollectionPolicy), at, p.Terms.PriceID.String(), "charge"
	if p.Change() {
		a.Kind = payments.AttemptKindUpgrade
	}
	a.Amount, a.Currency = p.Terms.Amount, p.Terms.Currency
	membership := p.Terms.Membership()
	a.SubscriptionID, a.PaymentMethodID, a.ActionID = &membership, &p.Terms.PaymentMethodID, &in.ID
	a.TokenType = charge.TokenTypePSPToken
	if p.Instrument.Proxied() {
		a.TokenType = charge.TokenTypePANViaProxy
	}
	a.Sent = p.Instrument.Mandate
	return payments.RecordAttempt(ctx, d.Gen(ctx), a)
}

// enrollmentMandate is the recurring mandate an enrollment's charge
// establishes for its membership. It cites the card's lineage the charge used,
// or that charge when it stored the card; without a charge (a later start) it
// waits for its first storing transaction.
func enrollmentMandate(in gen.BillingAction, p InitialMembershipPayload, receipt intents.CollectedReceipt, paid bool, transaction string) payments.MandateAgreement {
	lineage := p.Instrument.Mandate
	if lineage == nil && paid {
		ref := transaction
		if in.Rail == "stripe" {
			ref = receipt.StripeEnginePaymentIntentID()
		}
		lineage = &charge.Mandate{InitialTransactionID: ref, NetworkTransactionID: receipt.NetworkTransactionID()}
	}
	membership := p.Terms.Membership()
	return payments.MandateAgreement{MerchantID: in.MerchantID, CustomerID: p.Terms.CustomerID, PaymentMethodID: p.Terms.PaymentMethodID, PSPID: *in.PspID,
		Rail: in.Rail, Kind: charge.AgreementRecurring, SubscriptionID: &membership, Lineage: lineage, AcceptedAt: p.Terms.AcceptedAt}
}
