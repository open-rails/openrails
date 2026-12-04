package intents

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/destructive"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/shared/timeutil"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
)

// NMI payment-method removal records an explicit NMI customer-vault delete
// under TypeMethodDelete (rail="nmi") and executes it inline. An ambiguous
// response can be verified during that request or a later manual retry;
// workers never execute this operation. An absent target only confirms an
// attempted removal under the same credential that read the target before
// sending it; otherwise an operator resolves it with the card's vault id
// (resolveAbsent).
//
// OpenRails never deletes a stored payment method on its own: not on expiry,
// a stolen card or cancellation. The only producer is
// PaymentMethodDeleteThrough, reached from the customer's or staff's
// payment-method DELETE route after an ownership check. A dead subscription
// wants TypeProviderCancel (rail=nmi), which cancels the rail schedule and leaves
// the instrument alone.
//
// The only other remote-vault deletes remove a vault no card refers to: one
// a refused sale left, or a card vault no saved card names (TypeNMIVaultDiscard).

const (
	nmiCardDeleteCredentialProof  = "nmi_card_delete_credential_proof"
	nmiDeleteOriginalVaultMissing = "NMI did not find the card before removal; the original vault could not be confirmed"
	nmiDeleteCredentialUnproven   = "NMI did not find the card, but the removal credential could not be confirmed"
	nmiDeleteCredentialRejected   = "NMI rejected the credential for the accepted card removal"
)

// NMIPaymentMethodDeletePayload freezes the owned target and deletion scope.
// Recovery re-reads the card its admission ended before verifying this exact target.
type NMIPaymentMethodDeletePayload struct {
	BillingEntryOnly bool      `json:"billing_entry_only"`
	UserID           string    `json:"user_id"`
	PaymentMethodID  uuid.UUID `json:"payment_method_id"`
	RailCustomerRef  string    `json:"rail_customer_ref,omitempty"`
	RailMethodRef    string    `json:"rail_method_ref,omitempty"`
}

// nmiMethodDeleteAdapter verifies the accepted native-vault target,
// keeps the card its admission ended through uncertainty, and commits erasure with
// the terminal receipt. Live subscriptions and unresolved operations block
// admission and execution; a missing local row cannot prove remote erasure.
type nmiMethodDeleteAdapter struct {
	DB      *db.DB
	Methods *paymentmethods.RailPaymentMethodService
	Clock   clockwork.Clock
}

func newNMIMethodDeleteAdapter(d *db.DB, rails *paymentmethods.RailPaymentMethodService, clock clockwork.Clock) *nmiMethodDeleteAdapter {
	return &nmiMethodDeleteAdapter{DB: d, Methods: rails, Clock: timeutil.FirstClock(clock)}
}

func (*nmiMethodDeleteAdapter) Rails() []string { return []string{string(models.RailNMI)} }

func decodeNMIVaultDeletePayload(intent gen.BillingProviderIntent) (NMIPaymentMethodDeletePayload, error) {
	var p NMIPaymentMethodDeletePayload
	if len(intent.Payload) == 0 {
		return p, errors.New("nmi vault delete intent has no payload")
	}
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return p, fmt.Errorf("decode nmi vault delete payload: %w", err)
	}
	if p.PaymentMethodID == uuid.Nil || p.BillingEntryOnly && p.RailMethodRef == "" {
		return p, errors.New("nmi vault delete payload is incomplete")
	}
	return p, nil
}

// Accepted deletion remains pending if an external observation makes the
// method live again. Keep the operation until use resolves; never strand an
// ended card behind a superseded operation. Missing rows retain target refs.
func (h *nmiMethodDeleteAdapter) CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error) {
	p, err := decodeNMIVaultDeletePayload(intent)
	if err != nil {
		return StillRelevant(), nil // Execute reports the terminal payload error
	}
	_, err = h.loadPaymentMethod(ctx, intent, p)
	return StillRelevant(), err
}

func (h *nmiMethodDeleteAdapter) Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	p, err := decodeNMIVaultDeletePayload(intent)
	if err != nil {
		return parkedBeforeEffect(err.Error())
	}
	pm, err := h.loadPaymentMethod(ctx, intent, p)
	if err != nil {
		return Retryable("load payment method: " + err.Error())
	}
	if h.Methods == nil {
		return parkedBeforeEffect("rail client resolver not wired")
	}
	client, err := h.Methods.ResolveClientForPaymentMethod(ctx, pm)
	if err != nil {
		return beforeEffect(ParkedOn(fmt.Sprintf("nmi client not configured for provider %q: %v", intent.Rail, err), err))
	}
	if client.ReadOnly {
		return parkedBeforeEffect("nmi client is read-only (readonly write posture)")
	}

	vaultID := strings.TrimSpace(pm.RailCustomerRef)
	if vaultID == "" {
		// Nothing exists remotely; finalize locally.
		return h.complete(ctx, intent, p, map[string]any{"no_rail_customer_ref": true})
	}

	shared := p.BillingEntryOnly
	if shared && strings.TrimSpace(pm.RailMethodRef) == "" {
		// Cannot identify which billing entry is this card: refuse rather than
		// destroy its siblings in the shared vault.
		return parkedBeforeEffect(fmt.Sprintf("vault %s is shared by other stored payment methods and this row carries no billing id to scope the delete", vaultID))
	}

	customer, present, err := h.vaultCustomer(ctx, client, vaultID)
	if err != nil {
		if errors.Is(err, nmi.ErrCredentialsRejected) {
			return Retryable(nmiDeleteCredentialRejected)
		}
		return Retryable("provider read before delete failed: " + err.Error())
	}
	if !present || shared && !billingEntryPresent(customer, pm.RailMethodRef) {
		// An NMI key for another account may also see no such target.
		return Retryable(nmiDeleteOriginalVaultMissing)
	}

	// Local aliases alone cannot authorize erasing provider-only addresses.
	// NMI's whole-customer DELETE removes every billing/shipping entry.
	if !shared && !wholeVaultQualified(customer, pm.RailMethodRef) {
		return parkedBeforeEffect("native vault contains unqualified billing entries; whole-vault deletion refused")
	}
	ctx, err = startProtectedEffect(ctx, h.DB, intent, h.Clock)
	if err != nil {
		return parkedBeforeEffect(err.Error())
	}
	store := NewStore(h.DB)
	if err := store.RequireClaim(ctx, intent.ID); err != nil {
		return parkedBeforeEffect("check NMI card removal claim: " + err.Error())
	}
	if err := store.RecordProgress(ctx, intent.ID, map[string]any{nmiCardDeleteCredentialProof: nmiDeleteCredentialProof(intent, client)}); err != nil {
		return parkedBeforeEffect("record NMI card removal proof: " + err.Error())
	}
	if shared {
		err = client.DeleteCustomerBillingEntry(ctx, vaultID, pm.RailMethodRef)
	} else {
		err = client.DeleteCustomerVault(ctx, nmi.DeleteCustomerVaultData{CustomerVaultID: vaultID})
	}
	if err != nil {
		switch {
		case errors.Is(err, nmi.ErrProviderReadOnly):
			return parkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
		case errors.Is(err, nmi.ErrCredentialsRejected):
			return Retryable(nmiDeleteCredentialRejected)
		case errors.Is(err, nmi.ErrV5NotFound), nmi.IsTransportAmbiguous(err):
			// A 404 on the write still needs a read of the exact target.
			return Ambiguous("vault delete outcome unknown: " + err.Error())
		default:
			// Parsed clean rejection: the delete definitely did not execute.
			return Retryable("vault delete rejected cleanly: " + err.Error())
		}
	}

	evidence := map[string]any{"deleted": true, "vault_id": vaultID}
	if shared {
		evidence["scoped_to_billing_entry"] = pm.RailMethodRef
	}
	return h.complete(ctx, intent, p, evidence)
}

// Verify resolves an ambiguous delete using the exact provider target. Only
// the credential that saw the card before this attempt can confirm absence.
func (h *nmiMethodDeleteAdapter) Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	p, err := decodeNMIVaultDeletePayload(intent)
	if err != nil {
		return Parked(err.Error())
	}
	pm, err := h.loadPaymentMethod(ctx, intent, p)
	if err != nil {
		return Ambiguous("load payment method: " + err.Error())
	}
	if h.Methods == nil {
		return Ambiguous("vault client resolver not wired; cannot verify")
	}
	client, err := h.Methods.ResolveClientForPaymentMethod(ctx, pm)
	if err != nil {
		return Ambiguous(fmt.Sprintf("nmi client not configured for provider %q; cannot verify", intent.Rail))
	}
	vaultID := strings.TrimSpace(pm.RailCustomerRef)
	if vaultID == "" {
		return h.complete(ctx, intent, p, map[string]any{"no_rail_customer_ref": true})
	}
	shared := p.BillingEntryOnly
	customer, present, err := h.vaultCustomer(ctx, client, vaultID)
	if err != nil {
		if errors.Is(err, nmi.ErrCredentialsRejected) {
			return Ambiguous(nmiDeleteCredentialRejected)
		}
		return Ambiguous("provider read failed: " + err.Error())
	}
	if present && (!shared || billingEntryPresent(customer, pm.RailMethodRef)) {
		return Retryable("vault still present at provider; delete verified not executed")
	}
	if !hmac.Equal([]byte(EvidenceString(intent, nmiCardDeleteCredentialProof)), []byte(nmiDeleteCredentialProof(intent, client))) {
		return Ambiguous(nmiDeleteCredentialUnproven)
	}
	if present {
		return h.complete(ctx, intent, p, map[string]any{"verified_entry_absent": true, "vault_id": vaultID, "billing_id": pm.RailMethodRef})
	}
	return h.complete(ctx, intent, p, map[string]any{"verified_absent": true, "vault_id": vaultID})
}

var (
	_ MethodDeleteAdapter = (*nmiMethodDeleteAdapter)(nil)
	_ OperatorResolver    = (*nmiMethodDeleteAdapter)(nil)
	_ UnsentResolver      = (*nmiMethodDeleteAdapter)(nil)
)

// Resolve closes a removal whose absence no read can prove: the key changed
// within the account while it awaited verification (resolveAbsent).
func (h *nmiMethodDeleteAdapter) Resolve(ctx context.Context, intent gen.BillingProviderIntent, resolution Resolution) (Outcome, error) {
	return h.resolveAbsent(ctx, intent, resolution)
}

// ResolveUnsent closes a removal whose card NMI no longer holds before any
// delete: deleted at NMI, or an imported vault that is gone (resolveAbsent).
func (h *nmiMethodDeleteAdapter) ResolveUnsent(ctx context.Context, intent gen.BillingProviderIntent, resolution Resolution) (Outcome, error) {
	return h.resolveAbsent(ctx, intent, resolution)
}

// resolveAbsent completes the removal on the operator's attestation that the
// PSP's current key is the card's NMI account. The receipt names the card's
// vault, which that key must read as no longer holding the card. Nothing is
// sent to NMI.
func (h *nmiMethodDeleteAdapter) resolveAbsent(ctx context.Context, intent gen.BillingProviderIntent, resolution Resolution) (Outcome, error) {
	if resolution.NotExecuted || resolution.Step != "" {
		return Outcome{}, fmt.Errorf("%w: a card removal accepts only --receipt naming the card's NMI vault id", ErrResolutionInvalid)
	}
	p, err := decodeNMIVaultDeletePayload(intent)
	if err != nil {
		return Outcome{}, err
	}
	pm, err := h.loadPaymentMethod(ctx, intent, p)
	if err != nil {
		return Outcome{}, RejectResolution("card removal cannot complete: %v", err)
	}
	vaultID := strings.TrimSpace(pm.RailCustomerRef)
	if vaultID == "" || resolution.ProviderReference != vaultID {
		return Outcome{}, RejectResolution("%q is not the card's NMI vault id", resolution.ProviderReference)
	}
	if h.Methods == nil {
		return Outcome{}, RejectResolution("rail client resolver not wired")
	}
	client, err := h.Methods.ResolveClientForPaymentMethod(ctx, pm)
	if err != nil {
		return Outcome{}, RejectResolution("no NMI client for the card's PSP: %v", err)
	}
	customer, present, err := h.vaultCustomer(ctx, client, vaultID)
	if err != nil {
		return Outcome{}, RejectResolution("NMI read of vault %s failed: %v", vaultID, err)
	}
	if present && (!p.BillingEntryOnly || billingEntryPresent(customer, pm.RailMethodRef)) {
		return Outcome{}, RejectResolution("NMI still holds the card in vault %s; retry the removal", vaultID)
	}
	evidence := map[string]any{"operator_attested_absent": true, "vault_id": vaultID, "operator_resolution": OperatorResolutionRecord(ctx)}
	if p.BillingEntryOnly {
		evidence["billing_id"] = pm.RailMethodRef
	}
	return h.complete(ctx, intent, p, evidence), nil
}

// Bind the proof to this attempt so a later retry only trusts its own preflight.
// The operation records the proof without storing the credential.
func nmiDeleteCredentialProof(intent gen.BillingProviderIntent, client *nmi.NMIClient) string {
	mac := hmac.New(sha256.New, []byte(client.SecurityKey))
	fmt.Fprintf(mac, "openrails/nmi-card-delete/v1:%s:%d", intent.ID, intent.Attempts)
	return hex.EncodeToString(mac.Sum(nil))
}

// loadPaymentMethod requires the canonical accepted row its admission ended. Atomic
// completion retains that row until the terminal receipt commits with removal.
func (h *nmiMethodDeleteAdapter) loadPaymentMethod(ctx context.Context, intent gen.BillingProviderIntent, p NMIPaymentMethodDeletePayload) (*models.PaymentMethod, error) {
	scope, scopeErr := merchant.Require(ctx)
	if scopeErr != nil || scope.UUID() != intent.MerchantID || intent.IntentType != TypeMethodDelete || intent.Rail != string(models.RailNMI) {
		return nil, paymentmethods.ErrPaymentMethodDeleteUnsafe
	}
	var pm *models.PaymentMethod
	customer, err := uuid.Parse(p.UserID)
	if err != nil {
		return nil, paymentmethods.ErrPaymentMethodDeleteUnsafe
	}
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: intent.MerchantID, ID: customer}); err != nil {
			return err
		}
		if err := paymentmethods.LockNativeVault(ctx, q, intent.MerchantID, derefUUID(intent.PspID), p.RailCustomerRef); err != nil {
			return err
		}
		row, err := q.LockPaymentMethodForCustodyRemap(ctx, gen.LockPaymentMethodForCustodyRemapParams{MerchantID: intent.MerchantID, ID: p.PaymentMethodID})
		if err != nil {
			return err
		}
		if intent.PspID == nil || row.PspID == nil || *row.PspID != *intent.PspID || row.CustomerID != customer || row.Custodian != models.CustodianNMI || models.DerefStr(row.RailCustomerRef) != p.RailCustomerRef || models.DerefStr(row.RailMethodRef) != p.RailMethodRef || !removalOf(intent, row) {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		if err := deletionMethodUnused(ctx, q, intent.MerchantID, p.PaymentMethodID, 1); err != nil {
			return err
		}
		pm, err = models.PaymentMethodFromGen(row)
		return err
	})
	return pm, err
}

// vaultCustomer reads the exact vault customer with strict absence evidence.
func (h *nmiMethodDeleteAdapter) vaultCustomer(ctx context.Context, client *nmi.NMIClient, vaultID string) (*nmi.V5Customer, bool, error) {
	customer, found, err := client.GetCustomerForErasure(ctx, vaultID)
	if err != nil || !found {
		return nil, false, err
	}
	return &customer, true, nil
}

// refuseUnqualifiedVault refuses, before anything is admitted or ended, the
// removal of a card whose vault NMI reports but OpenRails will not delete
// whole. A read it cannot make leaves the decision to Execute.
func (h *nmiMethodDeleteAdapter) refuseUnqualifiedVault(ctx context.Context, pm *models.PaymentMethod) error {
	vaultID := strings.TrimSpace(pm.RailCustomerRef)
	if h.Methods == nil || vaultID == "" {
		return nil
	}
	client, err := h.Methods.ResolveClientForPaymentMethod(ctx, pm)
	if err != nil || client.ReadOnly {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	aliases, err := h.DB.Gen(ctx).CountNativeVaultAliases(ctx, gen.CountNativeVaultAliasesParams{MerchantID: mid.UUID(), PspID: pm.HoldingPSP(), CustomerRef: pm.RailCustomerRef, ExcludeID: pm.ID})
	if err != nil || aliases > 0 {
		return err
	}
	customer, present, err := h.vaultCustomer(ctx, client, vaultID)
	if err == nil && present && !wholeVaultQualified(customer, pm.RailMethodRef) {
		return paymentmethods.ErrPaymentMethodVaultUnqualified
	}
	return nil
}

func wholeVaultQualified(customer *nmi.V5Customer, billingID string) bool {
	return len(customer.Billing) == 1 && billingID != "" && customer.Billing[0].ID == billingID
}

func billingEntryPresent(customer *nmi.V5Customer, billingID string) bool {
	if customer == nil {
		return false
	}
	billingID = strings.TrimSpace(billingID)
	for i := range customer.Billing {
		if strings.TrimSpace(customer.Billing[i].ID) == billingID {
			return true
		}
	}
	return false
}

// complete commits the confirmed erasure and retained receipt together.
// A failed ledger write rolls back removal, so recovery can still resolve the
// canonical method and verify its accepted native-vault target.
func (h *nmiMethodDeleteAdapter) complete(ctx context.Context, in gen.BillingProviderIntent, p NMIPaymentMethodDeletePayload, evidence map[string]any) Outcome {
	var startErr error
	ctx, startErr = startLocalCompletion(ctx, in)
	if startErr != nil {
		return parkedBeforeEffect(startErr.Error())
	}
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	customer, err := uuid.Parse(p.UserID)
	if err != nil {
		return Ambiguous("invalid accepted deletion customer")
	}
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: customer}); err != nil {
			return err
		}
		if err := paymentmethods.LockNativeVault(ctx, q, in.MerchantID, derefUUID(in.PspID), p.RailCustomerRef); err != nil {
			return err
		}
		method, err := q.LockPaymentMethodForCustodyRemap(ctx, gen.LockPaymentMethodForCustodyRemapParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID})
		methodErr := err
		current, err := q.LockNativeMethodDelete(ctx, gen.LockNativeMethodDeleteParams{MerchantID: in.MerchantID, ID: in.ID})
		if err != nil {
			return err
		}
		accepted, err := decodeNMIVaultDeletePayload(current)
		if err != nil {
			return err
		}
		if accepted != p || current.PspID == nil || in.PspID == nil || *current.PspID != *in.PspID || current.Rail != in.Rail || !methodDeleteKeyMatches(current.IdempotencyKey, p.PaymentMethodID) {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		if current.Status == StatusSucceeded {
			return nil
		}
		if methodErr != nil {
			return methodErr
		}
		if current.Status != StatusInFlight && current.Status != StatusUnknownNeedsVerify {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		if method.CustomerID != customer || method.PspID == nil || *method.PspID != *current.PspID || method.Custodian != models.CustodianNMI || method.Rail != current.Rail || models.DerefStr(method.RailCustomerRef) != p.RailCustomerRef || models.DerefStr(method.RailMethodRef) != p.RailMethodRef || !removalOf(current, method) {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		if err := removalErased(ctx, q, in.MerchantID, p.PaymentMethodID, h.Clock.Now()); err != nil {
			return err
		}
		raw, err := json.Marshal(evidence)
		if err != nil {
			return err
		}
		n, err := q.CompleteCustodianMethodDelete(ctx, gen.CompleteCustodianMethodDeleteParams{MerchantID: in.MerchantID, ID: in.ID, Evidence: raw, Now: h.Clock.Now()})
		if err != nil {
			return err
		}
		if n != 1 {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		return finishIntentActionTx(ctx, tx, in, destructive.OutcomeSucceeded)
	})
	if err != nil {
		return Ambiguous("native deletion confirmed; atomic local completion pending: " + err.Error())
	}
	return Succeeded(evidence)
}

// PaymentMethodDeleteThrough adapts the write-through Runner to the producer surface
// paymentmethods.PaymentMethodDeleteExecutor (paymentmethods cannot import intents —
// import cycle via subscriptions — so the adapter lives here).
type PaymentMethodDeleteThrough struct {
	Runner *Runner
}

func (t *PaymentMethodDeleteThrough) ExecutePaymentMethodDelete(ctx context.Context, pm *models.PaymentMethod) (paymentmethods.PaymentMethodDeleteOutcome, error) {
	if t == nil || t.Runner == nil {
		return paymentmethods.PaymentMethodDeleteOutcome{}, errors.New("vault delete intent runner not wired")
	}
	if pm == nil {
		return paymentmethods.PaymentMethodDeleteOutcome{}, paymentmethods.ErrPaymentMethodDeleteUnsafe
	}
	prior, found, err := t.existingDelete(ctx, pm)
	if err != nil {
		return paymentmethods.PaymentMethodDeleteOutcome{}, err
	}
	if found && prior.Status == StatusSucceeded {
		return methodDeleteOutcome(prior), nil
	}
	// A removal set aside or expired is admitted again, which revives it.
	found = found && !revivable(prior)
	// The card's custodian names the operation that erases it.
	custodian, ok := custodians.Of(pm.Custodian)
	if !ok {
		return paymentmethods.PaymentMethodDeleteOutcome{}, paymentmethods.ErrPaymentMethodCustodianUnsupported
	}
	removal, ok := t.Runner.Registry.Lookup(custodian.DeleteOperation()).(cardRemoval)
	if !ok || t.Runner.Store == nil {
		return paymentmethods.PaymentMethodDeleteOutcome{}, fmt.Errorf("card removal from a %s vault is not wired", pm.Custodian)
	}
	if !found {
		if err := removal.refuse(ctx, pm); err != nil {
			return paymentmethods.PaymentMethodDeleteOutcome{}, err
		}
	}
	// A staff or host removal is admitted as a command here; a customer's own
	// is admitted with its operation's record (t.record).
	ctx, err = t.admitStaffDeletion(ctx, pm)
	if err != nil {
		return paymentmethods.PaymentMethodDeleteOutcome{}, err
	}
	row := prior
	if !found {
		row, err = t.record(ctx, pm, func(ctx context.Context, store *Store) (gen.BillingProviderIntent, error) {
			return removal.admit(ctx, store, pm)
		})
		if err != nil {
			return paymentmethods.PaymentMethodDeleteOutcome{}, err
		}
	}
	row, err = t.executeManual(ctx, row)
	return methodDeleteOutcome(row), err
}

// cardRemoval is the request-only operation erasing a card from one kind of
// vault (custodians.Custodian.DeleteOperation): refuse turns away, before
// anything is admitted, a removal it cannot make; admit records the operation
// and ends the card in one transaction.
type cardRemoval interface {
	refuse(ctx context.Context, pm *models.PaymentMethod) error
	admit(ctx context.Context, store *Store, pm *models.PaymentMethod) (gen.BillingProviderIntent, error)
}

func (h *nmiMethodDeleteAdapter) Refuse(ctx context.Context, pm *models.PaymentMethod) error {
	return h.refuseUnqualifiedVault(ctx, pm)
}

func (h *nmiMethodDeleteAdapter) Admit(ctx context.Context, store *Store, pm *models.PaymentMethod) (gen.BillingProviderIntent, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	origin, actor := paymentMethodDeleteAuthority(ctx, pm.CustomerID)
	return store.Enqueue(ctx, EnqueueParams{
		MerchantID: tid.UUID(),
		Provider:   strings.ToLower(string(pm.Rail)),
		IntentType: TypeMethodDelete,
		PspID:      pm.HoldingPSP(),
		Payload: NMIPaymentMethodDeletePayload{
			UserID:          pm.CustomerID.String(),
			PaymentMethodID: pm.ID,
			RailCustomerRef: pm.RailCustomerRef,
			RailMethodRef:   pm.RailMethodRef,
		},
		IdempotencyKey: MethodDeleteKey(pm.ID),
		NextAttemptAt:  h.Clock.Now(),
		Origin:         origin,
		Actor:          actor,
		OriginReason:   "user payment-method delete",
	})
}

func (*nmiMethodDeleteAdapter) MatchesCard(in gen.BillingProviderIntent, pm *models.PaymentMethod) bool {
	p, err := decodeNMIVaultDeletePayload(in)
	return err == nil && p.PaymentMethodID == pm.ID && p.UserID == pm.CustomerID.String()
}

func (*nmiMethodDeleteAdapter) TargetCard(in gen.BillingProviderIntent) (uuid.UUID, uuid.UUID, bool) {
	p, err := decodeNMIVaultDeletePayload(in)
	if err != nil || in.IntentType != TypeMethodDelete || in.Rail != string(models.RailNMI) || in.PspID == nil || *in.PspID == uuid.Nil || in.CustodianID != nil || !methodDeleteKeyMatches(in.IdempotencyKey, p.PaymentMethodID) {
		return uuid.Nil, uuid.Nil, false
	}
	customer, err := uuid.Parse(p.UserID)
	if err != nil || customer == uuid.Nil {
		return uuid.Nil, uuid.Nil, false
	}
	return p.PaymentMethodID, customer, true
}

func (*nmiMethodDeleteAdapter) ValidateArchived(in gen.BillingProviderIntent) (uuid.UUID, uuid.UUID, error) {
	invalid := errors.New("invalid terminal payment-method deletion")
	p, err := decodeNMIVaultDeletePayload(in)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	customer, err := uuid.Parse(p.UserID)
	if err != nil || in.Rail != string(models.RailNMI) || customer == uuid.Nil || in.PspID == nil || *in.PspID == uuid.Nil || in.CustodianID != nil || !methodDeleteKeyMatches(in.IdempotencyKey, p.PaymentMethodID) {
		return uuid.Nil, uuid.Nil, invalid
	}
	var receipt struct {
		Deleted       bool   `json:"deleted"`
		Absent        bool   `json:"verified_absent"`
		EntryAbsent   bool   `json:"verified_entry_absent"`
		AlreadyAbsent bool   `json:"already_absent"`
		NoReference   bool   `json:"no_rail_customer_ref"`
		Vault         string `json:"vault_id"`
		Billing       string `json:"billing_id"`
		Scoped        string `json:"scoped_to_billing_entry"`
	}
	if json.Unmarshal(in.ResultEvidence, &receipt) != nil {
		return uuid.Nil, uuid.Nil, invalid
	}
	if receipt.NoReference {
		if p.RailCustomerRef != "" || receipt.Deleted || receipt.Absent || receipt.EntryAbsent || receipt.AlreadyAbsent {
			return uuid.Nil, uuid.Nil, invalid
		}
	} else if !(receipt.Deleted || receipt.Absent || receipt.EntryAbsent || receipt.AlreadyAbsent) || receipt.Vault != p.RailCustomerRef || receipt.Billing != "" && receipt.Billing != p.RailMethodRef || receipt.Scoped != "" && receipt.Scoped != p.RailMethodRef {
		return uuid.Nil, uuid.Nil, invalid
	}
	if !deletedMethodActorMatches(in, customer) {
		return uuid.Nil, uuid.Nil, invalid
	}
	return p.PaymentMethodID, customer, nil
}

// record writes a removal's operation through enqueue. A customer's own is
// first admitted against the destructive-action breaker in the same
// transaction, so the operation it writes is what counts it.
func (t *PaymentMethodDeleteThrough) record(ctx context.Context, pm *models.PaymentMethod, enqueue func(context.Context, *Store) (gen.BillingProviderIntent, error)) (gen.BillingProviderIntent, error) {
	store := t.Runner.Store
	if store == nil {
		return gen.BillingProviderIntent{}, errors.New("payment method removal store is unavailable")
	}
	if origin, _ := paymentMethodDeleteAuthority(ctx, pm.CustomerID); origin != OriginUser {
		return enqueue(ctx, store)
	}
	if t.Runner.Admissions == nil {
		return gen.BillingProviderIntent{}, errors.New("destructive-action breaker is not configured")
	}
	actor, err := destructive.ActorFromContext(ctx)
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingProviderIntent{}, err
	}
	var row gen.BillingProviderIntent
	var held *destructive.HeldError
	err = store.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		err := t.Runner.Admissions.AdmitTx(ctx, tx, destructive.Spend{MerchantID: mid.UUID(), Class: destructive.Actions, Units: 1, Actor: actor,
			Kind: string(destructive.DeletePaymentMethod), Target: pm.ID.String()})
		if errors.As(err, &held) {
			return nil
		}
		if err != nil {
			return err
		}
		if row, err = enqueue(ctx, store.withTxDB(store.db.NewWithPgxTx(tx))); err != nil {
			return err
		}
		return t.Runner.Admissions.StampAdmission(ctx, tx, mid.UUID(), row.ID)
	})
	if held != nil {
		return gen.BillingProviderIntent{}, held
	}
	return row, err
}

func methodDeleteOutcome(row gen.BillingProviderIntent) paymentmethods.PaymentMethodDeleteOutcome {
	out := paymentmethods.PaymentMethodDeleteOutcome{}
	if row.LastFailureReason != nil {
		out.Reason = *row.LastFailureReason
	}
	switch row.Status {
	case StatusSucceeded:
		out.Done = true
	case StatusSuperseded:
		out.InUse = true
	case StatusFailedTerminal, StatusExpired:
		out.Terminal = true
	default:
		// Any custodian's pending removal names its operation: the customer
		// retries it, support finds it.
		if row.ID != uuid.Nil {
			out.Processing = &paymentmethods.PaymentMethodDeleteProcessingError{Reference: row.ID, NeedsSupport: RemovalNeedsSupport(row)}
		}
	}
	return out
}

// RemovalNeedsSupport reports whether an NMI card removal waits for an
// operator: NMI cannot confirm it under the key that saw the card and no
// retry will, so only a receipt naming the card's vault finishes it.
func RemovalNeedsSupport(row gen.BillingProviderIntent) bool {
	if row.IntentType != TypeMethodDelete || row.Rail != string(models.RailNMI) || row.LastFailureReason == nil {
		return false
	}
	switch row.Status {
	case StatusPending, StatusFailedRetryable, StatusUnknownNeedsVerify:
	default:
		return false
	}
	switch *row.LastFailureReason {
	case nmiDeleteOriginalVaultMissing, nmiDeleteCredentialUnproven, nmiDeleteCredentialRejected:
		return true
	}
	return false
}

func (t *PaymentMethodDeleteThrough) admitStaffDeletion(ctx context.Context, pm *models.PaymentMethod) (context.Context, error) {
	if customer, ok := billingauth.IdentityFromContext(ctx); ok && customer.Subject == pm.CustomerID.String() {
		return ctx, nil
	}
	if _, err := destructive.ActorFromContext(ctx); err != nil {
		return ctx, err
	}
	if t.Runner.Admissions == nil {
		return ctx, errors.New("staff payment method admission is not wired")
	}
	store := t.Runner.Store
	if store == nil {
		return ctx, errors.New("payment method admission store is unavailable")
	}
	// The canonical admission below validates the old row's frozen ownership.
	// Retrying an existing deletion resumes that command without spending again.
	// A removal set aside or expired is admitted again before it is revived.
	if prior, err := store.GetByIdempotencyKey(ctx, MethodDeleteKey(pm.ID)); err == nil && !revivable(prior) {
		return ctx, nil
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ctx, err
	}
	command, err := destructive.CommandFromContext(ctx, destructive.DeletePaymentMethod, pm.ID.String(), "method-delete:"+pm.ID.String(), struct {
		Customer, PSP, Custodian uuid.UUID
		CustomerRef, MethodRef   string
	}{pm.CustomerID, pm.HoldingPSP(), pm.CustodianID, pm.RailCustomerRef, pm.RailMethodRef})
	if err != nil {
		return ctx, err
	}
	ctx, _, err = destructive.AdmitCommand(ctx, t.Runner.Admissions, command)
	return ctx, err
}
