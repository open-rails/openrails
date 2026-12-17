package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/retry"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// ErrPurchaseProcessing is returned when the provider write's outcome is not
// yet final (transport-ambiguous charge being verified, parked on an
// offline/misconfigured provider, or racing executor). The durable intent
// finishes the work out-of-band; the client may retry with the SAME
// idempotency key to observe the final result. It is never a decline.
var ErrPurchaseProcessing = errors.New("payment is processing; retry with the same idempotency key to check the result")

var errNMIUnavailable = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "NMI cannot be read now; retry")

func NMISaleIdempotencyKey(key string) string {
	return payments.TypeCardSale + ":" + strings.TrimSpace(key)
}

type CardSaleIntentHandler struct {
	Collector *Collector
	Policy    intents.BackoffPolicy
	Log       *slog.Logger
}

func NewCardSaleIntentHandler(logger *slog.Logger, collector *Collector) *CardSaleIntentHandler {
	return &CardSaleIntentHandler{Collector: collector, Policy: intents.DefaultBackoff, Log: logger}
}
func (h *CardSaleIntentHandler) Type() string { return payments.TypeCardSale }
func (h *CardSaleIntentHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}
func (h *CardSaleIntentHandler) PrunePolicy() (bool, bool)    { return true, true }
func (h *CardSaleIntentHandler) CommitsTerminalOutcome() bool { return true }
func (h *CardSaleIntentHandler) cardCheckout(in gen.BillingAction) (rails.CardCheckoutAdapter, rails.PSPTarget, error) {
	if h.Collector == nil || h.Collector.deps == nil || h.Collector.deps.railsRegistry == nil {
		return nil, rails.PSPTarget{}, errors.New("accepted NMI account cannot be armed")
	}
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return nil, rails.PSPTarget{}, errors.New("accepted NMI account cannot be armed")
	}
	adapter, ok := rails.As[rails.CardCheckoutAdapter](h.Collector.deps.railsRegistry, models.Rail(in.Rail))
	if !ok {
		return nil, rails.PSPTarget{}, errors.New("accepted NMI account cannot be armed")
	}
	return adapter, rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         *in.PspID,
		Rail:       models.Rail(in.Rail),
	}, nil
}

func (h *CardSaleIntentHandler) CheckRelevance(context.Context, gen.BillingAction) (intents.Relevance, error) {
	return intents.StillRelevant(), nil
}
func (h *CardSaleIntentHandler) database() *db.DB {
	if h.Collector == nil || h.Collector.deps == nil {
		return nil
	}
	return h.Collector.deps.db
}

func (h *CardSaleIntentHandler) Execute(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if h.database() == nil {
		return intents.Parked("purchase sale service not wired")
	}
	current, err := intents.NewStore(h.database()).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("cannot load accepted sale: " + err.Error())
	}
	var progress map[string]any
	if len(current.ResultEvidence) > 0 {
		if err := json.Unmarshal(current.ResultEvidence, &progress); err != nil {
			return intents.Ambiguous("invalid canonical sale progress")
		}
	}
	if current.Status == intents.StatusSucceeded || current.Status == intents.StatusFailedTerminal {
		return h.Verify(ctx, current)
	}
	if progress["sale_submitted"] == true {
		if current.Rail == string(models.RailStripe) {
			return h.recoverStripeSale(ctx, current)
		}
		return h.Verify(ctx, current)
	}
	in = current
	p, err := payments.DecodeNMISalePayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if in.Rail == string(models.RailStripe) {
		return h.executeStripeSale(ctx, in, p)
	}
	var directCard *cardguard.Card
	if p.DirectCard {
		directCard = cardguard.CardFrom(ctx)
		if !config.DirectCardEnabled(h.Collector.deps.effectiveConfig()) {
			return h.complete(ctx, in, nil, intents.TerminalWithEvidence(payments.ErrDirectCardNotEnabled.Error(), map[string]any{"not_executed": true}))
		}
		if directCard == nil {
			return h.complete(ctx, in, nil, intents.TerminalWithEvidence("the request that carried the card ended before it was sent; enter the card again", map[string]any{"not_executed": true, "reenter_card": true}))
		}
	}
	checkoutRail, target, err := h.cardCheckout(in)
	if err != nil {
		if p.DirectCard {
			return h.complete(ctx, in, nil, intents.TerminalWithEvidence("accepted NMI account cannot be armed; enter the card again", map[string]any{"not_executed": true, "reenter_card": true}))
		}
		return intents.Parked("accepted NMI account cannot be armed")
	}
	if err := checkoutRail.CheckWritable(ctx, target); err != nil {
		if p.DirectCard {
			return h.complete(ctx, in, nil, intents.TerminalWithEvidence("accepted NMI account is not writable; enter the card again", map[string]any{"not_executed": true, "reenter_card": true}))
		}
		if errors.Is(err, rails.ErrCredentialsRejected) && !p.NewCard {
			return holdNMICollection(ctx, h.database(), in, "NMI sale refused credentials")
		}
		if errors.Is(err, rails.ErrProviderReadOnly) {
			return intents.Parked("nmi client is read-only")
		}
		return intents.Parked("accepted NMI account cannot be armed")
	}
	// A one-off buy on a saved card is a one-click use of its card-on-file
	// lineage, or stores it; an invoice with a recurring line opens a recurring
	// agreement.
	chargeCtx := p.Instrument.Cites(charge.InitiatorCustomer, p.Agreement())
	if err := charge.ValidateContext(chargeCtx); err != nil {
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence(err.Error(), map[string]any{"not_executed": true}))
	}
	desc, _ := custodians.DescriptorOf(p.Instrument.Custodian)
	var sessionProxy *proxyChargeBridge
	if desc.CaptureMode == custodians.CaptureSession {
		proxyTarget, err := checkoutRail.ProxyTarget(ctx, target)
		if err != nil {
			return intents.Parked(err.Error())
		}
		if sessionProxy, err = armCustodianProxyFromInstrument(ctx, h.Collector.deps.custodians, h.Collector.deps.railsRegistry, h.Collector.deps.config, h.database(), h.Collector.deps.custodianTransports, p.CustodianBinding, p.Instrument, target, proxyTarget, true, true); err != nil {
			return intents.Parked(err.Error())
		}
	}
	var tokenProxy *proxyChargeBridge
	if desc.CaptureMode == custodians.CaptureTokenIntent {
		if h.Collector.deps.config == nil {
			return intents.Parked("custodian sale writes unavailable")
		}
		if posture := (controls.View{DB: h.database()}).Posture(ctx, in.MerchantID); posture.ReadOnly() {
			return intents.Parked("custodian sale writes unavailable: " + posture.Reason)
		}
		if p.Instrument.CustodianID == uuid.Nil {
			return intents.Parked("accepted custody is missing")
		}
		cfg, creds, capture, err := h.Collector.tokenCapture(db.WithCustodianID(ctx, p.Instrument.CustodianID), *in.PspID)
		if err != nil {
			return intents.Parked("custodian custody cannot be armed: " + err.Error())
		}
		if cfg.Custody.Custodian != p.Instrument.Custodian {
			return intents.Parked("accepted custody kind changed")
		}
		if p.Token == "" {
			if _, err := capture.InspectStoredToken(ctx, creds, p.Instrument.RailMethodRef); err != nil {
				if errors.Is(err, custodians.ErrTokenOwnershipMismatch) {
					return h.complete(ctx, in, nil, intents.TerminalWithEvidence("platform saved card belongs to another merchant", map[string]any{"not_executed": true}))
				}
				return intents.Parked("platform saved card cannot be verified")
			}
		} else {
			if _, err := capture.InspectTokenIntent(ctx, creds, p.Token); err != nil {
				if errors.Is(err, custodians.ErrTokenOwnershipMismatch) {
					return h.complete(ctx, in, nil, intents.TerminalWithEvidence("platform collection belongs to another merchant", map[string]any{"not_executed": true}))
				}
				return intents.Parked("platform collection cannot be verified")
			}
		}
		src := custodians.ProxyChargeSource{TokenIntentID: p.Token}
		if p.Token == "" {
			src.MethodRef = p.Instrument.RailMethodRef
		}
		tokenProxy, err = h.Collector.proxyCharger(ctx, cfg, creds, src)
		if err != nil {
			return intents.Parked("custodian custody cannot be armed: " + err.Error())
		}
	}
	ctx, releaseProbe, allowed := beginBreakerDispatch(ctx, h.Collector.Breaker(), h.database(), in, p.RecoveryProbe)
	if !allowed {
		return h.skipUnavailableSalePSP(ctx, in, p)
	}
	defer releaseProbe()
	if outcome, fenced := h.fenceSale(ctx, in, p); !fenced {
		return outcome
	}
	if p.ZeroVerify() {
		return h.executeNMIZeroVerify(ctx, in, p, checkoutRail, target, sessionProxy, tokenProxy, directCard)
	}
	minor, err := moneyutil.NativeToRailMinorExact(p.Currency, p.Amount)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if sessionProxy != nil {
		return h.submitSessionProxySale(ctx, in, p, sessionProxy, minor)
	}
	if tokenProxy != nil {
		return h.submitTokenProxySale(ctx, in, p, tokenProxy, minor)
	}
	saleParams := rails.CardSaleParams{
		CustomerRef:      p.Instrument.RailCustomerRef,
		MethodRef:        p.Instrument.RailMethodRef,
		AmountMinor:      minor,
		Currency:         p.Currency,
		OrderDescription: p.Description,
		OrderRef:         payments.NMISaleOrderReference(in.ID, p.E2ERunID),
		ChargeContext:    chargeCtx,
	}
	if p.Token != "" {
		// An invoice's new card: one sale charges it and, unless it is kept for
		// this purchase only, saves it in a new vault.
		saleParams.PaymentToken = p.Token
		if p.SavesCard() {
			saleParams.SaveCard = true
			saleParams.Billing = newCardVault(p.Billing)
		}
	} else if p.DirectCard {
		// Direct-card pass-through (SAQ D): ephemeral card from request context.
		saleParams.Card = directCard
		if p.SavesCard() {
			saleParams.SaveCard = true
			saleParams.Billing = newCardVault(p.Billing)
		}
	}
	providerCtx, cancel := breakerProviderContext(ctx)
	response, callErr := checkoutRail.SubmitCardSale(providerCtx, target, saleParams)
	cancel()
	if callErr != nil {
		if errors.Is(callErr, rails.ErrCredentialsRejected) && !rails.RequiresVerification(callErr) {
			recordBreakerFailure(ctx, h.Collector.Breaker(), h.database(), in.MerchantID, uuidOf(in.PspID), breakerProbe(ctx), true)
			return h.saleCredentialsRefused(ctx, in, p)
		}
		duplicate := errors.Is(callErr, rails.ErrDuplicateTransaction)
		if !duplicate && !errors.Is(callErr, rails.ErrSaleRefused) && rails.RequiresVerification(callErr) {
			recordBreakerFailure(ctx, h.Collector.Breaker(), h.database(), in.MerchantID, uuidOf(in.PspID), breakerProbe(ctx), psphealth.IsImmediateOpenError(callErr))
			return intents.Ambiguous("sale outcome requires provider verification")
		}
		var refusal *rails.CardRefusal
		evidence := map[string]any{"request_refused": true}
		if errors.Is(callErr, nmiint.ErrNotDispatched) {
			evidence["not_dispatched"] = true
		}
		reason := "provider refused the sale request"
		if duplicate {
			// NMI's duplicate check refused this unique order unprocessed.
			evidence["duplicate_refused"] = true
			evidence["not_dispatched"] = true
			evidence["failure_code"] = string(billing.CodePaymentDuplicateRefused)
			reason = "the payment provider refused the charge as a duplicate of an identical charge just made on this card; nothing was charged"
		} else if errors.As(callErr, &refusal) {
			evidence = map[string]any{"declined": true, "response_code": refusal.ResponseCode, "localization_id": refusal.Code, "avs_response": refusal.AVS, "cvv_response": refusal.CVV, "decline_transaction_id": refusal.TransactionID}
			attachCardRefusalAdvice(evidence, refusal)
			reason = "sale declined"
			if errors.Is(callErr, rails.ErrSaleRefused) {
				evidence = map[string]any{"request_refused": true, "gateway_refused": true, "not_dispatched": true, "response_code": refusal.ResponseCode, "localization_id": refusal.Code}
				attachCardRefusalAdvice(evidence, refusal)
				reason = "provider refused the sale request"
				if !p.NewCard && checkoutRail.VaultGone(ctx, target, refusal, p.Instrument.RailCustomerRef) {
					raw, _ := json.Marshal(map[string]any{"operation_id": in.ID, "payment_method_id": p.PaymentMethodID, "psp_id": in.PspID})
					action := fmt.Sprintf("NMI answers the saved card %s missing under this PSP's current key, so the customer's payment with it was refused; check the PSP credentials, then ask the customer to add a new card. This closes when a payment with the card succeeds", p.PaymentMethodID)
					if _, err := incidents.Raise(ctx, h.database().Gen(ctx), incidents.Incident{Merchant: in.MerchantID, Type: incidents.CardMissing, PSP: in.PspID,
						Subject: SaleVaultMissing, Action: action, Evidence: raw}, incidents.Item{Key: p.PaymentMethodID.String(), Body: raw}); err != nil {
						h.Log.ErrorContext(ctx, "NMI sale: could not record the missing-vault finding", logx.Err(err), "operation_id", in.ID)
					}
				}
			}
			// A new card's display metadata comes from p.Card (for direct-card
			// sales) or NMI's transaction report (for token sales).
			if p.Card != nil {
				if p.Card.Brand != "" {
					evidence["card_brand"] = p.Card.Brand
				}
				if p.Card.Last4 != "" {
					evidence["card_last4"] = p.Card.Last4
				}
			}
			if (p.Token != "" || p.DirectCard) && refusal.TransactionID != "" && (evidence["card_brand"] == nil || evidence["card_last4"] == nil) {
				if brand, last4, err := checkoutRail.ReadTransactionCard(ctx, target, refusal.TransactionID); err != nil {
					h.Log.WarnContext(ctx, "read the declined new card", logx.Err(err), "transaction_id", refusal.TransactionID)
				} else {
					if brand != "" {
						evidence["card_brand"] = brand
					}
					if last4 != "" {
						evidence["card_last4"] = last4
					}
				}
			}
			// A declined card is no stored credential: drop a vault the
			// sale asked for and the gateway made anyway.
			if saleParams.SaveCard && refusal.CustomerVaultID != "" {
				if err := intents.DiscardVault(ctx, h.database(), in.MerchantID, uuidOf(in.PspID), refusal.CustomerVaultID, h.Collector.now()); err != nil {
					h.Log.WarnContext(ctx, "queue the declined new card's vault removal", logx.Err(err), "vault_id", refusal.CustomerVaultID)
				}
			}
		}
		if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); err != nil {
			return intents.Ambiguous("cannot retain sale refusal: " + err.Error())
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence(reason, evidence))
	}
	if response.TransactionID == "" {
		return intents.Ambiguous("sale response has no transaction candidate")
	}
	// A new card kept for this purchase only is named by NMI's read alone:
	// its payment waits for the read to show which card paid.
	if response.Approved && (!p.NewCard || saleParams.SaveCard || p.Card != nil) {
		facts := rails.SaleEvidence{
			TransactionID: response.TransactionID, OrderReference: saleParams.OrderRef,
			Amount: minor, Currency: p.Currency, Approved: true, FromAnswer: true,
			NetworkTransactionID: response.NetworkTransactionID,
		}
		if saleParams.SaveCard {
			facts.CustomerVaultID = response.CustomerVaultID
		} else if !p.NewCard {
			facts.CustomerVaultID = p.Instrument.RailCustomerRef
		}
		if p.Card != nil {
			facts.CardBrand, facts.CardLast4 = p.Card.Brand, p.Card.Last4
		}
		if receipt, err := intents.QualifyNMICollectionReceipt(in, facts); err == nil {
			receipt, err = intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt)
			if err != nil {
				return intents.Ambiguous("cannot retain sale receipt: " + err.Error())
			}
			return h.complete(ctx, in, &receipt, intents.Succeeded(nil))
		}
	}
	return h.collect(ctx, in, response.TransactionID)
}

func (h *CardSaleIntentHandler) skipUnavailableSalePSP(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload) intents.Outcome {
	if len(p.FailoverRoutes) == 0 {
		return intents.Parked(probeUnavailable)
	}
	return h.complete(ctx, in, nil, intents.TerminalWithEvidence(probeUnavailable, map[string]any{
		"not_executed": true, "not_executed_code": intents.NonexecutionPSPUnavailable,
	}))
}

func (h *CardSaleIntentHandler) saleCredentialsRefused(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload) intents.Outcome {
	const reason = "NMI sale refused credentials"
	if !p.NewCard {
		return holdNMICollection(ctx, h.database(), in, reason, "sale_submitted", "submitted_at", intents.SubmittedDBAtKey)
	}
	if err := intents.NewStore(h.database()).TakeBackProgress(ctx, in, "sale_submitted", "submitted_at", intents.SubmittedDBAtKey); err != nil {
		return intents.Ambiguous("record NMI credential refusal: " + err.Error())
	}
	return h.complete(ctx, in, nil, intents.TerminalWithEvidence(reason+"; enter the card again", map[string]any{"not_executed": true, "reenter_card": true}))
}

// submitSessionProxySale charges an invoice's session-captured custodian card
// through the custodian's NMI proxy: the customer-present storing charge of the
// subscription the invoice opens.
func (h *CardSaleIntentHandler) submitSessionProxySale(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload, proxy *proxyChargeBridge, minor moneyutil.Cents) intents.Outcome {
	providerCtx, cancel := breakerProviderContext(ctx)
	result, refusal, err := proxy.ChargeInitialRecurring(providerCtx, charge.Request{Instrument: charge.Instrument{Rail: "nmi", CustomerRef: p.Instrument.RailCustomerRef, MethodRef: p.Instrument.RailMethodRef},
		AmountMinor: minor, Currency: p.Currency, Description: p.Description, OrderRef: payments.NMISaleOrderReference(in.ID, p.E2ERunID), Context: p.Instrument.Cites(charge.InitiatorCustomer, p.Agreement())})
	cancel()
	return h.proxyOutcome(ctx, in, p, result, refusal, err)
}

// submitTokenProxySale charges a collected or saved token-vault card through
// the custodian's proxy, in the customer's presence.
func (h *CardSaleIntentHandler) submitTokenProxySale(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload, proxy *proxyChargeBridge, minor moneyutil.Cents) intents.Outcome {
	source := custodians.ProxyChargeSource{TokenIntentID: p.Token}
	if p.Token == "" {
		source.MethodRef = p.Instrument.RailMethodRef
	}
	providerCtx, cancel := breakerProviderContext(ctx)
	result, refusal, err := proxy.WithSource(source).Sale(providerCtx, charge.Request{Instrument: charge.Instrument{Rail: string(models.RailNMI)},
		AmountMinor: minor, Currency: p.Currency, Description: p.Description, OrderRef: payments.NMISaleOrderReference(in.ID, p.E2ERunID), Context: p.Instrument.Cites(charge.InitiatorCustomer, p.Agreement())})
	cancel()
	return h.proxyOutcome(ctx, in, p, result, refusal, err)
}

// proxyOutcome is a custodian proxy's answer to a sale: refused before it
// reached the gateway, declined there, or charged.
func (h *CardSaleIntentHandler) proxyOutcome(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload, result charge.Result, refusal *rails.CardRefusal, err error) intents.Outcome {
	if errors.Is(err, charge.ErrNotDispatched) && errors.Is(err, rails.ErrCredentialsRejected) {
		recordBreakerFailure(ctx, h.Collector.Breaker(), h.database(), in.MerchantID, uuidOf(in.PspID), breakerProbe(ctx), true)
		return h.saleCredentialsRefused(ctx, in, p)
	}
	var evidence map[string]any
	reason := "sale declined"
	switch {
	case errors.Is(err, charge.ErrNotDispatched):
		evidence, reason = map[string]any{"request_refused": true, "not_dispatched": true}, "the custodian refused the sale before sending it"
	case errors.Is(err, rails.ErrDuplicateTransaction):
		// The gateway refused this unique order without processing it.
		evidence = map[string]any{"request_refused": true, "duplicate_refused": true, "not_dispatched": true, "failure_code": string(billing.CodePaymentDuplicateRefused)}
		reason = "the payment provider refused the charge as a duplicate of an identical charge just made on this card; nothing was charged"
	case errors.Is(err, rails.ErrSaleRefused):
		errors.As(err, &refusal)
		fallthrough
	case err == nil && refusal != nil:
		evidence = map[string]any{"declined": true, "response_code": refusal.ResponseCode, "localization_id": refusal.Code, "avs_response": refusal.AVS, "cvv_response": refusal.CVV, "decline_transaction_id": refusal.TransactionID}
		attachCardRefusalAdvice(evidence, refusal)
		if errors.Is(err, rails.ErrSaleRefused) {
			evidence = map[string]any{"request_refused": true, "gateway_refused": true, "not_dispatched": true, "response_code": refusal.ResponseCode, "localization_id": refusal.Code}
			attachCardRefusalAdvice(evidence, refusal)
			reason = "provider refused the sale request"
		}
		p, decodeErr := payments.DecodeNMISalePayload(in)
		if decodeErr != nil {
			return intents.Ambiguous(decodeErr.Error())
		}
		if p.Token != "" && p.SavesCard() && refusal.CustomerVaultID != "" {
			if err := intents.DiscardVault(ctx, h.database(), in.MerchantID, uuidOf(in.PspID), refusal.CustomerVaultID, h.Collector.now()); err != nil {
				h.Log.WarnContext(ctx, "queue the declined new card's vault removal", logx.Err(err), "vault_id", refusal.CustomerVaultID)
			}
		}
	case err != nil:
		recordBreakerFailure(ctx, h.Collector.Breaker(), h.database(), in.MerchantID, uuidOf(in.PspID), breakerProbe(ctx), psphealth.IsImmediateOpenError(err))
		return intents.Ambiguous("sale outcome requires provider verification")
	case result.TransactionID == "" || result.Declined:
		return intents.Ambiguous("sale response has no transaction candidate")
	default:
		if ntid := strings.TrimSpace(result.NetworkTransactionID); ntid != "" {
			if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, map[string]any{"network_transaction_id": ntid}); err != nil {
				h.Log.WarnContext(ctx, "sale: could not retain direct-post network_transaction_id", logx.Err(err), "operation_id", in.ID)
			}
		}
		return h.collectWithNTID(ctx, in, result.TransactionID, result.NetworkTransactionID)
	}
	if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); err != nil {
		return intents.Ambiguous("cannot retain sale refusal: " + err.Error())
	}
	return h.complete(ctx, in, nil, intents.TerminalWithEvidence(reason, evidence))
}

// recheckSaleInstrument verifies the accepted payment method and mandates still
// match before a first submission or armed Stripe resend.
func (h *CardSaleIntentHandler) recheckSaleInstrument(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload) error {
	// A new card is saved by the sale itself: no method exists yet.
	if p.NewCard {
		return nil
	}
	customerID, err := uuid.Parse(p.UserID)
	if err != nil {
		return payments.ErrInstrumentChanged
	}
	return h.database().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := h.database().NewWithPgxTx(tx)
		_, err := ValidateAndFenceInstrument(ctx, txdb, txdb.Gen(ctx), instrumentFenceParams{
			MerchantID:      in.MerchantID,
			CustomerID:      customerID,
			PaymentMethodID: p.PaymentMethodID,
			Instrument:      p.Instrument,
			ExtraMandate:    p.ReuseConsent,
		})
		return err
	})
}

// fenceSale re-checks the accepted instrument and takes the write-once
// submission fence. Only the fence winner may send money.
func (h *CardSaleIntentHandler) fenceSale(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload) (intents.Outcome, bool) {
	if err := h.recheckSaleInstrument(ctx, in, p); err != nil {
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("instrument changed before submission", map[string]any{"not_executed": true})), false
	}
	// The submission time starts receipt observation and Stripe idempotency
	// retention tracking. Written before the fence, so a fenced sale carries it.
	var submitted bool
	err := h.database().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.database().NewWithPgxTx(tx)
		budgeted := p.InvoiceID != uuid.Nil && !p.NewCard && !p.ZeroVerify()
		q := d.Gen(ctx)
		if budgeted {
			customer, err := uuid.Parse(p.UserID)
			if err != nil {
				return err
			}
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: customer}); err != nil {
				return err
			}
			if _, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: in.MerchantID, ID: p.InvoiceID}); err != nil {
				return err
			}
		}
		store := intents.NewStore(d)
		if _, err := store.RecordProgressIfAbsent(ctx, in.ID, "submitted_at", h.Collector.now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		var err error
		submitted, err = store.RecordProgressIfAbsent(ctx, in.ID, "sale_submitted", true)
		if err != nil || !submitted || !budgeted {
			return err
		}
		return checkAuthorizationBudget(ctx, q, in, p.InvoiceID, p.PaymentMethodID, h.Collector.now())
	})
	if _, ok := errors.AsType[*authorizationBudgetSpent](err); ok {
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence(err.Error(), map[string]any{"not_executed": true})), false
	}
	if err != nil {
		return intents.Ambiguous("cannot retain sale submission fence: " + err.Error()), false
	}
	if !submitted {
		return h.Verify(ctx, in), false
	}
	return intents.Outcome{}, true
}

func (h *CardSaleIntentHandler) executeStripeSale(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload) intents.Outcome {
	if h.Collector.deps.config == nil {
		return intents.Parked("Stripe sale writes unavailable")
	}
	if posture := (controls.View{DB: h.database()}).Posture(ctx, in.MerchantID); posture.ReadOnly() {
		return intents.Parked("Stripe sale writes unavailable: " + posture.Reason)
	}
	if _, _, err := h.stripeEngine(in); err != nil {
		return intents.Parked(err.Error())
	}
	if desc, ok := custodians.DescriptorOf(p.Instrument.Custodian); ok && desc.CaptureMode == custodians.CaptureTokenIntent {
		if p.Instrument.CustodianID == uuid.Nil {
			return intents.Parked("accepted custody is missing")
		}
		cfg, creds, capture, err := h.Collector.tokenCapture(db.WithCustodianID(ctx, p.Instrument.CustodianID), *in.PspID)
		if err != nil {
			return intents.Parked("custodian custody cannot be armed: " + err.Error())
		}
		if cfg.Custody.Custodian != p.Instrument.Custodian {
			return intents.Parked("accepted custody kind changed")
		}
		if p.Token == "" {
			if _, err := capture.InspectStoredToken(ctx, creds, p.Instrument.RailMethodRef); err != nil {
				if errors.Is(err, custodians.ErrTokenOwnershipMismatch) {
					return h.complete(ctx, in, nil, intents.TerminalWithEvidence("platform saved card belongs to another merchant", map[string]any{"not_executed": true}))
				}
				return intents.Parked("platform saved card cannot be verified")
			}
		} else {
			if _, err := capture.InspectTokenIntent(ctx, creds, p.Token); err != nil {
				if errors.Is(err, custodians.ErrTokenOwnershipMismatch) {
					return h.complete(ctx, in, nil, intents.TerminalWithEvidence("platform collection belongs to another merchant", map[string]any{"not_executed": true}))
				}
				return intents.Parked("platform collection cannot be verified")
			}
		}
	}
	ctx, releaseProbe, allowed := beginBreakerDispatch(ctx, h.Collector.Breaker(), h.database(), in, p.RecoveryProbe)
	if !allowed {
		return h.skipUnavailableSalePSP(ctx, in, p)
	}
	defer releaseProbe()
	if outcome, fenced := h.fenceSale(ctx, in, p); !fenced {
		return outcome
	}
	if p.ZeroVerify() {
		return h.submitStripeZeroVerify(ctx, in, p)
	}
	return h.submitStripeSale(ctx, in)
}

func (h *CardSaleIntentHandler) Verify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if h.database() == nil {
		return intents.Ambiguous("sale recovery service is unavailable")
	}
	current, err := intents.NewStore(h.database()).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	receipt, found, err := intents.LoadCollectedReceipt(current)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if found {
		if receipt.FromAnswer() && intents.EvidenceString(current, "answer_checked") == "" {
			return h.verifySaleAnswer(ctx, current, receipt)
		}
		return h.complete(ctx, current, &receipt, intents.Succeeded(nil))
	}
	var evidence map[string]any
	if len(current.ResultEvidence) > 0 && json.Unmarshal(current.ResultEvidence, &evidence) != nil {
		return intents.Ambiguous("invalid sale progress")
	}
	if evidence["declined"] == true || evidence["not_executed"] == true || evidence["request_refused"] == true || evidence["released_unconfirmed"] == true {
		return h.complete(ctx, current, nil, intents.TerminalWithEvidence("sale refused", evidence))
	}
	p, err := payments.DecodeNMISalePayload(current)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if evidence["sale_submitted"] != true {
		if p.DirectCard {
			// The raw card exists only in the originating request; never retry without it.
			return h.complete(ctx, current, nil, intents.TerminalWithEvidence("the request that carried the card ended before it was sent; enter the card again", map[string]any{"not_executed": true, "reenter_card": true}))
		}
		// A crashed claim is not a submitted payment. Re-enter the executor
		// through its write gates; verification itself never sends money.
		return intents.Retryable("accepted sale has not been submitted")
	}
	if current.Rail == string(models.RailStripe) {
		return h.verifyStripeSale(ctx, current)
	}
	if _, _, err := h.cardCheckout(current); err != nil {
		return intents.Ambiguous("accepted NMI account cannot be read")
	}
	if p.ZeroVerify() {
		return h.collectNMIZeroVerify(ctx, current, p)
	}
	return h.collect(ctx, current, intents.EvidenceString(current, "transaction_id"))
}

// verifySaleAnswer checks a retained approval without replacing its receipt.
func (h *CardSaleIntentHandler) verifySaleAnswer(ctx context.Context, in gen.BillingAction, receipt intents.CollectedReceipt) intents.Outcome {
	if p, err := payments.DecodeNMISalePayload(in); err == nil && p.ZeroVerify() {
		return h.verifyNMIZeroAnswer(ctx, in, p, receipt)
	}
	read, found, err := intents.ReadNMICollectionReceipt(ctx, in, h.Collector.deps.railsRegistry, receipt.TransactionID())
	outcome := intents.Succeeded(nil)
	switch {
	case err != nil && !errors.Is(err, rails.ErrReceiptMismatch):
	case err == nil && found && read.TransactionID() == receipt.TransactionID():
		if err := h.confirmSaleAnswer(ctx, in); err != nil {
			return intents.Ambiguous("cannot confirm sale read-back: " + err.Error())
		}
	default:
		if history, historyErr := intents.LoadSubmissionHistory(in); historyErr == nil && history.Settled(h.Collector.now()) {
			check := "disagrees"
			if err == nil && !found {
				check = "missing"
			}
			outcome.Evidence = map[string]any{"answer_checked": check}
		}
	}
	return h.complete(ctx, in, &receipt, outcome)
}

func (h *CardSaleIntentHandler) confirmSaleAnswer(ctx context.Context, in gen.BillingAction) error {
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	progress := map[string]any{"answer_checked": "confirmed"}
	if record := intents.OperatorResolutionRecord(ctx); record != nil {
		progress["operator_resolution"] = record
	}
	return intents.NewStore(h.database()).RecordProgress(ctx, in.ID, progress)
}

func raiseSaleUnconfirmed(ctx context.Context, q *gen.Queries, in gen.BillingAction, p payments.NMISalePayload, transaction, check string) error {
	reason := "NMI's records disagree with the approved sale"
	if check == "missing" {
		reason = "NMI's records show no such sale"
	}
	reference := payments.NMISaleOrderReference(in.ID, p.E2ERunID)
	kind, id := salePayable(p)
	evidence := map[string]any{"operation_id": in.ID.String(), "customer_id": p.UserID, "order_reference": reference, "transaction_id": transaction, "reason": reason, kind + "_id": id}
	raw, _ := json.Marshal(evidence)
	action := fmt.Sprintf("OpenRails booked the sale from NMI's approval, but %s. Nothing is resent. Check order reference %s and transaction %s at NMI. If the sale was charged incorrectly, refund or void it in NMI's dashboard.", reason, reference, transaction)
	_, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: in.MerchantID, Type: incidents.OperationUnsettled,
		Subject: SaleUnconfirmed, Action: action, Evidence: raw}, incidents.Item{Key: in.ID.String(), Body: raw})
	return err
}

// collect reads a sale without an approval that qualifies on its own.
func (h *CardSaleIntentHandler) collect(ctx context.Context, in gen.BillingAction, reference string) intents.Outcome {
	return h.collectWithNTID(ctx, in, reference, intents.EvidenceString(in, "network_transaction_id"))
}

func (h *CardSaleIntentHandler) collectWithNTID(ctx context.Context, in gen.BillingAction, reference, ntid string) intents.Outcome {
	receipt, found, err := intents.ReadNMICollectionReceipt(ctx, in, h.Collector.deps.railsRegistry, reference)
	if err != nil || !found {
		return h.absentSale(ctx, in, err)
	}
	if ntid == "" {
		ntid = intents.EvidenceString(in, "network_transaction_id")
	}
	receipt = receipt.WithNetworkTransactionID(ntid)
	receipt, err = intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt)
	if err != nil {
		return intents.Ambiguous("cannot retain sale receipt: " + err.Error())
	}
	return h.complete(ctx, in, &receipt, intents.Succeeded(nil))
}

// SaleUnresolved is the operation.unsettled subject of submitted sales whose
// outcome NMI's reads cannot settle. The invoice stays processing, and its
// customer cannot pay it again, until the sale is resolved.
const SaleUnresolved = incidents.OperationSale

// SaleUnconfirmed is the operation.unsettled subject of booked approvals
// that NMI's records cannot confirm.
const SaleUnconfirmed = "sale_unconfirmed"

// SaleReleased is the operation.unsettled subject of releases without proof
// of nonexecution.
const SaleReleased = incidents.OperationReleasedUnconfirmed

// SaleCardNotSaved is the card.missing subject of paid access awaiting card
// storage.
const SaleCardNotSaved = "card_not_saved"

// SaleVaultMissing is the card.missing subject of saved cards NMI answers
// missing under the PSP's key.
const SaleVaultMissing = "sale_vault"

// absentSale settles a submitted sale without a qualified receipt. After the
// observation delay, NMI's definitive decline ends it. An empty order search
// never releases automatically: the sale stays unresolved until NMI shows it
// or an operator attests release with --not-executed.
func (h *CardSaleIntentHandler) absentSale(ctx context.Context, in gen.BillingAction, receiptErr error) intents.Outcome {
	// The row as stored: a sale just sent holds the submission time its
	// caller's copy predates.
	in, err := intents.NewStore(h.database()).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("cannot load submitted sale: " + err.Error())
	}
	if history, err := intents.LoadSubmissionHistory(in); err == nil && !history.Settled(h.Collector.now()) {
		if receiptErr != nil {
			return intents.Ambiguous("sale receipt read failed: " + receiptErr.Error())
		}
		return intents.Ambiguous("sale receipt is not yet visible")
	}
	p, err := payments.DecodeNMISalePayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	checkoutRail, target, err := h.cardCheckout(in)
	if err != nil {
		return h.unresolvedSale(ctx, in, p, "NMI's transaction search failed: "+err.Error())
	}
	order, err := checkoutRail.ReadOrderAttempts(ctx, target, payments.NMISaleOrderReference(in.ID, p.E2ERunID), "", 0, "", "", "", false)
	switch {
	case err != nil:
		return h.unresolvedSale(ctx, in, p, "NMI's transaction search failed: "+err.Error())
	case order.Declined:
		evidence := nmiSaleDeclineEvidence(order)
		if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); err != nil {
			return intents.Ambiguous("cannot retain sale decline: " + err.Error())
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("NMI declined this sale; nothing was charged", evidence))
	case order.Transactions == 0:
		return h.unresolvedSale(ctx, in, p, "NMI shows no transaction under the sale's order, which does not prove nothing was charged")
	case receiptErr != nil:
		return h.unresolvedSale(ctx, in, p, fmt.Sprintf("NMI holds %d transaction(s) under the sale's order but its receipt does not qualify: %v", order.Transactions, receiptErr))
	default:
		return h.unresolvedSale(ctx, in, p, fmt.Sprintf("NMI holds %d transaction(s) under the sale's order but none is an approved sale of the accepted terms", order.Transactions))
	}
}

func (h *CardSaleIntentHandler) releaseUnconfirmed(ctx context.Context, in gen.BillingAction, reason string) (intents.Outcome, error) {
	if in.CheckoutSessionID != nil {
		row, err := h.database().Gen(ctx).GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: in.MerchantID, ID: *in.CheckoutSessionID})
		if err != nil {
			return intents.Outcome{}, err
		}
		if row.CreditedAmount > 0 {
			return intents.Outcome{}, intents.RejectResolution("this checkout holds credit; confirm the sale or its refusal before releasing it")
		}
	}
	if _, paid, err := intents.LoadCollectedReceipt(in); err != nil {
		return intents.Ambiguous(err.Error()), nil
	} else if paid {
		return intents.Ambiguous("paid sale cannot be released"), nil
	}
	evidence := map[string]any{"released_unconfirmed": true, "release_reason": reason, "submitted_at": intents.EvidenceString(in, "submitted_at")}
	if record := intents.OperatorResolutionRecord(ctx); record != nil {
		evidence["operator_resolution"] = record
	}
	if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); err != nil {
		return intents.Ambiguous("cannot retain unconfirmed sale release: " + err.Error()), nil
	}
	return h.complete(ctx, in, nil, intents.TerminalWithEvidence(reason, evidence)), nil
}

// unresolvedSale keeps the sale unknown as a standing operator finding,
// closed when the sale completes.
func (h *CardSaleIntentHandler) unresolvedSale(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload, reason string) intents.Outcome {
	reference := payments.NMISaleOrderReference(in.ID, p.E2ERunID)
	kind, id := salePayable(p)
	evidence := map[string]any{"operation_id": in.ID.String(), "customer_id": p.UserID, "order_reference": reference, "reason": reason, kind + "_id": id}
	subject := "the card sale for " + kind + " " + id
	raw, _ := json.Marshal(evidence)
	action := fmt.Sprintf("NMI cannot confirm %s (customer %s): %s. Nothing is resent, and while this stands the customer cannot pay %s %s again; their other purchases are not held. Look up order reference %s at NMI. If it was charged, confirm it on its record with the NMI transaction id (confirm_sale), or run `openrails intents resolve --intent %s --receipt <transaction id>`. If it was not, release it on its record with a reason (release_sale), or run it with `--not-executed`, an actor and a reason; NMI's definitive decline or an empty order search is accepted as release without proof.", subject, p.UserID, reason, kind, id, reference, in.ID)
	wctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	if _, err := incidents.Raise(wctx, h.database().Gen(wctx), incidents.Incident{Merchant: in.MerchantID, Type: incidents.OperationUnsettled,
		Subject: SaleUnresolved, Action: action, Evidence: raw}, incidents.Item{Key: in.ID.String(), Body: raw}); err != nil {
		h.Log.ErrorContext(ctx, "nmi sale: could not record the unresolved-sale finding", logx.Err(err), "operation_id", in.ID)
	}
	return intents.Ambiguous(reason)
}

func (h *CardSaleIntentHandler) Resolve(ctx context.Context, in gen.BillingAction, resolution intents.Resolution) (intents.Outcome, error) {
	if h.database() == nil {
		return intents.Outcome{}, intents.RejectResolution("sale recovery service is unavailable")
	}
	if resolution.Step != "" {
		return intents.Outcome{}, intents.RejectResolution("sale has no steps")
	}
	p, err := payments.DecodeNMISalePayload(in)
	if err != nil {
		return intents.Outcome{}, err
	}
	if in.Rail == string(models.RailStripe) {
		if resolution.NotExecuted {
			return h.resolveStripeSaleNotExecuted(ctx, in)
		}
		return h.resolveStripeSale(ctx, in, resolution.ProviderReference)
	}
	checkoutRail, target, err := h.cardCheckout(in)
	if err != nil {
		return intents.Outcome{}, err
	}
	if resolution.NotExecuted {
		if _, paid, err := intents.LoadCollectedReceipt(in); err != nil {
			return intents.Outcome{}, intents.RejectResolution("cannot read retained sale receipt: %v", err)
		} else if paid {
			return intents.Outcome{}, intents.RejectResolution("paid sale cannot be released")
		}
		order, err := checkoutRail.ReadOrderAttempts(ctx, target, payments.NMISaleOrderReference(in.ID, p.E2ERunID), "", 0, "", "", "", false)
		if err != nil {
			if retry.IsTransient(err) {
				return intents.Outcome{}, fmt.Errorf("%w: %v", errNMIUnavailable, err)
			}
			return intents.Outcome{}, intents.RejectResolution("NMI transaction search is unavailable: %v", err)
		}
		if order.Transactions == 0 {
			return h.releaseUnconfirmed(ctx, in, "operator attested release and NMI's order search shows zero transactions")
		}
		if !order.Declined {
			return intents.Outcome{}, intents.RejectResolution("NMI shows %d transaction(s) under the order; resolve with the sale's receipt", order.Transactions)
		}
		evidence := nmiSaleDeclineEvidence(order)
		if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); err != nil {
			return intents.Outcome{}, err
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("NMI declined this sale; nothing was charged", evidence)), nil
	}
	receipt, found, err := intents.ReadNMICollectionReceipt(ctx, in, h.Collector.deps.railsRegistry, resolution.ProviderReference)
	if err != nil && !found && retry.IsTransient(err) {
		return intents.Outcome{}, fmt.Errorf("%w: %v", errNMIUnavailable, err)
	}
	if err != nil || !found {
		return intents.Outcome{}, intents.RejectResolution("exact sale receipt is unavailable or contradicts accepted terms")
	}
	if retained, _, err := intents.LoadCollectedReceipt(in); err != nil {
		return intents.Outcome{}, err
	} else if retained.FromAnswer() {
		if retained.TransactionID() != receipt.TransactionID() {
			return intents.Outcome{}, intents.RejectResolution("exact sale receipt names a different transaction than NMI's approval")
		}
		if err := h.confirmSaleAnswer(ctx, in); err != nil {
			return intents.Outcome{}, err
		}
		return h.complete(ctx, in, &retained, intents.Succeeded(nil)), nil
	}
	receipt, err = intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt)
	if err != nil {
		return intents.Outcome{}, err
	}
	return h.complete(ctx, in, &receipt, intents.Succeeded(nil)), nil
}

func (h *CardSaleIntentHandler) complete(ctx context.Context, in gen.BillingAction, receipt *intents.CollectedReceipt, outcome intents.Outcome) intents.Outcome {
	p, err := payments.DecodeNMISalePayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeComplete, Kind: in.IntentType, Operation: in.ID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	ctx = db.WithPSPID(ctx, *in.PspID)
	if outcome.Class == intents.OutcomeTerminal && len(p.FailoverRoutes) != 0 {
		route := p.FailoverRoutes[0]
		target, err := h.Collector.resolveRailTargetForPSP(ctx, route.Rail, route.PSPID)
		if err != nil || h.Collector.requireArmed(ctx, target) != nil {
			p.FailoverRoutes = nil
		}
	}
	var saved *models.PaymentMethod
	var storageErr error
	if outcome.Class == intents.OutcomeSucceeded && !intents.EvidenceBool(in, "answer_booked") {
		if saved, err = h.newCardMethod(ctx, in, p, receipt); err != nil {
			storageErr = err
		}
		if p.ZeroVerify() && p.NewCard && storageErr != nil {
			return intents.Ambiguous("zero-amount verification card storage pending: " + storageErr.Error())
		}
	}
	answerPending := false
	err = h.database().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.database().NewWithPgxTx(tx)
		customer, _ := uuid.Parse(p.UserID)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: customer}); err != nil {
			return err
		}
		current, err := d.Gen(ctx).LockActionForSaleCompletion(ctx, gen.LockActionForSaleCompletionParams{MerchantID: in.MerchantID, ID: in.ID})
		if err != nil {
			return err
		}
		if current.PspID == nil || *current.PspID != *in.PspID || current.IdempotencyKey != in.IdempotencyKey || !bytes.Equal(current.Payload, in.Payload) {
			return errors.New("sale completion contradicts accepted operation")
		}
		retained, paid, err := intents.LoadCollectedReceipt(current)
		if err != nil {
			return err
		}
		success := outcome.Class == intents.OutcomeSucceeded
		if success {
			if !paid || receipt == nil || receipt.Validate(current) != nil || retained.TransactionID() != receipt.TransactionID() {
				return errors.New("sale completion has no matching retained receipt")
			}
		} else if paid {
			return errors.New("paid sale cannot be refused")
		}
		status := intents.StatusFailedTerminal
		if success {
			status = intents.StatusSucceeded
		}
		var evidence map[string]any
		if len(current.ResultEvidence) > 0 {
			if err := json.Unmarshal(current.ResultEvidence, &evidence); err != nil {
				return err
			}
		}
		if evidence == nil {
			evidence = map[string]any{}
		}
		if paid && (evidence["declined"] == true || evidence["not_executed"] == true || evidence["request_refused"] == true || evidence["released_unconfirmed"] == true) {
			return errors.New("qualified sale payment contradicts refusal metadata")
		}
		if !success && outcome.Evidence["not_executed"] == true && evidence["sale_submitted"] == true {
			return errors.New("submitted sale cannot become pre-send nonexecution")
		}
		if current.Status == intents.StatusSucceeded || current.Status == intents.StatusFailedTerminal {
			if current.Status != status {
				return errors.New("sale terminal replay conflicts")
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
		now := h.Collector.now()
		answerBooked := evidence["answer_booked"] == true
		if !answerBooked {
			// A person's confirm_sale or release_sale clears its record as theirs.
			if err := incidents.Applied(ctx, d.Gen(ctx), in.MerchantID); err != nil {
				return err
			}
			if _, err := incidents.ClearSubject(ctx, d.Gen(ctx), in.MerchantID, incidents.OperationUnsettled, SaleUnresolved, in.ID.String()); err != nil {
				return err
			}
			if success && !p.NewCard {
				if _, err := incidents.ClearSubject(ctx, d.Gen(ctx), in.MerchantID, incidents.CardMissing, SaleVaultMissing, p.PaymentMethodID.String()); err != nil {
					return err
				}
			}
			if success {
				if err := h.completeCardSale(ctx, d, in, p, customer, receipt, evidence, now, saved); err != nil {
					return err
				}
			} else {
				for key, value := range outcome.Evidence {
					evidence[key] = value
				}
			}
		}
		if record := intents.OperatorResolutionRecord(ctx); record != nil {
			evidence["operator_resolution"] = record
		}
		if check := evidenceText(outcome.Evidence, "answer_checked"); check != "" {
			if err := raiseSaleUnconfirmed(ctx, d.Gen(ctx), in, p, retained.TransactionID(), check); err != nil {
				return err
			}
			evidence["answer_checked"] = check
			if storageErr != nil {
				if err := intents.NewStore(d).RecordProgress(ctx, in.ID, outcome.Evidence); err != nil {
					return err
				}
			}
		}
		kind, id := salePayable(p)
		if outcome.Evidence["released_unconfirmed"] == true {
			action := fmt.Sprintf("Sale for customer %s, %s %s was released without proof of nonexecution. Check order %s at NMI. If the sale appears at NMI later, refund it in the NMI dashboard. OpenRails books neither that sale nor its refund. A terminal intent cannot accept --receipt; release does not schedule further verification.", p.UserID, kind, id, payments.NMISaleOrderReference(in.ID, p.E2ERunID))
			facts := map[string]any{"operation_id": in.ID.String(), "customer_id": p.UserID, kind + "_id": id, "order_reference": payments.NMISaleOrderReference(in.ID, p.E2ERunID), "submitted_at": evidence["submitted_at"], "reason": evidence["release_reason"]}
			if in.Rail == string(models.RailStripe) {
				action = fmt.Sprintf("Stripe sale for customer %s, %s %s (operation %s) was released after Stripe's idempotency window elapsed with no PaymentIntent found. If a PaymentIntent for this operation appears at Stripe later, refund it in the Stripe dashboard. OpenRails books neither that sale nor its refund.", p.UserID, kind, id, in.ID)
				facts = map[string]any{"operation_id": in.ID.String(), "customer_id": p.UserID, kind + "_id": id, "submitted_at": evidence["submitted_at"], "reason": evidence["release_reason"]}
			}
			raw, err := json.Marshal(facts)
			if err != nil {
				return err
			}
			if _, err := incidents.Raise(ctx, d.Gen(ctx), incidents.Incident{Merchant: in.MerchantID, Type: incidents.OperationUnsettled, Subject: SaleReleased, Action: action, Evidence: raw},
				incidents.Item{Key: in.ID.String(), Body: raw}); err != nil {
				return err
			}
		}
		if storageErr != nil {
			payment, err := d.Gen(ctx).GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: in.MerchantID, ID: p.PaymentID})
			if err != nil {
				return err
			}
			facts := map[string]any{"customer_id": p.UserID, kind + "_id": id, "reason": storageErr.Error()}
			action := fmt.Sprintf("Card was not saved for customer %s, %s %s. Paid access is available and card storage will retry. Ask the customer to save a card if storage cannot recover.", p.UserID, kind, id)
			if payment.SubscriptionID != nil {
				facts["subscription_id"] = billing.SubscriptionID(*payment.SubscriptionID).String()
				action += fmt.Sprintf(" Fix the payment method for subscription %s.", billing.SubscriptionID(*payment.SubscriptionID))
			}
			raw, err := json.Marshal(facts)
			if err != nil {
				return err
			}
			if _, err := incidents.Raise(ctx, d.Gen(ctx), incidents.Incident{Merchant: in.MerchantID, Type: incidents.CardMissing, Subject: SaleCardNotSaved, Action: action, Evidence: raw},
				incidents.Item{Key: in.ID.String(), Body: raw}); err != nil {
				return err
			}
			// The receipt already prevents another charge. Keep this intent open
			// for card conversion while committing the invoice's paid access.
			return nil
		}
		if !answerBooked {
			if _, err := incidents.ClearSubject(ctx, d.Gen(ctx), in.MerchantID, incidents.CardMissing, SaleCardNotSaved, in.ID.String()); err != nil {
				return err
			}
		}
		if retained.FromAnswer() {
			evidence["answer_booked"] = true
			if _, checked := evidence["answer_checked"]; !checked {
				answerPending = true
				if answerBooked {
					return nil
				}
				progress, err := json.Marshal(map[string]any{
					"answer_booked": true, "transaction_id": evidence["transaction_id"], "payment_id": evidence["payment_id"],
				})
				if err != nil {
					return err
				}
				n, err := d.Gen(ctx).RecordActionProgress(ctx, gen.RecordActionProgressParams{
					MerchantID: in.MerchantID, ID: in.ID, Status: current.Status, ClaimToken: claimToken, Progress: progress,
				})
				if err != nil {
					return err
				}
				if n != 1 {
					return intents.ErrClaimLost
				}
				return nil
			}
		}
		raw, err := json.Marshal(evidence)
		if err != nil {
			return err
		}
		reason := outcome.Reason
		n, err := d.Gen(ctx).CompleteSaleOutcome(ctx, gen.CompleteSaleOutcomeParams{MerchantID: in.MerchantID, ID: in.ID, ClaimToken: claimToken, Status: status, Evidence: raw, Reason: &reason, Now: now})
		if err != nil {
			return err
		}
		if n != 1 {
			return intents.ErrClaimLost
		}
		if !success {
			current.Status, current.ResultEvidence = status, raw
			if err := h.completeSaleRefusal(ctx, d, current, p, customer, evidence, now); err != nil {
				return err
			}
		}
		outcome.Evidence = saleResultEvidence(evidence)
		return nil
	})
	if errors.Is(err, errNoPSPFailover) {
		return intents.Parked(probeUnavailable)
	}
	if err != nil {
		return intents.Ambiguous("sale receipt retained; local completion pending: " + err.Error())
	}
	if storageErr != nil {
		return intents.Ambiguous("invoice paid; card storage pending: " + storageErr.Error())
	}
	if saved != nil {
		if _, ok := custodians.As[custodians.NetworkTokenProvider](custodiansRegistryOrDefault(h.Collector.custodiansRegistry()), saved.Custodian); ok {
			h.provisionNetworkToken(ctx, in, p, saved)
		}
	}
	if answerPending {
		recordBreakerSuccess(ctx, h.Collector.Breaker(), in.MerchantID, uuidOf(in.PspID), breakerProbe(ctx))
		return intents.Ambiguous("sale booked from NMI's approval; its read-back is pending")
	}
	h.recordSaleBreakerOutcome(ctx, in, outcome)
	return outcome
}

func (h *CardSaleIntentHandler) recordSaleBreakerOutcome(ctx context.Context, in gen.BillingAction, outcome intents.Outcome) {
	pspID := uuidOf(in.PspID)
	tok := breakerProbe(ctx)
	switch outcome.Class {
	case intents.OutcomeSucceeded:
		recordBreakerSuccess(ctx, h.Collector.Breaker(), in.MerchantID, pspID, tok)
	case intents.OutcomeTerminal:
		ev := outcome.Evidence
		if ev["declined"] == true || ev["gateway_refused"] == true {
			verdict := saleDeclineVerdict(in.Rail, ev)
			recordBreakerVerdict(ctx, h.Collector.Breaker(), h.database(), in.MerchantID, pspID, tok, verdict)
		} else if ev["request_refused"] == true && ev["duplicate_refused"] != true {
			recordBreakerFailure(ctx, h.Collector.Breaker(), h.database(), in.MerchantID, pspID, tok, false)
		}
	}
}

func attachCardRefusalAdvice(evidence map[string]any, refusal *rails.CardRefusal) {
	if refusal == nil {
		return
	}
	if refusal.ResponseText != "" {
		evidence["response_text"] = refusal.ResponseText
	}
	if refusal.AdviceCode != "" {
		evidence["advice_code"] = refusal.AdviceCode
	}
	if refusal.NetworkAdviceCode != "" {
		evidence["network_advice_code"] = refusal.NetworkAdviceCode
	}
	if refusal.NetworkDeclineCode != "" {
		evidence["network_decline_code"] = refusal.NetworkDeclineCode
	}
}

// newCardVault is a new NMI card's vault details.
func newCardVault(b *payments.NewCardBilling) *rails.CardVaultBilling {
	out := &rails.CardVaultBilling{}
	if b != nil {
		out.FirstName, out.LastName, out.Address1, out.Address2, out.City = b.FirstName, b.LastName, b.Address1, b.Address2, b.City
		out.State, out.Zip, out.Country, out.Phone, out.Email = b.State, b.Zip, b.Country, b.Phone, b.Email
	}
	return out
}

// nmiSaleDeclineEvidence is a sale's refusal as NMI's order search shows it.
func nmiSaleDeclineEvidence(order rails.OrderAttempts) map[string]any {
	if order.DeclineIsSaleRefusal {
		return map[string]any{"request_refused": true, "gateway_refused": true, "not_dispatched": true, "response_code": order.DeclineCode, "localization_id": decline.NMILocalizationID(order.DeclineCode)}
	}
	return map[string]any{"declined": true, "response_code": order.DeclineCode, "localization_id": decline.NMILocalizationID(order.DeclineCode), "decline_transaction_id": order.DeclineTransactionID, "card_brand": order.DeclineCardBrand, "card_last4": order.DeclineCardLast4}
}

// The persisted row retains custody. Runner diagnostics/pruning receive only
// the result projection, never a caller-writable copy of reserved receipt keys.
func saleResultEvidence(evidence map[string]any) map[string]any {
	out := make(map[string]any, len(evidence))
	for key, value := range evidence {
		if key != "qualified_receipt" && key != "qualified_initial_refusal" && key != "account_requalifications" && key != "resend_armed" && key != intents.SubmittedDBAtKey {
			out[key] = value
		}
	}
	return out
}

// recordSaleAttempt records the sale's answer in its completion transaction:
// its target is the invoice it pays; method is the card charged, nil for a
// new card that was not saved.
func recordSaleAttempt(ctx context.Context, d *db.DB, in gen.BillingAction, p payments.NMISalePayload, customer uuid.UUID, method *uuid.UUID, a payments.Attempt, at time.Time) error {
	a.MerchantID, a.CustomerID, a.PSPID, a.Rail = in.MerchantID, customer, *in.PspID, in.Rail
	a.Kind, a.At, a.Target, a.Step = payments.AttemptKindInitial, at, p.InvoiceID.String(), "charge"
	if p.ZeroVerify() {
		a.Kind, a.Step = payments.AttemptKindVerify, "verify"
	}
	if p.CheckoutSessionID != uuid.Nil {
		a.Target, a.CheckoutSessionID = p.CheckoutSessionID.String(), &p.CheckoutSessionID
	} else {
		a.InvoiceID = &p.InvoiceID
	}
	a.NewCard, a.ClientNetwork = p.NewCard, p.ClientNetwork
	a.Amount, a.Currency, a.PaymentMethodID, a.ActionID = p.Amount, p.Currency, method, &in.ID
	a.TokenType = saleTokenType(in.Rail, p)
	a.Sent = p.Instrument.Mandate
	a.FailoverGroupID = in.FailoverGroupID
	a.AttemptIndex = int(in.FailoverHop)
	return payments.RecordAttempt(ctx, d.Gen(ctx), a)
}

func salePayable(p payments.NMISalePayload) (string, string) {
	if p.CheckoutSessionID != uuid.Nil {
		return "checkout_session", billing.CheckoutSessionID(p.CheckoutSessionID).String()
	}
	return "invoice", billing.InvoiceID(p.InvoiceID).String()
}

// saleTokenType is the credential form a sale presents: the PSP's own stored
// card, or a custodian-held card through its proxy.
func saleTokenType(rail string, p payments.NMISalePayload) string {
	if p.Instrument.Proxied() {
		return payments.DefaultTokenType(rail, p.Instrument.Custodian)
	}
	return charge.TokenTypePSPToken
}

func uuidOf(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}
