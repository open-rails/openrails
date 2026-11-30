package payment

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
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/attempts"
	"github.com/open-rails/openrails/internal/modules/mandates"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	hscharge "github.com/open-rails/openrails/internal/modules/payments/rails/hyperswitch"
	"github.com/open-rails/openrails/internal/modules/payments/rails/nmidirect"
	"github.com/open-rails/openrails/internal/modules/payments/rails/nmiproxy"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func NMISaleIdempotencyKey(key string) string {
	return payments.TypeNMISale + ":" + strings.TrimSpace(key)
}

type NMISaleIntentHandler struct {
	Sale   *NMISaleService
	Policy intents.BackoffPolicy
	Log    *slog.Logger
}

func NewNMISaleIntentHandler(logger *slog.Logger, sale *NMISaleService) *NMISaleIntentHandler {
	return &NMISaleIntentHandler{Sale: sale, Policy: intents.DefaultBackoff, Log: logger}
}
func (h *NMISaleIntentHandler) Type() string                         { return payments.TypeNMISale }
func (h *NMISaleIntentHandler) Backoff(attempts int32) time.Duration { return h.Policy.Delay(attempts) }
func (h *NMISaleIntentHandler) PrunePolicy() (bool, bool)            { return true, true }
func (h *NMISaleIntentHandler) CommitsTerminalOutcome() bool         { return true }
func (h *NMISaleIntentHandler) CheckRelevance(context.Context, gen.BillingProviderIntent) (intents.Relevance, error) {
	return intents.StillRelevant(), nil
}
func (h *NMISaleIntentHandler) database() *db.DB {
	if h.Sale == nil || h.Sale.RailPaymentMethodService == nil {
		return nil
	}
	return h.Sale.RailPaymentMethodService.DB
}

func (h *NMISaleIntentHandler) Execute(ctx context.Context, in gen.BillingProviderIntent) intents.Outcome {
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
	client, err := h.Sale.nmiClient(db.WithPSPID(ctx, *in.PspID), nmiIntentClientName(p.PSP, in.Rail))
	if err != nil || client == nil {
		return intents.Parked("accepted NMI account cannot be armed")
	}
	owner, account := client.AccountIdentity()
	if owner != in.MerchantID || account != *in.PspID {
		return intents.Parked("NMI client does not identify the accepted account")
	}
	if client.ReadOnly {
		return intents.Parked("nmi client is read-only")
	}
	// A one-off buy on a saved card is a one-click use of its card-on-file
	// lineage, or stores it; an invoice with a recurring line opens a recurring
	// agreement.
	credential, err := nmidirect.StoredCredentialFor(p.Instrument.Cites(charge.InitiatorCustomer, p.Agreement()))
	if err != nil {
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence(err.Error(), map[string]any{"not_executed": true}))
	}
	var proxy *hscharge.Charger
	if p.HyperSwitch != nil {
		if proxy, err = hyperSwitchProxy(ctx, h.Sale.Config, h.database(), *p.HyperSwitch, p.Instrument, client); err != nil {
			return intents.Parked(err.Error())
		}
	}
	var held *nmiproxy.Charger
	if p.Instrument.Custodian == models.CustodianBasisTheory || p.Instrument.Custodian == models.CustodianPlatform {
		if h.Sale.Config == nil {
			return intents.Parked("Basis Theory sale writes unavailable")
		}
		if posture := (controls.View{DB: h.database()}).Posture(ctx, in.MerchantID); posture.ReadOnly() {
			return intents.Parked("Basis Theory sale writes unavailable: " + posture.Reason)
		}
		if p.Instrument.CustodianID == nil {
			return intents.Parked("accepted custody is missing")
		}
		cfg, proxy, bt, err := h.Sale.Custody.basisTheory(db.WithCustodianID(ctx, *p.Instrument.CustodianID), *in.PspID)
		if err != nil {
			return intents.Parked("Basis Theory custody cannot be armed: " + err.Error())
		}
		held = proxy
		if cfg.Custody.Custodian != p.Instrument.Custodian {
			return intents.Parked("accepted custody kind changed")
		}
		if p.Token == "" {
			token, err := bt.GetToken(ctx, p.Instrument.RailMethodRef)
			if err != nil {
				return intents.Parked("platform saved card cannot be verified")
			}
			if token.ID != p.Instrument.RailMethodRef || token.Type != "card" || token.TenantID != cfg.Custody.AccountID || cfg.Custody.Container != "" && (len(token.Containers) != 1 || token.Containers[0] != cfg.Custody.Container) {
				return h.complete(ctx, in, nil, intents.TerminalWithEvidence("platform saved card belongs to another merchant", map[string]any{"not_executed": true}))
			}
		} else {
			token, err := bt.GetTokenIntent(ctx, p.Token)
			if err != nil {
				return intents.Parked("platform collection cannot be verified")
			}
			if err := validatePlatformCollection(cfg.Custody, token); err != nil {
				return h.complete(ctx, in, nil, intents.TerminalWithEvidence("platform collection belongs to another merchant", map[string]any{"not_executed": true}))
			}
		}
	}
	if outcome, fenced := h.fenceSale(ctx, in, p); !fenced {
		return outcome
	}
	minor, err := moneyutil.NativeToRailMinorExact(p.Currency, p.Amount)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	if proxy != nil {
		return h.submitHyperSwitchSale(ctx, in, p, proxy, client, minor)
	}
	if held != nil {
		return h.submitBasisTheorySale(ctx, in, p, held, client, minor)
	}
	params := nmi.SaleParams{CustomerVaultID: p.Instrument.RailCustomerRef, BillingID: p.Instrument.RailMethodRef, Amount: minor, Currency: p.Currency, OrderDescription: p.Description, OrderID: payments.NMISaleOrderReference(in.ID, p.E2ERunID), StoredCredential: credential}
	if p.Token != "" {
		// An invoice's new card: one sale charges it and, unless it is kept for
		// this purchase only, saves it in a new vault.
		params.PaymentToken = p.Token
		if p.SavesCard() {
			params.SaveCard = newCardVault(p.Billing)
		}
	}
	response, callErr := client.RunSale(ctx, params)
	if callErr != nil {
		duplicate := errors.Is(callErr, nmi.ErrDuplicateTransaction)
		if !duplicate && !errors.Is(callErr, nmi.ErrSaleRefused) && nmi.RequiresVerification(callErr) {
			return intents.Ambiguous("sale outcome requires provider verification")
		}
		var refusal *nmi.CustomerVaultError
		evidence := map[string]any{"request_refused": true}
		reason := "provider refused the sale request"
		if duplicate {
			// NMI's duplicate check refused this unique order unprocessed.
			evidence["duplicate_refused"] = true
			evidence["failure_code"] = string(billing.CodePaymentDuplicateRefused)
			reason = "the payment provider refused the charge as a duplicate of an identical charge just made on this card; nothing was charged"
		} else if errors.As(callErr, &refusal) {
			evidence = map[string]any{"declined": true, "response_code": refusal.ResponseCode, "localization_id": refusal.LocalizationID, "avs_response": refusal.AVSResponse, "cvv_response": refusal.CVVResponse, "decline_transaction_id": refusal.TransactionID}
			reason = "sale declined"
			if errors.Is(callErr, nmi.ErrSaleRefused) {
				evidence = map[string]any{"request_refused": true, "gateway_refused": true, "response_code": refusal.ResponseCode, "localization_id": refusal.LocalizationID}
				reason = "provider refused the sale request"
				if p.Token == "" && client.VaultGone(ctx, refusal, p.Instrument.RailCustomerRef) {
					parked, err := h.database().Gen(ctx).ParkNMIVaultPaymentMethod(ctx, gen.ParkNMIVaultPaymentMethodParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID, PspID: *in.PspID, RailCustomerRef: p.Instrument.RailCustomerRef})
					if err != nil {
						h.Log.WarnContext(ctx, "NMI sale: park saved card whose vault is gone", logx.Err(err), "payment_method_id", p.PaymentMethodID)
					} else if parked > 0 {
						h.Log.ErrorContext(ctx, "NMI sale: saved card PARKED — its vault is gone at NMI; the customer must add a card", "payment_method_id", p.PaymentMethodID)
					}
				}
			}
			// A new card is known only to NMI: its report names the card tried.
			if p.Token != "" && refusal.TransactionID != "" {
				if brand, last4, err := client.TransactionCard(ctx, refusal.TransactionID); err != nil {
					h.Log.WarnContext(ctx, "read the declined new card", logx.Err(err), "transaction_id", refusal.TransactionID)
				} else {
					evidence["card_brand"], evidence["card_last4"] = brand, last4
				}
			}
			// A declined card is no stored credential: drop a vault the
			// sale asked for and the gateway made anyway.
			if params.SaveCard != nil && refusal.CustomerVaultID != "" {
				if err := client.DeleteCustomerVault(ctx, nmi.DeleteCustomerVaultData{CustomerVaultID: refusal.CustomerVaultID}); err != nil {
					h.Log.WarnContext(ctx, "delete the declined new card's vault", logx.Err(err), "vault_id", refusal.CustomerVaultID)
				}
			}
		}
		if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); err != nil {
			return intents.Ambiguous("cannot retain sale refusal: " + err.Error())
		}
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence(reason, evidence))
	}
	if response == nil || response.TransactionID == "" {
		return intents.Ambiguous("sale response has no transaction candidate")
	}
	receipt, err := intents.NMIAnswerReceipt(in, response)
	if err != nil {
		return h.collect(ctx, in, client, response.TransactionID)
	}
	read, found, err := intents.ReadNMICollectionReceipt(ctx, in, upgradeReceiptResolver{client}, response.TransactionID)
	if (err == nil && found) || errors.Is(err, nmi.ErrReceiptMismatch) {
		return h.settleRead(ctx, in, client, read, found, err)
	}
	// Book the approved answer while NMI's records cannot confirm it yet.
	store := intents.NewStore(h.database())
	if err := store.RecordProgress(ctx, in.ID, map[string]any{"answer_check": "pending"}); err != nil {
		return intents.Ambiguous("cannot retain answer check: " + err.Error())
	}
	retained, err := store.RetainCollectedReceipt(ctx, in, receipt)
	if err != nil {
		return intents.Ambiguous("cannot retain sale answer receipt: " + err.Error())
	}
	return h.complete(ctx, in, &retained, intents.Succeeded(nil))
}

// submitHyperSwitchSale charges an invoice's HyperSwitch-held card through the
// custodian's NMI proxy: the customer-present storing charge of the
// subscription the invoice opens.
func (h *NMISaleIntentHandler) submitHyperSwitchSale(ctx context.Context, in gen.BillingProviderIntent, p payments.NMISalePayload, proxy *hscharge.Charger, client *nmi.NMIClient, minor moneyutil.Cents) intents.Outcome {
	result, refusal, err := proxy.ChargeInitialRecurring(ctx, charge.Request{Instrument: charge.Instrument{Rail: "nmi", CustomerRef: p.Instrument.RailCustomerRef, MethodRef: p.Instrument.RailMethodRef},
		AmountMinor: minor, Currency: p.Currency, Description: p.Description, OrderRef: payments.NMISaleOrderReference(in.ID, p.E2ERunID), Context: p.Instrument.Cites(charge.InitiatorCustomer, p.Agreement())})
	return h.proxyOutcome(ctx, in, client, result, refusal, err)
}

// submitBasisTheorySale charges a collected or saved Basis Theory card
// through the custodian's proxy, in the customer's presence.
func (h *NMISaleIntentHandler) submitBasisTheorySale(ctx context.Context, in gen.BillingProviderIntent, p payments.NMISalePayload, proxy *nmiproxy.Charger, client *nmi.NMIClient, minor moneyutil.Cents) intents.Outcome {
	source := nmiproxy.Source{TokenIntentID: p.Token}
	if p.Token == "" {
		source.TokenID = p.Instrument.RailMethodRef
	}
	result, refusal, err := proxy.WithSource(source).Sale(ctx, charge.Request{Instrument: charge.Instrument{Rail: nmiproxy.Rail},
		AmountMinor: minor, Currency: p.Currency, Description: p.Description, OrderRef: payments.NMISaleOrderReference(in.ID, p.E2ERunID), Context: p.Instrument.Cites(charge.InitiatorCustomer, p.Agreement())})
	return h.proxyOutcome(ctx, in, client, result, refusal, err)
}

// proxyOutcome is a custodian proxy's answer to a sale: refused before it
// reached the gateway, declined there, or charged.
func (h *NMISaleIntentHandler) proxyOutcome(ctx context.Context, in gen.BillingProviderIntent, client *nmi.NMIClient, result charge.Result, refusal *nmi.CustomerVaultError, err error) intents.Outcome {
	var evidence map[string]any
	reason := "sale declined"
	switch {
	case errors.Is(err, charge.ErrNotDispatched):
		evidence, reason = map[string]any{"request_refused": true}, "the custodian refused the sale before sending it"
	case errors.Is(err, nmi.ErrDuplicateTransaction):
		// The gateway refused this unique order without processing it.
		evidence = map[string]any{"request_refused": true, "duplicate_refused": true, "failure_code": string(billing.CodePaymentDuplicateRefused)}
		reason = "the payment provider refused the charge as a duplicate of an identical charge just made on this card; nothing was charged"
	case errors.Is(err, nmi.ErrSaleRefused):
		errors.As(err, &refusal)
		fallthrough
	case err == nil && refusal != nil:
		evidence = map[string]any{"declined": true, "response_code": refusal.ResponseCode, "localization_id": refusal.LocalizationID, "avs_response": refusal.AVSResponse, "cvv_response": refusal.CVVResponse, "decline_transaction_id": refusal.TransactionID}
		if errors.Is(err, nmi.ErrSaleRefused) {
			evidence = map[string]any{"request_refused": true, "gateway_refused": true, "response_code": refusal.ResponseCode, "localization_id": refusal.LocalizationID}
			reason = "provider refused the sale request"
		}
		p, decodeErr := payments.DecodeNMISalePayload(in)
		if decodeErr != nil {
			return intents.Ambiguous(decodeErr.Error())
		}
		if p.Token != "" && p.SavesCard() && refusal.CustomerVaultID != "" {
			if err := client.DeleteCustomerVault(ctx, nmi.DeleteCustomerVaultData{CustomerVaultID: refusal.CustomerVaultID}); err != nil {
				h.Log.WarnContext(ctx, "delete the declined new card's vault", logx.Err(err), "vault_id", refusal.CustomerVaultID)
			}
		}
	case err != nil:
		return intents.Ambiguous("sale outcome requires provider verification")
	case result.TransactionID == "" || result.Declined:
		return intents.Ambiguous("sale response has no transaction candidate")
	default:
		return h.collect(ctx, in, client, result.TransactionID)
	}
	if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); err != nil {
		return intents.Ambiguous("cannot retain sale refusal: " + err.Error())
	}
	return h.complete(ctx, in, nil, intents.TerminalWithEvidence(reason, evidence))
}

// fenceSale re-checks the accepted instrument and takes the write-once
// submission fence. Only the fence winner may send money.
func (h *NMISaleIntentHandler) fenceSale(ctx context.Context, in gen.BillingProviderIntent, p payments.NMISalePayload) (intents.Outcome, bool) {
	err := h.database().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// A new card is saved by the sale itself: no method exists yet.
		if p.NewCard {
			return nil
		}
		method, err := h.database().NewWithPgxTx(tx).Gen(ctx).GetPaymentMethodForShare(ctx, gen.GetPaymentMethodForShareParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID})
		if err != nil {
			return err
		}
		if method.CustomerID.String() != p.UserID || !paymentmethods.Chargeable(method) {
			return errors.New("sale method changed before submission")
		}
		if err := p.Instrument.Matches(method); err != nil {
			return err
		}
		q := h.database().NewWithPgxTx(tx).Gen(ctx)
		if err := mandates.Recheck(ctx, q, in.MerchantID, p.ReuseConsent); err != nil {
			return err
		}
		return mandates.Recheck(ctx, q, in.MerchantID, p.Instrument.Mandate)
	})
	if err != nil {
		return h.complete(ctx, in, nil, intents.TerminalWithEvidence("instrument changed before submission", map[string]any{"not_executed": true})), false
	}
	// An NMI sale's submission time starts its receipt observation delay. It
	// is written before the fence, so a fenced sale always carries it.
	store := intents.NewStore(h.database())
	if in.Rail != string(models.RailStripe) {
		if _, err := store.RecordProgressIfAbsent(ctx, in.ID, "submitted_at", h.Sale.now().UTC().Format(time.RFC3339Nano)); err != nil {
			return intents.Ambiguous("cannot retain sale submission time: " + err.Error()), false
		}
	}
	submitted, err := store.RecordProgressIfAbsent(ctx, in.ID, "sale_submitted", true)
	if err != nil {
		return intents.Ambiguous("cannot retain sale submission fence: " + err.Error()), false
	}
	if !submitted {
		return h.Verify(ctx, in), false
	}
	return intents.Outcome{}, true
}

func (h *NMISaleIntentHandler) executeStripeSale(ctx context.Context, in gen.BillingProviderIntent, p payments.NMISalePayload) intents.Outcome {
	if h.Sale.Config == nil {
		return intents.Parked("Stripe sale writes unavailable")
	}
	if posture := (controls.View{DB: h.database()}).Posture(ctx, in.MerchantID); posture.ReadOnly() {
		return intents.Parked("Stripe sale writes unavailable: " + posture.Reason)
	}
	if _, err := h.stripeService(ctx, in); err != nil {
		return intents.Parked(err.Error())
	}
	if outcome, fenced := h.fenceSale(ctx, in, p); !fenced {
		return outcome
	}
	return h.submitStripeSale(ctx, in)
}

func (h *NMISaleIntentHandler) Verify(ctx context.Context, in gen.BillingProviderIntent) intents.Outcome {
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
		if intents.EvidenceString(current, "answer_check") == "pending" {
			return h.checkAnswer(ctx, current, receipt)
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
		// A crashed claim is not a submitted payment. Re-enter the executor
		// through its write gates; verification itself never sends money.
		return intents.Retryable("accepted sale has not been submitted")
	}
	if current.Rail == string(models.RailStripe) {
		return h.verifyStripeSale(ctx, current)
	}
	client, err := h.Sale.nmiClient(db.WithPSPID(ctx, *current.PspID), nmiIntentClientName(p.PSP, current.Rail))
	if err != nil || client == nil {
		return intents.Ambiguous("accepted NMI account cannot be read")
	}
	return h.collect(ctx, current, client, intents.EvidenceString(current, "transaction_id"))
}

// checkAnswer compares the booked answer with NMI's records.
func (h *NMISaleIntentHandler) checkAnswer(ctx context.Context, in gen.BillingProviderIntent, receipt intents.CollectedReceipt) intents.Outcome {
	p, err := payments.DecodeNMISalePayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	client, err := h.Sale.nmiClient(db.WithPSPID(ctx, *in.PspID), nmiIntentClientName(p.PSP, in.Rail))
	if err != nil || client == nil {
		return intents.Ambiguous("accepted NMI account cannot be read")
	}
	read, found, err := intents.ReadNMICollectionReceipt(ctx, in, upgradeReceiptResolver{client}, receipt.TransactionID())
	reason := ""
	switch {
	case errors.Is(err, nmi.ErrReceiptMismatch):
		reason = err.Error()
	case err != nil:
		return intents.Ambiguous("sale answer check failed: " + err.Error())
	case found && read.NMICustomerVaultID() != receipt.NMICustomerVaultID():
		reason = "the sale names another customer vault"
	case !found:
		submitted, err := time.Parse(time.RFC3339Nano, intents.EvidenceString(in, "submitted_at"))
		if err != nil || h.Sale.now().Before(submitted.Add(saleUnconfirmedWindow)) {
			return intents.Ambiguous("sale answer is not yet visible in NMI's records")
		}
		reason = "NMI shows no qualifying sale under the order"
	}
	check := "confirmed"
	progress := map[string]any{}
	if reason != "" {
		check = "contradicted"
		reference := payments.NMISaleOrderReference(in.ID, p.E2ERunID)
		invoice := billing.InvoiceID(p.InvoiceID).String()
		facts := map[string]any{"operation_id": in.ID.String(), "customer_id": p.UserID, "invoice_id": invoice, "order_reference": reference, "transaction_id": receipt.TransactionID(), "reason": reason}
		raw, _ := json.Marshal(facts)
		action := fmt.Sprintf("NMI approved the sale for invoice %s (transaction %s) and OpenRails booked it from that answer, but NMI's records disagree: %s; the invoice stays paid and its access granted; check order %s at NMI and, if no money moved, decide whether to take back what the invoice bought.", invoice, receipt.TransactionID(), reason, reference)
		wctx, cancel := intents.LedgerWriteContext(ctx)
		defer cancel()
		if _, err := h.database().Gen(wctx).UpsertReconciliationFinding(wctx, gen.UpsertReconciliationFindingParams{MerchantID: in.MerchantID, FindingType: SaleAnswerContradictedFinding,
			SubjectKey: in.ID.String(), Severity: "high", Status: "requires_review", RecommendedAction: &action, Evidence: raw}); err != nil {
			return intents.Ambiguous("cannot retain sale answer disagreement: " + err.Error())
		}
		progress["answer_check_reason"] = reason
	} else if card := read.NMICard(); card.Last4 != "" {
		card.Brand = strings.ToLower(card.Brand)
		brand, last4, _, _ := card.Columns()
		if err := h.database().Gen(ctx).FillPaymentCard(ctx, gen.FillPaymentCardParams{MerchantID: in.MerchantID, ID: p.PaymentID, CardBrand: brand, CardLast4: last4}); err != nil {
			return intents.Ambiguous("cannot retain sale card: " + err.Error())
		}
	}
	progress["answer_check"] = check
	if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, progress); err != nil {
		return intents.Ambiguous("cannot retain sale answer check: " + err.Error())
	}
	return h.complete(ctx, in, &receipt, intents.Succeeded(nil))
}

func (h *NMISaleIntentHandler) collect(ctx context.Context, in gen.BillingProviderIntent, client *nmi.NMIClient, reference string) intents.Outcome {
	receipt, found, err := intents.ReadNMICollectionReceipt(ctx, in, upgradeReceiptResolver{client}, reference)
	return h.settleRead(ctx, in, client, receipt, found, err)
}

func (h *NMISaleIntentHandler) settleRead(ctx context.Context, in gen.BillingProviderIntent, client *nmi.NMIClient, receipt intents.CollectedReceipt, found bool, err error) intents.Outcome {
	if err != nil || !found {
		return h.absentSale(ctx, in, client, err)
	}
	receipt, err = intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt)
	if err != nil {
		return intents.Ambiguous("cannot retain sale receipt: " + err.Error())
	}
	return h.complete(ctx, in, &receipt, intents.Succeeded(nil))
}

// SaleUnresolvedFinding is a submitted sale whose outcome NMI's reads cannot
// settle. The invoice stays processing, and its customer cannot pay it again,
// until the sale is resolved.
const SaleUnresolvedFinding = "life.sale.unresolved"

// saleUnconfirmedWindow releases an empty order one hour after submission.
const saleUnconfirmedWindow = time.Hour

// SaleReleasedFinding records a release without proof of nonexecution.
const SaleReleasedFinding = "life.sale.released_unconfirmed"

// SaleCardNotSavedFinding records paid access awaiting card storage.
const SaleCardNotSavedFinding = "life.sale.card_not_saved"

// SaleAnswerContradictedFinding records a booked answer NMI's records contradict.
const SaleAnswerContradictedFinding = "life.sale.answer_contradicted"

// absentSale settles a submitted sale without a qualified receipt. After the
// observation delay, NMI's definitive decline ends it. An empty order search
// releases it after the unconfirmed window, without proof of nonexecution.
func (h *NMISaleIntentHandler) absentSale(ctx context.Context, in gen.BillingProviderIntent, client *nmi.NMIClient, receiptErr error) intents.Outcome {
	// The row as stored: a sale just sent holds the submission time its
	// caller's copy predates.
	in, err := intents.NewStore(h.database()).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("cannot load submitted sale: " + err.Error())
	}
	if history, err := intents.LoadSubmissionHistory(in); err == nil && !history.Settled(h.Sale.now()) {
		if receiptErr != nil {
			return intents.Ambiguous("sale receipt read failed: " + receiptErr.Error())
		}
		return intents.Ambiguous("sale receipt is not yet visible")
	}
	p, err := payments.DecodeNMISalePayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	order, err := client.ReadOrderAttempts(ctx, payments.NMISaleOrderReference(in.ID, p.E2ERunID))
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
		submitted, err := time.Parse(time.RFC3339Nano, intents.EvidenceString(in, "submitted_at"))
		if err == nil && !h.Sale.now().Before(submitted.Add(saleUnconfirmedWindow)) {
			return h.releaseUnconfirmed(ctx, in, "1h window elapsed and NMI's order search shows zero transactions")
		}
		return h.unresolvedSale(ctx, in, p, "NMI shows no transaction under the sale's order, which does not prove nothing was charged")
	case receiptErr != nil:
		return h.unresolvedSale(ctx, in, p, fmt.Sprintf("NMI holds %d transaction(s) under the sale's order but its receipt does not qualify: %v", order.Transactions, receiptErr))
	default:
		return h.unresolvedSale(ctx, in, p, fmt.Sprintf("NMI holds %d transaction(s) under the sale's order but none is an approved sale of the accepted terms", order.Transactions))
	}
}

func (h *NMISaleIntentHandler) releaseUnconfirmed(ctx context.Context, in gen.BillingProviderIntent, reason string) intents.Outcome {
	if _, paid, err := intents.LoadCollectedReceipt(in); err != nil {
		return intents.Ambiguous(err.Error())
	} else if paid {
		return intents.Ambiguous("paid sale cannot be released")
	}
	evidence := map[string]any{"released_unconfirmed": true, "release_reason": reason, "submitted_at": intents.EvidenceString(in, "submitted_at")}
	if record := intents.OperatorResolutionRecord(ctx); record != nil {
		evidence["operator_resolution"] = record
	}
	if err := intents.NewStore(h.database()).RecordProgress(ctx, in.ID, evidence); err != nil {
		return intents.Ambiguous("cannot retain unconfirmed sale release: " + err.Error())
	}
	return h.complete(ctx, in, nil, intents.TerminalWithEvidence(reason, evidence))
}

// unresolvedSale keeps the sale unknown as a standing operator finding,
// closed when the sale completes.
func (h *NMISaleIntentHandler) unresolvedSale(ctx context.Context, in gen.BillingProviderIntent, p payments.NMISalePayload, reason string) intents.Outcome {
	reference := payments.NMISaleOrderReference(in.ID, p.E2ERunID)
	invoice := billing.InvoiceID(p.InvoiceID).String()
	evidence := map[string]any{"operation_id": in.ID.String(), "customer_id": p.UserID, "order_reference": reference, "reason": reason, "invoice_id": invoice}
	subject := "the card sale for invoice " + invoice
	raw, _ := json.Marshal(evidence)
	action := fmt.Sprintf("NMI cannot confirm %s (customer %s): %s. Nothing is resent, and the customer cannot pay for it again while this stands. Look up order reference %s at NMI, then run `openrails intents resolve --intent %s --receipt <transaction id>` if it was charged; `--not-executed` accepts NMI's definitive decline or an empty order search with an actor and reason attesting release without proof. An empty order search releases automatically after one hour from submission.", subject, p.UserID, reason, reference, in.ID)
	wctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	if _, err := h.database().Gen(wctx).UpsertReconciliationFinding(wctx, gen.UpsertReconciliationFindingParams{MerchantID: in.MerchantID, FindingType: SaleUnresolvedFinding,
		SubjectKey: in.ID.String(), Severity: "high", Status: "requires_review", RecommendedAction: &action, Evidence: raw}); err != nil {
		h.Log.ErrorContext(ctx, "nmi sale: could not record the unresolved-sale finding", logx.Err(err), "operation_id", in.ID)
	}
	return intents.Ambiguous(reason)
}

func (h *NMISaleIntentHandler) Resolve(ctx context.Context, in gen.BillingProviderIntent, resolution intents.Resolution) (intents.Outcome, error) {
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
			return intents.Outcome{}, intents.RejectResolution("post-submission sale nonexecution is not provable from search absence")
		}
		return h.resolveStripeSale(ctx, in, resolution.ProviderReference)
	}
	client, err := h.Sale.nmiClient(db.WithPSPID(ctx, *in.PspID), nmiIntentClientName(p.PSP, in.Rail))
	if err != nil {
		return intents.Outcome{}, err
	}
	if resolution.NotExecuted {
		if _, paid, err := intents.LoadCollectedReceipt(in); err != nil {
			return intents.Outcome{}, intents.RejectResolution("cannot read retained sale receipt: %v", err)
		} else if paid {
			return intents.Outcome{}, intents.RejectResolution("paid sale cannot be released")
		}
		order, err := client.ReadOrderAttempts(ctx, payments.NMISaleOrderReference(in.ID, p.E2ERunID))
		if err != nil {
			return intents.Outcome{}, intents.RejectResolution("NMI transaction search is unavailable: %v", err)
		}
		if order.Transactions == 0 {
			return h.releaseUnconfirmed(ctx, in, "operator attested release and NMI's order search shows zero transactions"), nil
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
	receipt, found, err := intents.ReadNMICollectionReceipt(ctx, in, upgradeReceiptResolver{client}, resolution.ProviderReference)
	if err != nil || !found {
		return intents.Outcome{}, intents.RejectResolution("exact sale receipt is unavailable or contradicts accepted terms")
	}
	receipt, err = intents.NewStore(h.database()).RetainCollectedReceipt(ctx, in, receipt)
	if err != nil {
		return intents.Outcome{}, err
	}
	return h.complete(ctx, in, &receipt, intents.Succeeded(nil)), nil
}

func (h *NMISaleIntentHandler) complete(ctx context.Context, in gen.BillingProviderIntent, receipt *intents.CollectedReceipt, outcome intents.Outcome) intents.Outcome {
	p, err := payments.DecodeNMISalePayload(in)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	ctx = db.WithPSPID(ctx, *in.PspID)
	var saved *models.PaymentMethod
	var storageErr error
	var answerPending bool
	if outcome.Class == intents.OutcomeSucceeded {
		if saved, err = h.newCardMethod(ctx, in, p, receipt); err != nil {
			storageErr = err
		}
	}
	err = h.database().MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.database().NewWithPgxTx(tx)
		customer, _ := uuid.Parse(p.UserID)
		if _, err := d.Gen(ctx).LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: customer}); err != nil {
			return err
		}
		current, err := d.Gen(ctx).LockProviderIntentForSaleCompletion(ctx, gen.LockProviderIntentForSaleCompletionParams{MerchantID: in.MerchantID, ID: in.ID})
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
		now := h.Sale.now().UTC()
		if _, err := d.Gen(ctx).ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: in.MerchantID, FindingType: SaleUnresolvedFinding, SubjectKey: in.ID.String()}); err != nil {
			return err
		}
		if err := h.completeInvoice(ctx, d, in, p, customer, receipt, success, evidence, outcome, now, saved); err != nil {
			return err
		}
		if record := intents.OperatorResolutionRecord(ctx); record != nil {
			evidence["operator_resolution"] = record
		}
		if outcome.Evidence["released_unconfirmed"] == true {
			action := fmt.Sprintf("Sale for customer %s, invoice %s was released without proof of nonexecution. Check order %s at NMI. If money appears later, reconcile the exact transaction with this invoice and any replacement payment, then refund the unhonored charge at NMI and record the refund. A terminal intent cannot accept --receipt; release does not schedule further verification.", p.UserID, billing.InvoiceID(p.InvoiceID), payments.NMISaleOrderReference(in.ID, p.E2ERunID))
			facts := map[string]any{"operation_id": in.ID.String(), "customer_id": p.UserID, "invoice_id": billing.InvoiceID(p.InvoiceID).String(), "order_reference": payments.NMISaleOrderReference(in.ID, p.E2ERunID), "submitted_at": evidence["submitted_at"], "reason": evidence["release_reason"]}
			raw, err := json.Marshal(facts)
			if err != nil {
				return err
			}
			if _, err := d.Gen(ctx).UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: in.MerchantID, FindingType: SaleReleasedFinding, SubjectKey: in.ID.String(), Severity: "high", Status: "requires_review", RecommendedAction: &action, Evidence: raw}); err != nil {
				return err
			}
		}
		if storageErr != nil {
			payment, err := d.Gen(ctx).GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: in.MerchantID, ID: p.PaymentID})
			if err != nil {
				return err
			}
			facts := map[string]any{"customer_id": p.UserID, "invoice_id": billing.InvoiceID(p.InvoiceID).String(), "reason": storageErr.Error()}
			action := fmt.Sprintf("Card was not saved for customer %s, invoice %s. Paid access is available; card storage will retry. Ask the customer to save a card if storage cannot recover.", p.UserID, billing.InvoiceID(p.InvoiceID))
			if payment.SubscriptionID != nil {
				facts["subscription_id"] = billing.SubscriptionID(*payment.SubscriptionID).String()
				action += fmt.Sprintf(" Fix the payment method for subscription %s.", billing.SubscriptionID(*payment.SubscriptionID))
			}
			raw, err := json.Marshal(facts)
			if err != nil {
				return err
			}
			if _, err := d.Gen(ctx).UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: in.MerchantID, FindingType: SaleCardNotSavedFinding, SubjectKey: in.ID.String(), Severity: "high", Status: "requires_review", RecommendedAction: &action, Evidence: raw}); err != nil {
				return err
			}
			// The receipt already prevents another charge. Keep this intent open
			// for card conversion while committing the invoice's paid access.
			return nil
		}
		if _, err := d.Gen(ctx).ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: in.MerchantID, FindingType: SaleCardNotSavedFinding, SubjectKey: in.ID.String()}); err != nil {
			return err
		}
		if success && evidence["answer_check"] == "pending" {
			answerPending = true
			return nil
		}
		raw, err := json.Marshal(evidence)
		if err != nil {
			return err
		}
		reason := outcome.Reason
		n, err := d.Gen(ctx).CompleteSaleOutcome(ctx, gen.CompleteSaleOutcomeParams{MerchantID: in.MerchantID, ID: in.ID, Status: status, Evidence: raw, Reason: &reason, Now: now})
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("sale terminal outcome did not commit")
		}
		outcome.Evidence = saleResultEvidence(evidence)
		return nil
	})
	if err != nil {
		return intents.Ambiguous("sale receipt retained; local completion pending: " + err.Error())
	}
	if storageErr != nil {
		return intents.Ambiguous("invoice paid; card storage pending: " + storageErr.Error())
	}
	if answerPending {
		return intents.Ambiguous("invoice paid from NMI's approved answer; NMI's record of the sale is checked next")
	}
	if saved != nil && saved.Custodian == models.CustodianBasisTheory {
		h.provisionNetworkToken(ctx, in, p, saved)
	}
	return outcome
}

// newCardVault is a new NMI card's vault details.
func newCardVault(b *payments.NewCardBilling) *nmi.CreateCustomerVaultData {
	out := &nmi.CreateCustomerVaultData{}
	if b != nil {
		out.FirstName, out.LastName, out.Address1, out.Address2, out.City = b.FirstName, b.LastName, b.Address1, b.Address2, b.City
		out.State, out.Zip, out.Country, out.Phone, out.Email = b.State, b.Zip, b.Country, b.Phone, b.Email
	}
	return out
}

// nmiSaleDeclineEvidence is a sale's refusal as NMI's order search shows it.
func nmiSaleDeclineEvidence(order nmi.OrderAttempts) map[string]any {
	if nmi.IsSaleRefusalCode(order.DeclineCode) {
		return map[string]any{"request_refused": true, "gateway_refused": true, "response_code": order.DeclineCode, "localization_id": decline.NMILocalizationID(order.DeclineCode)}
	}
	return map[string]any{"declined": true, "response_code": order.DeclineCode, "localization_id": decline.NMILocalizationID(order.DeclineCode), "decline_transaction_id": order.DeclineTransactionID, "card_brand": order.DeclineCardBrand, "card_last4": order.DeclineCardLast4}
}

// The persisted row retains custody. Runner diagnostics/pruning receive only
// the result projection, never a caller-writable copy of reserved receipt keys.
func saleResultEvidence(evidence map[string]any) map[string]any {
	out := make(map[string]any, len(evidence))
	for key, value := range evidence {
		if key != "qualified_receipt" && key != "qualified_enrollment" && key != "qualified_initial_refusal" && key != "account_requalifications" {
			out[key] = value
		}
	}
	return out
}

// recordSaleAttempt records the sale's answer in its completion transaction:
// its target is the invoice it pays; method is the card charged, nil for a
// new card that was not saved.
func recordSaleAttempt(ctx context.Context, d *db.DB, in gen.BillingProviderIntent, p payments.NMISalePayload, customer uuid.UUID, method *uuid.UUID, a attempts.Attempt, at time.Time) error {
	a.MerchantID, a.CustomerID, a.PSPID, a.Rail = in.MerchantID, customer, *in.PspID, in.Rail
	a.Kind, a.At, a.Target, a.Step = attempts.Initial, at, p.InvoiceID.String(), "charge"
	a.InvoiceID, a.NewCard = &p.InvoiceID, p.NewCard
	a.Amount, a.Currency, a.PaymentMethodID, a.ProviderIntentID = p.Amount, p.Currency, method, &in.ID
	a.TokenType = saleTokenType(p)
	a.Sent = p.Instrument.Mandate
	return attempts.Record(ctx, d.Gen(ctx), a)
}

// saleTokenType is the credential form a sale presents: the PSP's own stored
// card, or a custodian-held card through its proxy.
func saleTokenType(p payments.NMISalePayload) string {
	if p.Instrument.CustodianHeld() {
		return payments.DefaultTokenType("nmi", p.Instrument.Custodian)
	}
	return charge.TokenTypePSPToken
}
