package intents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const qualifiedReceiptKey = "qualified_receipt"

// CollectedReceipt is provider evidence qualified against the accepted operation.
// Its zero value is invalid; no caller can construct one from a transaction ID
// or a boolean. Load revalidates every field against the same canonical payload.
type CollectedReceipt struct{ data collectedReceipt }

// ReceiptBinding binds retained provider evidence to one accepted operation.
type ReceiptBinding = receiptBinding

// CollectionBinding returns the canonical binding for an accepted collection
// or rebill operation.
func CollectionBinding(in gen.BillingAction) (ReceiptBinding, error) {
	return collectionBinding(in)
}

type receiptBinding struct {
	OperationID   uuid.UUID `json:"operation_id"`
	MerchantID    uuid.UUID `json:"merchant_id"`
	PSPID         uuid.UUID `json:"psp_id"`
	Kind          string    `json:"kind"`
	PayloadSHA256 string    `json:"payload_sha256"`
}
type collectedReceipt struct {
	Version      int                            `json:"version"`
	Family       string                         `json:"family"`
	Binding      receiptBinding                 `json:"binding"`
	NMI          *rails.SaleEvidence            `json:"nmi,omitempty"`
	Stripe       *rails.StripeCollectionReceipt `json:"stripe,omitempty"`
	StripeEngine *rails.EngineReceipt           `json:"stripe_engine,omitempty"`
	StripeSetup  *rails.EngineSetupReceipt      `json:"stripe_setup,omitempty"`
}

// Each kind decodes its own accepted payload. These private expected fields
// are never an API that a caller can supply alongside a fabricated receipt.
type collectedTerms struct {
	Rail                string
	Currency            string
	AmountMinor         moneyutil.Cents
	Instrument          payments.FrozenInstrument
	ProviderCustomerRef string
	OrderReference      string
	// NewVault: an NMI token sale that saves its card names the vault it
	// made; NoVault: one that saves nothing names none.
	NewVault, NoVault bool
	// ZeroVerify: a $0 recurring card verification establishing a recurring
	// payment method without moving money.
	ZeroVerify bool
}

func decodeCollectedTerms(in gen.BillingAction) (collectedTerms, error) {
	switch in.IntentType {
	case payments.TypeCardSale:
		p, err := payments.DecodeNMISalePayload(in)
		if err != nil {
			return collectedTerms{}, err
		}
		minor, err := moneyutil.NativeToRailMinorExact(p.Currency, p.Amount)
		// A custodian's token reaches the gateway through its proxy: no vault.
		newDirectOrToken := (p.Token != "" || p.DirectCard) && !p.Instrument.Proxied()
		return collectedTerms{Rail: in.Rail, Currency: p.Currency, AmountMinor: minor, Instrument: p.Instrument, ProviderCustomerRef: p.Instrument.RailCustomerRef,
			OrderReference: payments.NMISaleOrderReference(in.ID, p.E2ERunID), NewVault: newDirectOrToken && !p.PurchaseScoped, NoVault: newDirectOrToken && p.PurchaseScoped, ZeroVerify: p.ZeroVerify()}, err

	case TypeInvoiceCollection:
		p, err := DecodeInvoiceCollectionPayload(in)
		return collectedTerms{Rail: p.Rail, Currency: p.Currency, AmountMinor: p.AmountMinor, Instrument: p.Instrument, ProviderCustomerRef: p.ProviderCustomerRef, OrderReference: in.ID.String()}, err
	case subscriptions.TypeInitialMembership:
		p, err := subscriptions.DecodeInitialMembershipPayload(in)
		if err != nil {
			return collectedTerms{}, err
		}
		minor, err := moneyutil.NativeToRailMinorExact(p.Terms.Currency, p.Terms.Amount)
		return collectedTerms{Rail: in.Rail, Currency: p.Terms.Currency, AmountMinor: minor, Instrument: p.Instrument, ProviderCustomerRef: p.Instrument.RailCustomerRef, OrderReference: payments.NMISaleOrderReference(in.ID, p.E2ERunID)}, err
	case subscriptions.TypeTierChange:
		p, err := subscriptions.DecodeNMIUpgradePayload(in)
		if err != nil {
			return collectedTerms{}, err
		}
		minor, err := moneyutil.NativeToRailMinorExact(p.Currency, p.ProrationAmount)
		return collectedTerms{Rail: "nmi", Currency: p.Currency, AmountMinor: minor, Instrument: p.Instrument, OrderReference: in.ID.String()}, err
	case subscriptions.TypeSubscriptionCollection:
		p, err := subscriptions.DecodeSubscriptionCollectionPayload(in)
		return collectedTerms{Rail: in.Rail, Currency: p.Renewal.Currency, AmountMinor: p.AmountMinor, Instrument: p.Instrument, ProviderCustomerRef: p.Instrument.RailCustomerRef, OrderReference: p.OrderReference}, err
	case subscriptions.TypeManualRebill:
		p, err := subscriptions.DecodeManualRebillPayload(in)
		return collectedTerms{Rail: p.Rail, Currency: p.Renewal.Currency, AmountMinor: p.AmountMinor, Instrument: p.Instrument, OrderReference: p.OrderReference}, err
	default:
		return collectedTerms{}, errors.New("operation kind has no collected-receipt contract")
	}
}

func collectionBinding(in gen.BillingAction) (receiptBinding, error) {
	if _, err := decodeCollectedTerms(in); err != nil {
		return receiptBinding{}, err
	}
	d := json.NewDecoder(bytes.NewReader(in.Payload))
	d.UseNumber()
	var payload any
	if err := d.Decode(&payload); err != nil {
		return receiptBinding{}, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return receiptBinding{}, errors.New("operation payload has trailing data")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return receiptBinding{}, err
	}
	digest := sha256.Sum256(raw)
	return receiptBinding{in.ID, in.MerchantID, *in.PspID, in.IntentType, hex.EncodeToString(digest[:])}, nil
}

func intentPSPTarget(in gen.BillingAction) (rails.PSPTarget, error) {
	if in.PspID == nil || *in.PspID == uuid.Nil {
		return rails.PSPTarget{}, errors.New("operation has no accepted provider account")
	}
	return rails.PSPTarget{
		MerchantID: billing.MerchantID(in.MerchantID),
		ID:         *in.PspID,
		Rail:       models.Rail(in.Rail),
	}, nil
}

// QualifyNMICollectionReceipt binds evidence from the accepted account to the
// immutable operation terms.
func QualifyNMICollectionReceipt(in gen.BillingAction, facts rails.SaleEvidence) (CollectedReceipt, error) {
	binding, err := collectionBinding(in)
	if err != nil {
		return CollectedReceipt{}, err
	}
	receipt := CollectedReceipt{collectedReceipt{Version: 1, Family: "collected_payment", Binding: binding, NMI: &facts}}
	return receipt, receipt.Validate(in)
}

// ReadNMICollectionReceipt resolves the accepted PSP through the rail registry
// and reads the actual order match and exact transaction from that account.
// Terms are never caller inputs.
func ReadNMICollectionReceipt(ctx context.Context, in gen.BillingAction, railReg *rails.Registry, reference string) (CollectedReceipt, bool, error) {
	binding, err := collectionBinding(in)
	if err != nil {
		return CollectedReceipt{}, false, err
	}
	p, _ := decodeCollectedTerms(in)
	if p.Rail == "stripe" {
		return CollectedReceipt{}, false, errors.New("Stripe operation cannot accept an NMI receipt")
	}
	target, err := intentPSPTarget(in)
	if err != nil {
		return CollectedReceipt{}, false, err
	}
	checkout, ok := rails.As[rails.CardCheckoutAdapter](railReg, target.Rail)
	if !ok {
		return CollectedReceipt{}, false, errors.New("card checkout adapter is not configured")
	}
	query := rails.CollectionReceiptQuery{
		OrderReference:  p.OrderReference,
		Reference:       reference,
		CustomerRef:     p.Instrument.RailCustomerRef,
		MethodRef:       p.Instrument.RailMethodRef,
		EngineRecurring: engineCollectionOperation(in) && !p.Instrument.Proxied(),
		Proxied:         p.Instrument.Proxied(),
	}
	facts, found, err := checkout.ReadCardSaleReceipt(ctx, target, query)
	if err != nil || !found {
		return CollectedReceipt{}, found, err
	}
	receipt := CollectedReceipt{collectedReceipt{Version: 1, Family: "collected_payment", Binding: binding, NMI: &facts}}
	return receipt, true, receipt.Validate(in)
}

// ReadStripeCollectionReceipt resolves the accepted Stripe account through the
// rail registry and reads back the collected invoice receipt. It never accepts
// caller-supplied amount/customer terms or a boolean settled verdict.
func ReadStripeCollectionReceipt(ctx context.Context, in gen.BillingAction, railReg *rails.Registry, reference string) (CollectedReceipt, bool, error) {
	binding, err := collectionBinding(in)
	if err != nil {
		return CollectedReceipt{}, false, err
	}
	p, _ := decodeCollectedTerms(in)
	if p.Rail != "stripe" {
		return CollectedReceipt{}, false, errors.New("Stripe receipt reader does not match accepted provider account")
	}
	target, err := intentPSPTarget(in)
	if err != nil {
		return CollectedReceipt{}, false, err
	}
	provider, ok := rails.As[rails.CollectionAdapterProvider](railReg, models.RailStripe)
	if !ok {
		return CollectedReceipt{}, false, errors.New("Stripe collection adapter is not configured")
	}
	read, found, err := provider.ReadCollectionReceipt(ctx, target, rails.CollectionReceiptQuery{Reference: reference})
	if err != nil || !found || read.Stripe == nil {
		return CollectedReceipt{}, found, err
	}
	receipt := CollectedReceipt{collectedReceipt{Version: 1, Family: "collected_payment", Binding: binding, Stripe: read.Stripe}}
	return receipt, true, receipt.Validate(in)
}

func (r CollectedReceipt) Validate(in gen.BillingAction) error {
	binding, err := collectionBinding(in)
	if err != nil {
		return err
	}
	if r.data.Version != 1 || r.data.Family != "collected_payment" || r.data.Binding != binding {
		return errors.New("qualified collection receipt is not bound to this accepted operation")
	}
	p, _ := decodeCollectedTerms(in)
	if p.Rail == "stripe" {
		if in.IntentType == payments.TypeCardSale && p.ZeroVerify {
			if r.data.StripeSetup == nil || r.data.StripeEngine != nil || r.data.Stripe != nil || r.data.NMI != nil {
				return errors.New("qualified setup receipt has wrong provider family")
			}
			setupParams, proxied, err := StripeSetupParams(in)
			if err != nil {
				return err
			}
			return r.data.StripeSetup.Matches(setupParams, proxied)
		}
		if in.IntentType == subscriptions.TypeInitialMembership || in.IntentType == subscriptions.TypeSubscriptionCollection || in.IntentType == payments.TypeCardSale || (in.IntentType == TypeInvoiceCollection && r.data.StripeEngine != nil) {
			if r.data.StripeEngine == nil || r.data.StripeSetup != nil || r.data.Stripe != nil || r.data.NMI != nil {
				return errors.New("qualified engine receipt has wrong provider family")
			}
			params, err := StripeEngineParams(in)
			if err != nil {
				return err
			}
			return r.data.StripeEngine.Matches(params)
		}
		if r.data.Stripe == nil || r.data.NMI != nil || r.data.StripeEngine != nil || r.data.StripeSetup != nil {
			return errors.New("qualified collection receipt has wrong provider family")
		}
		facts := r.data.Stripe
		if err := facts.MatchesOperation(in.ID.String(), p.AmountMinor, p.Currency); err != nil {
			return err
		}
		if facts.ChargeID == "" || !facts.ChargePaid || !facts.ChargeCaptured || facts.ChargeStatus != "succeeded" || facts.ChargedAmount != int64(p.AmountMinor) || facts.ChargeCurrency != p.Currency || facts.ChargeCustomerID != p.ProviderCustomerRef {
			return errors.New("Stripe captured charge does not match frozen collection")
		}
		if facts.ChargePaymentIntentID != facts.PaymentIntentID || facts.ChargeInvoiceID != facts.InvoiceID {
			return errors.New("captured Stripe charge is not linked to this collection's Stripe invoice")
		}
		if facts.InvoiceID == "" || facts.CustomerID != p.ProviderCustomerRef || facts.PaymentMethodID != p.Instrument.RailMethodRef {
			return errors.New("Stripe receipt does not match frozen customer and payment method")
		}
	} else {
		if r.data.NMI == nil || r.data.Stripe != nil || r.data.StripeEngine != nil || r.data.StripeSetup != nil {
			return errors.New("qualified collection receipt has wrong provider family")
		}
		facts := r.data.NMI
		if facts.FromAnswer && (in.IntentType != payments.TypeCardSale || p.Instrument.Proxied()) {
			return fmt.Errorf("%w: a sale answer only qualifies for a direct card sale", rails.ErrReceiptMismatch)
		}
		if engineCollectionOperation(in) && !p.Instrument.Proxied() && (facts.VaultBillingID == "" || facts.VaultBillingID != p.Instrument.RailMethodRef) {
			return fmt.Errorf("%w: sale does not match frozen billing entry", rails.ErrReceiptMismatch)
		}

		if facts.TransactionID == "" || facts.OrderReference != p.OrderReference || !facts.Approved || facts.Amount != p.AmountMinor || !strings.EqualFold(facts.Currency, p.Currency) {
			return fmt.Errorf("%w: sale does not match frozen operation", rails.ErrReceiptMismatch)
		}
		switch {
		case p.NewVault:
			if facts.CustomerVaultID == "" {
				return fmt.Errorf("%w: the sale saved no card", rails.ErrReceiptMismatch)
			}
		case p.NoVault:
			if facts.CustomerVaultID != "" {
				return fmt.Errorf("%w: a purchase-scoped sale saved its card", rails.ErrReceiptMismatch)
			}
		case !p.Instrument.Proxied() && (p.Instrument.RailCustomerRef == "" || facts.CustomerVaultID != p.Instrument.RailCustomerRef):
			return fmt.Errorf("%w: sale does not match frozen vault", rails.ErrReceiptMismatch)
		}
	}
	return nil
}

// FromAnswer reports whether NMI's sale answer supplied the receipt.
func (r CollectedReceipt) FromAnswer() bool {
	return r.data.NMI != nil && r.data.NMI.FromAnswer
}

// NMICard is the reported brand and last four of the card an NMI sale charged.
func (r CollectedReceipt) NMICard() models.Card {
	if r.data.NMI == nil {
		return models.Card{}
	}
	return models.ParseCard(r.data.NMI.CardBrand, r.data.NMI.CardLast4, "")
}

// NMICustomerVaultID is the vault an NMI sale charged, or created.
func (r CollectedReceipt) NMICustomerVaultID() string {
	if r.data.NMI != nil {
		return r.data.NMI.CustomerVaultID
	}
	return ""
}

func (r CollectedReceipt) TransactionID() string {
	if r.data.StripeSetup != nil {
		return r.data.StripeSetup.SetupIntentID
	}
	if r.data.StripeEngine != nil {
		return r.data.StripeEngine.ChargeID
	}
	if r.data.NMI != nil {
		return r.data.NMI.TransactionID
	}
	if s := r.data.Stripe; s != nil {
		return s.ChargeID
	}
	return ""
}
func (r CollectedReceipt) ExternalInvoiceID() string {
	if r.data.Stripe != nil {
		return r.data.Stripe.InvoiceID
	}
	return ""
}

// NetworkTransactionID returns the scheme network transaction ID (Visa TID,
// Mastercard Trace ID) reported by the gateway on this receipt, if any.
func (r CollectedReceipt) NetworkTransactionID() string {
	if r.data.StripeEngine != nil && r.data.StripeEngine.NetworkTransactionID != "" {
		return r.data.StripeEngine.NetworkTransactionID
	}
	if r.data.NMI != nil && r.data.NMI.NetworkTransactionID != "" {
		return r.data.NMI.NetworkTransactionID
	}
	return ""
}

// WithNetworkTransactionID returns a copy of r carrying ntid when the receipt
// does not already hold one (for example, NMI returns network_transaction_id on
// the Direct Post reply but omits it from the Query API XML readback).
func (r CollectedReceipt) WithNetworkTransactionID(ntid string) CollectedReceipt {
	ntid = strings.TrimSpace(ntid)
	if ntid == "" || r.NetworkTransactionID() != "" {
		return r
	}
	if r.data.NMI != nil {
		nmiCopy := *r.data.NMI
		nmiCopy.NetworkTransactionID = ntid
		r.data.NMI = &nmiCopy
	}
	return r
}

func LoadCollectedReceipt(in gen.BillingAction) (CollectedReceipt, bool, error) {
	var evidence map[string]json.RawMessage
	if len(in.ResultEvidence) == 0 {
		return CollectedReceipt{}, false, nil
	}
	if err := json.Unmarshal(in.ResultEvidence, &evidence); err != nil {
		return CollectedReceipt{}, false, err
	}
	raw, ok := evidence[qualifiedReceiptKey]
	if !ok {
		return CollectedReceipt{}, false, nil
	}
	var r CollectedReceipt
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&r.data); err != nil {
		return r, true, err
	}
	if err := r.Validate(in); err != nil {
		return r, true, err
	}
	// A receipt is not usable custody when the same operation also claims
	// definitive refusal/nonexecution (a contradictory row).
	if _, exists := evidence[qualifiedInitialRefusalKey]; exists {
		return r, true, errors.New("collected receipt contradicts retained initial refusal")
	}
	if _, exists := evidence[stripeRecurringDeclineKey]; exists {
		return r, true, errors.New("collected receipt contradicts retained Stripe refusal")
	}
	if _, exists := evidence[rebillDeclineKey]; exists {
		return r, true, errors.New("collected receipt contradicts retained decline")
	}
	if _, exists := evidence[qualifiedCollectionNonexecutionKey]; exists {
		return r, true, errors.New("collected receipt contradicts retained nonexecution")
	}
	if in.Status == StatusSucceeded && (in.IntentType == subscriptions.TypeManualRebill || in.IntentType == subscriptions.TypeSubscriptionCollection) {
		var transaction string
		if err := json.Unmarshal(evidence["transaction_id"], &transaction); err != nil || transaction != r.TransactionID() {
			return r, true, errors.New("collected payment projection contradicts retained receipt")
		}
	}
	return r, true, nil
}

// RetainCollectedReceipt commits custody before local effects. A transaction-
// bound store is refused: a receipt rolled back with failed local settlement
// would leave the next worker dependent on another provider read.
func (s *Store) RetainCollectedReceipt(ctx context.Context, in gen.BillingAction, receipt CollectedReceipt) (CollectedReceipt, error) {
	if err := receipt.Validate(in); err != nil {
		return CollectedReceipt{}, err
	}
	current, err := s.retainQualifiedEvidence(ctx, in, qualifiedReceiptKey, receipt.data)
	if err != nil {
		return CollectedReceipt{}, err
	}
	loaded, found, err := LoadCollectedReceipt(current)
	if err != nil {
		return CollectedReceipt{}, err
	}
	if !found {
		return CollectedReceipt{}, errors.New("receipt custody disappeared before settlement")
	}
	return loaded, loaded.Validate(in)
}

// retainQualifiedEvidence is the single durable writer for sealed payment and
// enrollment receipts. Only their typed entry points call it, after validation.
// It never shares the domain transaction and never overwrites a different proof.
func (s *Store) retainQualifiedEvidence(ctx context.Context, in gen.BillingAction, key string, proof any) (gen.BillingAction, error) {
	return s.retainClaimedEvidence(ctx, in, key, proof, nil)
}

// retainClaimedEvidence is retainQualifiedEvidence that, with a claim token,
// seals only while that claim still holds the operation.
func (s *Store) retainClaimedEvidence(ctx context.Context, in gen.BillingAction, key string, proof any, claim *int32) (gen.BillingAction, error) {
	var empty gen.BillingAction
	if s == nil || s.db == nil || s.db.Pool() == nil {
		return empty, errors.New("receipt custody requires the base database, outside a transaction")
	}
	raw, err := json.Marshal(proof)
	if err != nil {
		return empty, err
	}
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	result, err := s.db.Gen(ctx).RetainActionQualifiedEvidence(ctx, gen.RetainActionQualifiedEvidenceParams{ID: in.ID, MerchantID: in.MerchantID, PspID: *in.PspID, IntentType: in.IntentType, Payload: in.Payload, EvidenceKey: key, Receipt: raw, ClaimToken: claim})
	if err != nil {
		return empty, err
	}
	current, err := s.Get(ctx, in.ID)
	if err != nil {
		return empty, err
	}
	if result != 1 && current.Status != StatusSucceeded {
		return empty, errors.New("receipt custody refused stale, terminal, changed or conflicting operation")
	}
	var evidence map[string]json.RawMessage
	if err := json.Unmarshal(current.ResultEvidence, &evidence); err != nil {
		return empty, err
	}
	// PostgreSQL JSONB changes whitespace/key ordering. Compare canonical JSON
	// with UseNumber so a large integer cannot round during the custody check.
	want, err := canonicalReceiptJSON(raw)
	if err != nil {
		return empty, err
	}
	have, err := canonicalReceiptJSON(evidence[key])
	if err != nil || !bytes.Equal(want, have) {
		return empty, errors.New("retained receipt differs from the qualified proof")
	}
	return current, nil
}

func canonicalReceiptJSON(raw []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("receipt JSON has trailing data")
	}
	return json.Marshal(value)
}

const collectionCandidateKey = "collection_candidate"

type CollectionCandidate struct {
	TransactionID     string `json:"transaction_id"`
	ExternalInvoiceID string `json:"external_invoice_id,omitempty"`
}

// RetainCollectionCandidate preserves a possible provider object, not proof of
// payment. Replaying it always performs qualification before any local effect.
func (s *Store) RetainCollectionCandidate(ctx context.Context, in gen.BillingAction, candidate CollectionCandidate) error {
	if _, err := collectionBinding(in); err != nil {
		return err
	}
	if candidate.TransactionID == "" {
		return errors.New("collection candidate requires a provider reference")
	}
	if s == nil || s.db == nil || s.db.Pool() == nil {
		return errors.New("candidate custody requires the base database")
	}
	token, err := ClaimTokenForRow(ctx, in)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(candidate)
	if err != nil {
		return err
	}
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	result, err := s.db.Gen(ctx).RetainActionCollectionCandidate(ctx, gen.RetainActionCollectionCandidateParams{ID: in.ID, MerchantID: in.MerchantID, PspID: *in.PspID, IntentType: in.IntentType, Payload: in.Payload, ClaimToken: token, Candidate: raw})
	if err != nil {
		return err
	}
	if result != 1 {
		return fmt.Errorf("candidate custody refused stale or conflicting operation: %w", ErrClaimLost)
	}
	return nil
}

func LoadCollectionCandidate(in gen.BillingAction) (CollectionCandidate, bool, error) {
	var evidence map[string]json.RawMessage
	if len(in.ResultEvidence) == 0 {
		return CollectionCandidate{}, false, nil
	}
	if err := json.Unmarshal(in.ResultEvidence, &evidence); err != nil {
		return CollectionCandidate{}, false, err
	}
	raw, ok := evidence[collectionCandidateKey]
	if !ok {
		return CollectionCandidate{}, false, nil
	}
	var candidate CollectionCandidate
	if err := json.Unmarshal(raw, &candidate); err != nil {
		return candidate, true, err
	}
	if candidate.TransactionID == "" {
		return candidate, true, errors.New("stored collection candidate has no reference")
	}
	return candidate, true, nil
}

func refuseCustodyKeys(evidence map[string]any) error {
	for _, key := range []string{qualifiedInitialRefusalKey, qualifiedCollectionNonexecutionKey, qualifiedReceiptKey, collectionCandidateKey, rebillPreparationKey, rebillDeclineKey, stripeRecurringDeclineKey, resendArmedKey, SubmittedDBAtKey, "account_requalifications"} {
		if _, ok := evidence[key]; ok {
			return fmt.Errorf("%s is reserved for immutable provider evidence custody", key)
		}
	}
	return nil
}

func engineCollectionOperation(in gen.BillingAction) bool {
	if in.IntentType == subscriptions.TypeSubscriptionCollection {
		return true
	}
	if in.IntentType == subscriptions.TypeInitialMembership {
		p, err := subscriptions.DecodeInitialMembershipPayload(in)
		return err == nil && p.Terms.CollectionPolicy == "engine"
	}
	return false
}
