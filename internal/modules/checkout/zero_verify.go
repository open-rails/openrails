package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/rails"
)

// executeNMIZeroVerify runs a $0 recurring card verification on NMI (or a
// neutral custodian fronting NMI) to store the card and establish a recurring
// mandate without moving money.
func (h *CardSaleIntentHandler) executeNMIZeroVerify(
	ctx context.Context,
	in gen.BillingAction,
	p payments.NMISalePayload,
	checkoutRail rails.CardCheckoutAdapter,
	target rails.PSPTarget,
	sessionProxy *proxyChargeBridge,
	tokenProxy *proxyChargeBridge,
	directCard *cardguard.Card,
) intents.Outcome {
	orderRef := payments.NMISaleOrderReference(in.ID, p.E2ERunID)
	if sessionProxy != nil {
		providerCtx, cancel := breakerProviderContext(ctx)
		ref, callErr := sessionProxy.Verify(providerCtx, orderRef, true)
		cancel()
		if callErr != nil {
			return h.handleNMIZeroVerifyError(ctx, in, p, checkoutRail, target, "", callErr)
		}
		if ref == "" {
			return intents.Ambiguous("zero-amount verification response has no transaction candidate")
		}
		return h.completeNMIZeroVerify(ctx, in, p, rails.SaleEvidence{
			TransactionID:  ref,
			OrderReference: orderRef,
			Amount:         0,
			Currency:       p.Currency,
			Approved:       true,
		})
	}
	if tokenProxy != nil {
		source := custodians.ProxyChargeSource{TokenIntentID: p.Token}
		if p.Token == "" {
			source.MethodRef = p.Instrument.RailMethodRef
		}
		providerCtx, cancel := breakerProviderContext(ctx)
		ref, callErr := tokenProxy.WithSource(source).Verify(providerCtx, orderRef, true)
		cancel()
		if callErr != nil {
			return h.handleNMIZeroVerifyError(ctx, in, p, checkoutRail, target, "", callErr)
		}
		if ref == "" {
			return intents.Ambiguous("zero-amount verification response has no transaction candidate")
		}
		return h.completeNMIZeroVerify(ctx, in, p, rails.SaleEvidence{
			TransactionID:  ref,
			OrderReference: orderRef,
			Amount:         0,
			Currency:       p.Currency,
			Approved:       true,
		})
	}

	vaultAdapter, ok := rails.As[rails.CardVaultAdapter](h.Collector.deps.railsRegistry, models.Rail(in.Rail))
	if !ok {
		return intents.Parked("accepted NMI account vault adapter unavailable")
	}

	vaultID := p.Instrument.RailCustomerRef
	billingID := p.Instrument.RailMethodRef
	if p.NewCard {
		var vaulted rails.VaultedCardResult
		var err error
		if p.DirectCard {
			wantVault, wantBilling := intents.CardVaultID(in.ID), intents.CardBillingID(in.ID)
			providerCtx, cancel := breakerProviderContext(ctx)
			vaulted, err = vaultAdapter.CreateVaultedCardFromCard(providerCtx, target, wantVault, wantBilling, *newCardVault(p.Billing), directCard)
			cancel()
			if err == nil && vaulted.CustomerRef != wantVault {
				if derr := intents.DiscardVault(ctx, h.database(), in.MerchantID, uuidOf(in.PspID), vaulted.CustomerRef, h.Collector.now()); derr != nil {
					h.Log.WarnContext(ctx, "queue unexpected direct-card vault removal", logx.Err(derr), "vault_id", vaulted.CustomerRef)
				}
				evidence := map[string]any{"request_refused": true}
				if perr := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); perr != nil {
					return intents.Ambiguous("cannot retain vault refusal: " + perr.Error())
				}
				return h.complete(ctx, in, nil, intents.TerminalWithEvidence("gateway did not keep requested customer vault id", evidence))
			}
		} else {
			vaultBilling := *newCardVault(p.Billing)
			vaultBilling.PaymentToken = p.Token
			providerCtx, cancel := breakerProviderContext(ctx)
			vaulted, err = vaultAdapter.CreateVaultedCard(providerCtx, target, vaultBilling)
			cancel()
		}
		if err != nil {
			return h.handleNMIZeroVerifyError(ctx, in, p, checkoutRail, target, "", err)
		}
		vaultID, billingID = vaulted.CustomerRef, vaulted.MethodRef
		if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, map[string]any{"vault_id": vaultID}); err != nil {
			return intents.Ambiguous("cannot retain zero-amount verification vault id: " + err.Error())
		}
	}

	providerCtx, cancel := breakerProviderContext(ctx)
	ref, callErr := vaultAdapter.VerifyStoredCredential(providerCtx, target, vaultID, billingID, orderRef, true)
	cancel()
	if callErr != nil {
		return h.handleNMIZeroVerifyError(ctx, in, p, checkoutRail, target, vaultID, callErr)
	}
	if ref == "" {
		return intents.Ambiguous("zero-amount verification response has no transaction candidate")
	}
	facts := rails.SaleEvidence{
		TransactionID:   ref,
		OrderReference:  orderRef,
		CustomerVaultID: vaultID,
		Amount:          0,
		Currency:        p.Currency,
		Approved:        true,
		FromAnswer:      true,
	}
	if p.Card != nil {
		facts.CardBrand, facts.CardLast4 = p.Card.Brand, p.Card.Last4
	}
	return h.completeNMIZeroVerify(ctx, in, p, facts)
}

func (h *CardSaleIntentHandler) completeNMIZeroVerify(ctx context.Context, in gen.BillingAction, _ payments.NMISalePayload, facts rails.SaleEvidence) intents.Outcome {
	receipt, err := intents.QualifyNMICollectionReceipt(in, facts)
	if err != nil {
		return intents.Ambiguous("zero-amount verification receipt did not qualify: " + err.Error())
	}
	receipt, err = intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt)
	if err != nil {
		return intents.Ambiguous("cannot retain zero-amount verification receipt: " + err.Error())
	}
	return h.complete(ctx, in, &receipt, intents.Succeeded(nil))
}

func (h *CardSaleIntentHandler) handleNMIZeroVerifyError(
	ctx context.Context,
	in gen.BillingAction,
	p payments.NMISalePayload,
	checkoutRail rails.CardCheckoutAdapter,
	target rails.PSPTarget,
	createdVaultID string,
	callErr error,
) intents.Outcome {
	if !p.NewCard && errors.Is(callErr, rails.ErrCredentialsRejected) && !rails.RequiresVerification(callErr) {
		return h.saleCredentialsRefused(ctx, in, p)
	}
	duplicate := errors.Is(callErr, rails.ErrDuplicateTransaction)
	if !duplicate && !errors.Is(callErr, rails.ErrSaleRefused) && !errors.Is(callErr, charge.ErrNotDispatched) && rails.RequiresVerification(callErr) {
		if breakerProbe(ctx) != 0 {
			recordBreakerFailure(ctx, h.Collector.Breaker(), h.database(), in.MerchantID, uuidOf(in.PspID), breakerProbe(ctx), psphealth.IsImmediateOpenError(callErr))
		}
		return intents.Ambiguous("zero-amount verification outcome requires provider verification")
	}
	var refusal *rails.CardRefusal
	evidence := map[string]any{"request_refused": true}
	var reason string
	switch {
	case errors.Is(callErr, charge.ErrNotDispatched):
		reason = "the custodian refused the verification before sending it"
	case duplicate:
		evidence["duplicate_refused"] = true
		evidence["failure_code"] = string(billing.CodePaymentDuplicateRefused)
		reason = "the payment provider refused the verification as a duplicate"
	case errors.As(callErr, &refusal):
		evidence = map[string]any{
			"declined":               true,
			"response_code":          refusal.ResponseCode,
			"localization_id":        refusal.Code,
			"avs_response":           refusal.AVS,
			"cvv_response":           refusal.CVV,
			"decline_transaction_id": refusal.TransactionID,
		}
		reason = "card verification declined"
		if errors.Is(callErr, rails.ErrSaleRefused) {
			evidence = map[string]any{
				"request_refused": true,
				"gateway_refused": true,
				"response_code":   refusal.ResponseCode,
				"localization_id": refusal.Code,
			}
			reason = "provider refused the verification request"
			if !p.NewCard && checkoutRail.VaultGone(ctx, target, refusal, p.Instrument.RailCustomerRef) {
				raw, _ := json.Marshal(map[string]any{"operation_id": in.ID, "payment_method_id": p.PaymentMethodID, "psp_id": in.PspID})
				action := fmt.Sprintf("NMI answers the saved card %s missing under this PSP's current key, so the customer's verification with it was refused; check the PSP credentials, then ask the customer to add a new card. This closes when a payment with the card succeeds", p.PaymentMethodID)
				if _, err := incidents.Raise(ctx, h.database().Gen(ctx), incidents.Incident{
					Merchant: in.MerchantID, Type: incidents.CardMissing, PSP: in.PspID,
					Subject: SaleVaultMissing, Action: action, Evidence: raw,
				}, incidents.Item{Key: p.PaymentMethodID.String(), Body: raw}); err != nil {
					h.Log.ErrorContext(ctx, "NMI zero verify: could not record missing-vault finding", logx.Err(err), "operation_id", in.ID)
				}
			}
		}
		if p.Card != nil {
			if p.Card.Brand != "" {
				evidence["card_brand"] = p.Card.Brand
			}
			if p.Card.Last4 != "" {
				evidence["card_last4"] = p.Card.Last4
			}
		}
	default:
		return intents.Ambiguous("zero-amount verification outcome requires provider verification: " + callErr.Error())
	}
	if p.NewCard && createdVaultID != "" {
		if err := intents.DiscardVault(ctx, h.database(), in.MerchantID, uuidOf(in.PspID), createdVaultID, h.Collector.now()); err != nil {
			h.Log.WarnContext(ctx, "queue declined zero-verify vault removal", logx.Err(err), "vault_id", createdVaultID)
		}
	}
	if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); err != nil {
		return intents.Ambiguous("cannot retain verification refusal: " + err.Error())
	}
	return h.complete(ctx, in, nil, intents.TerminalWithEvidence(reason, evidence))
}

// collectNMIZeroVerify reads back an NMI $0 verification after an ambiguous
// submission using ReadVerificationEvidence.
func (h *CardSaleIntentHandler) collectNMIZeroVerify(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload) intents.Outcome {
	vaultAdapter, ok := rails.As[rails.CardVaultAdapter](h.Collector.deps.railsRegistry, models.Rail(in.Rail))
	if !ok {
		return intents.Ambiguous("accepted NMI account cannot be read")
	}
	target := rails.PSPTarget{MerchantID: billing.MerchantID(in.MerchantID), ID: *in.PspID, Rail: models.Rail(in.Rail)}
	orderRef := payments.NMISaleOrderReference(in.ID, p.E2ERunID)
	vaultID := p.Instrument.RailCustomerRef
	if p.NewCard && !p.Instrument.Proxied() {
		vaultID = intents.EvidenceString(in, "vault_id")
	}
	ev, err := vaultAdapter.ReadVerificationEvidence(ctx, target, orderRef, vaultID)
	if err != nil {
		return h.absentSale(ctx, in, err)
	}
	if ev.ResponseCode == 100 && ev.TransactionID != "" {
		facts := rails.SaleEvidence{
			TransactionID:   ev.TransactionID,
			OrderReference:  orderRef,
			CustomerVaultID: vaultID,
			Amount:          0,
			Currency:        p.Currency,
			Approved:        true,
		}
		if p.Card != nil {
			facts.CardBrand, facts.CardLast4 = p.Card.Brand, p.Card.Last4
		}
		return h.completeNMIZeroVerify(ctx, in, p, facts)
	}
	if ev.ResponseCode != 0 {
		evidence := map[string]any{
			"declined":               true,
			"response_code":          ev.ResponseCode,
			"localization_id":        decline.NMILocalizationID(ev.ResponseCode),
			"decline_transaction_id": ev.TransactionID,
		}
		if p.NewCard && vaultID != "" {
			if derr := intents.DiscardVault(ctx, h.database(), in.MerchantID, uuidOf(in.PspID), vaultID, h.Collector.now()); derr != nil {
				h.Log.WarnContext(ctx, "queue declined zero-verify vault removal", logx.Err(derr), "vault_id", vaultID)
			}
		}
		if perr := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); perr != nil {
			return intents.Ambiguous("cannot retain verification decline: " + perr.Error())
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("NMI declined this verification; nothing was charged", evidence))
	}
	return h.absentSale(ctx, in, nil)
}

// verifyNMIZeroAnswer confirms a retained NMI $0 verification approval against
// NMI's transaction report.
func (h *CardSaleIntentHandler) verifyNMIZeroAnswer(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload, receipt intents.CollectedReceipt) intents.Outcome {
	vaultAdapter, ok := rails.As[rails.CardVaultAdapter](h.Collector.deps.railsRegistry, models.Rail(in.Rail))
	outcome := intents.Succeeded(nil)
	if !ok {
		return h.complete(ctx, in, &receipt, outcome)
	}
	target := rails.PSPTarget{MerchantID: billing.MerchantID(in.MerchantID), ID: *in.PspID, Rail: models.Rail(in.Rail)}
	orderRef := payments.NMISaleOrderReference(in.ID, p.E2ERunID)
	ev, err := vaultAdapter.ReadVerificationEvidence(ctx, target, orderRef, receipt.NMICustomerVaultID())
	switch {
	case err != nil:
	case ev.ResponseCode == 100 && ev.TransactionID == receipt.TransactionID():
		if cerr := h.confirmSaleAnswer(ctx, in); cerr != nil {
			return intents.Ambiguous("cannot confirm verification read-back: " + cerr.Error())
		}
	default:
		if history, historyErr := intents.LoadSubmissionHistory(in); historyErr == nil && history.Settled(h.Collector.now()) {
			check := "disagrees"
			if ev.TransactionID == "" && ev.ResponseCode == 0 {
				check = "missing"
			}
			outcome.Evidence = map[string]any{"answer_checked": check}
		}
	}
	return h.complete(ctx, in, &receipt, outcome)
}

// submitStripeZeroVerify confirms an off-session Stripe SetupIntent for a $0
// recurring checkout, supporting both Stripe-vaulted cards (with 3DS) and
// neutral-custodian proxied cards.
func (h *CardSaleIntentHandler) submitStripeZeroVerify(ctx context.Context, in gen.BillingAction, p payments.NMISalePayload) intents.Outcome {
	setupAdapter, target, err := h.stripeSetup(in)
	if err != nil {
		return intents.Ambiguous("submitted Stripe setup account unavailable: " + err.Error())
	}
	setupParams, proxied, err := intents.StripeSetupParams(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	store := intents.NewStore(h.database())
	current, err := store.Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("read Stripe setup submission fence: " + err.Error())
	}
	if _, err := intents.LoadSubmissionHistory(current); err != nil {
		return intents.Ambiguous(err.Error())
	}
	if err := store.RequireClaim(ctx, in.ID); err != nil {
		return intents.Ambiguous("nothing sent: " + err.Error())
	}
	safe, err := store.StripeReplaySafe(ctx, current)
	if err != nil {
		return intents.Ambiguous("check Stripe idempotency retention window: " + err.Error())
	}
	if !safe {
		return h.unresolvedStripeSale(ctx, current, "Stripe idempotency retention window elapsed; provider receipt or operator resolution required")
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.BeforeProvider, Kind: in.IntentType, Operation: in.ID}); err != nil {
		return intents.Ambiguous(err.Error())
	}

	if proxied {
		providerCtx, cancel := breakerProviderContext(ctx)
		setiID, callErr := submitProxiedStripeZeroVerify(
			providerCtx, h.Collector.deps.custodians, h.Collector.deps.railsRegistry,
			h.Collector.deps.config, h.database(), h.Collector.deps.custodianTransports,
			target, setupParams, p.Instrument, p.Token, p.CustodianBinding,
		)
		cancel()
		if callErr != nil {
			var refusal *rails.CardRefusal
			if errors.As(callErr, &refusal) {
				code := refusal.DeclineCode
				if code == "" {
					code = refusal.Code
				}
				evidence := map[string]any{"declined": true, "decline_code": code}
				if perr := store.RecordProgress(ctx, in.ID, evidence); perr != nil {
					return intents.Ambiguous("cannot retain setup refusal: " + perr.Error())
				}
				return h.complete(ctx, in, nil, intents.TerminalWithEvidence("sale declined", evidence))
			}
			if errors.Is(callErr, charge.ErrNotDispatched) || errors.Is(callErr, rails.ErrRawCardDataNotEnabled) {
				evidence := map[string]any{"request_refused": true}
				if perr := store.RecordProgress(ctx, in.ID, evidence); perr != nil {
					return intents.Ambiguous("cannot retain setup refusal: " + perr.Error())
				}
				return h.complete(ctx, in, nil, intents.TerminalWithEvidence("provider refused the verification request", evidence))
			}
			if breakerProbe(ctx) != 0 {
				recordBreakerFailure(ctx, h.Collector.Breaker(), h.database(), in.MerchantID, uuidOf(in.PspID), breakerProbe(ctx), psphealth.IsImmediateOpenError(callErr))
			}
			return intents.Ambiguous("Stripe proxied setup outcome requires recovery: " + callErr.Error())
		}
		facts := rails.EngineSetupReceipt{
			SetupIntentID: setiID,
			MerchantID:    setupParams.MerchantID,
			PSPID:         setupParams.PSPID,
			CustomerID:    setupParams.CustomerID,
			OperationID:   setupParams.SessionID,
			Proxied:       true,
		}
		receipt, qerr := intents.QualifyStripeSetupReceipt(in, facts)
		if qerr != nil {
			return intents.Ambiguous("Stripe proxied setup receipt did not qualify: " + qerr.Error())
		}
		receipt, qerr = store.RetainCollectedReceipt(ctx, in, receipt)
		if qerr != nil {
			return intents.Ambiguous("cannot retain Stripe setup receipt: " + qerr.Error())
		}
		return h.complete(ctx, in, &receipt, intents.Succeeded(nil))
	}

	providerCtx, cancel := breakerProviderContext(ctx)
	setup, callErr := setupAdapter.ConfirmCardSetup(providerCtx, target, setupParams, setupParams.MethodRef)
	cancel()
	if callErr != nil {
		var refusal *rails.CardRefusal
		if errors.As(callErr, &refusal) {
			code := refusal.DeclineCode
			if code == "" {
				code = refusal.Code
			}
			evidence := map[string]any{"declined": true, "decline_code": code}
			if perr := store.RecordProgress(ctx, in.ID, evidence); perr != nil {
				return intents.Ambiguous("cannot retain setup refusal: " + perr.Error())
			}
			return h.complete(ctx, in, nil, intents.TerminalWithEvidence("sale declined", evidence))
		}
		if errors.Is(callErr, charge.ErrNotDispatched) {
			evidence := map[string]any{"request_refused": true}
			if perr := store.RecordProgress(ctx, in.ID, evidence); perr != nil {
				return intents.Ambiguous("cannot retain setup refusal: " + perr.Error())
			}
			return h.complete(ctx, in, nil, intents.TerminalWithEvidence("provider refused the verification request", evidence))
		}
		if breakerProbe(ctx) != 0 {
			recordBreakerFailure(ctx, h.Collector.Breaker(), h.database(), in.MerchantID, uuidOf(in.PspID), breakerProbe(ctx), psphealth.IsImmediateOpenError(callErr))
		}
		return intents.Ambiguous("Stripe setup outcome requires provider readback")
	}
	if setup.ID == "" {
		return intents.Ambiguous("Stripe setup outcome requires provider readback")
	}
	if err := store.RecordProgress(ctx, in.ID, map[string]any{
		stripeSetupIntentKey:      setup.ID,
		"authentication_required": setup.Status == "requires_action",
	}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	switch setup.Status {
	case "succeeded":
		facts := rails.EngineSetupReceipt{
			SetupIntentID: setup.ID,
			CustomerRef:   setupParams.CustomerRef,
			MethodRef:     setupParams.MethodRef,
			MerchantID:    setupParams.MerchantID,
			PSPID:         setupParams.PSPID,
			CustomerID:    setupParams.CustomerID,
			OperationID:   setupParams.SessionID,
		}
		receipt, err := intents.QualifyStripeSetupReceipt(in, facts)
		if err != nil {
			return intents.Ambiguous("Stripe setup receipt did not qualify: " + err.Error())
		}
		receipt, err = store.RetainCollectedReceipt(ctx, in, receipt)
		if err != nil {
			return intents.Ambiguous("cannot retain Stripe setup receipt: " + err.Error())
		}
		return h.complete(ctx, in, &receipt, intents.Succeeded(nil))
	case "requires_action":
		return intents.Ambiguous("Stripe setup requires customer authentication")
	case "canceled":
		evidence := map[string]any{"declined": true, "decline_code": "canceled"}
		if perr := store.RecordProgress(ctx, in.ID, evidence); perr != nil {
			return intents.Ambiguous("cannot retain setup refusal: " + perr.Error())
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("sale declined", evidence))
	default:
		return h.recoverStripeZeroVerify(ctx, in)
	}
}

func (h *CardSaleIntentHandler) recoverStripeZeroVerify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	current, err := intents.NewStore(h.database()).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if h.Collector.deps.config == nil {
		return intents.Parked("Stripe execution mode unavailable")
	}
	if blocked, reason := intents.GateExecution(ctx, h.Collector.deps.posture, current.MerchantID, intents.ActingOrigin(current)); blocked {
		return intents.Parked(reason)
	}
	setupAdapter, target, err := h.stripeSetup(current)
	if err != nil {
		return intents.Parked(err.Error())
	}
	setupParams, proxied, err := intents.StripeSetupParams(current)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if proxied {
		return h.unresolvedStripeSale(ctx, current, "proxied Stripe setup cannot be read back automatically")
	}
	reference := intents.EvidenceString(current, stripeSetupIntentKey)
	setup, found, err := setupAdapter.ReadCardSetup(ctx, target, setupParams, reference)
	if err != nil {
		return h.verifyStripeZeroVerify(ctx, current)
	}
	if !found {
		if reference != "" {
			return h.verifyStripeZeroVerify(ctx, current)
		}
		return h.resendLostStripeZeroVerify(ctx, current)
	}
	if setup.Status == "requires_action" && h.authenticationAbandoned(current) {
		if err := intents.NewStore(h.database()).RecordProgress(ctx, current.ID, map[string]any{"decline_code": "authentication_required"}); err != nil {
			return intents.Ambiguous(err.Error())
		}
		if err := setupAdapter.CancelCardSetup(ctx, target, setup.ID, "engine-setup-cancel:"+current.ID.String()); err != nil {
			return intents.Ambiguous(err.Error())
		}
		if current, err = intents.NewStore(h.database()).Get(ctx, current.ID); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	if setup.Status == "requires_payment_method" {
		code := setup.DeclineCode
		if code == "" {
			code = "authentication_required"
		}
		if err := intents.NewStore(h.database()).RecordProgress(ctx, current.ID, map[string]any{"decline_code": code}); err != nil {
			return intents.Ambiguous(err.Error())
		}
		if err := setupAdapter.CancelCardSetup(ctx, target, setup.ID, "engine-setup-cancel:"+current.ID.String()); err != nil {
			return intents.Ambiguous(err.Error())
		}
		if current, err = intents.NewStore(h.database()).Get(ctx, current.ID); err != nil {
			return intents.Ambiguous(err.Error())
		}
	}
	return h.verifyStripeZeroVerify(ctx, current)
}

func (h *CardSaleIntentHandler) resendLostStripeZeroVerify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	attempt := armedResend(in)
	if attempt == 0 {
		return h.verifyStripeZeroVerify(ctx, in)
	}
	if _, err := intents.LoadSubmissionHistory(in); err != nil {
		return h.verifyStripeZeroVerify(ctx, in)
	}
	if safe, err := intents.NewStore(h.database()).StripeReplaySafe(ctx, in); err != nil || !safe {
		return h.verifyStripeZeroVerify(ctx, in)
	}
	if intents.EvidenceString(in, invoiceClosedKey) == "true" {
		return h.verifyStripeZeroVerify(ctx, in)
	}
	p, err := payments.DecodeNMISalePayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if err := h.recheckSaleInstrument(ctx, in, p); err != nil {
		evidence := map[string]any{"request_refused": true}
		if rerr := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); rerr != nil {
			return intents.Ambiguous("cannot retain setup refusal: " + rerr.Error())
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("instrument changed before resend", evidence))
	}
	first, err := intents.NewStore(h.database()).BeginLostSaleResend(ctx, in, attempt, h.Collector.now())
	if err != nil {
		return intents.Ambiguous("fence Stripe setup resend: " + err.Error())
	}
	if !first {
		return h.verifyStripeZeroVerify(ctx, in)
	}
	if err := failpoint.Hit(ctx, failpoint.Site{Point: failpoint.AfterFence, Kind: in.IntentType, Operation: in.ID}); err != nil {
		return intents.Ambiguous(err.Error())
	}
	return h.submitStripeZeroVerify(ctx, in, p)
}

func (h *CardSaleIntentHandler) verifyStripeZeroVerify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	setupAdapter, target, err := h.stripeSetup(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	setupParams, proxied, err := intents.StripeSetupParams(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if proxied {
		return h.unresolvedStripeSale(ctx, in, "proxied Stripe setup cannot be read back automatically")
	}
	reference := intents.EvidenceString(in, stripeSetupIntentKey)
	setup, found, err := setupAdapter.ReadCardSetup(ctx, target, setupParams, reference)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if !found {
		if reference != "" {
			return h.unresolvedStripeSale(ctx, in, "known Stripe setup is no longer readable; no replacement setup may be created")
		}
		return h.lostStripeSale(ctx, in)
	}
	store := intents.NewStore(h.database())
	progress := map[string]any{
		stripeSetupIntentKey:      setup.ID,
		"authentication_required": setup.Status == "requires_action",
	}
	if err := store.RecordProgress(ctx, in.ID, progress); err != nil {
		return intents.Ambiguous(err.Error())
	}
	switch setup.Status {
	case "requires_action":
		if h.authenticationAbandoned(in) {
			return intents.Retryable("abandoned authentication requires gated cancellation of the same setup")
		}
		return intents.Ambiguous("Stripe setup requires customer authentication")
	case "requires_payment_method":
		return intents.Retryable("Stripe setup failure requires gated cancellation of the same setup")
	case "canceled":
		code := setup.DeclineCode
		if retained := intents.EvidenceString(in, "decline_code"); retained != "" {
			code = retained
		}
		if code == "" {
			code = "canceled"
		}
		evidence := map[string]any{"declined": true, "decline_code": code}
		if err := store.RecordProgress(ctx, in.ID, evidence); err != nil {
			return intents.Ambiguous("cannot retain setup refusal: " + err.Error())
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("sale declined", evidence))
	case "succeeded":
		receipt, found, err := intents.ReadStripeSetupReceipt(ctx, in, h.Collector.deps.railsRegistry, setup.ID)
		if err != nil || !found {
			return intents.Ambiguous("Stripe setup has no qualified receipt")
		}
		receipt, err = store.RetainCollectedReceipt(ctx, in, receipt)
		if err != nil {
			return intents.Ambiguous("cannot retain Stripe setup receipt: " + err.Error())
		}
		return h.complete(ctx, in, &receipt, intents.Succeeded(nil))
	default:
		return intents.Ambiguous("Stripe setup is still processing")
	}
}
