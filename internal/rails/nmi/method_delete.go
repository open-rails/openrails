package nmi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/holds"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

func init() {
	intents.RegisterMethodDeleteCodec((*MethodDeleteAdapter)(nil))
}

const (
	nmiCardDeleteCredentialProof = "nmi_card_delete_credential_proof"
)

// MethodDeleteAdapter verifies an accepted NMI native-vault target, keeps the
// card its admission ended through uncertainty, and commits erasure with the
// terminal receipt.
type MethodDeleteAdapter struct {
	DB       *db.DB
	Resolver NMIClientResolver
	Clock    clockwork.Clock
}

// NewMethodDeleteAdapter constructs the NMI native-vault card removal adapter.
func NewMethodDeleteAdapter(d *db.DB, resolver NMIClientResolver, clock clockwork.Clock) *MethodDeleteAdapter {
	return &MethodDeleteAdapter{DB: d, Resolver: resolver, Clock: timeutil.FirstClock(clock)}
}

func (*MethodDeleteAdapter) Rails() []string { return []string{string(models.RailNMI)} }

func decodeNMIVaultDeletePayload(intent gen.BillingAction) (intents.NMIPaymentMethodDeletePayload, error) {
	var p intents.NMIPaymentMethodDeletePayload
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

func (h *MethodDeleteAdapter) resolveClientForPaymentMethod(ctx context.Context, pm *models.PaymentMethod) (*nmiint.NMIClient, error) {
	if pm == nil || pm.Custodian != models.CustodianNMI {
		return nil, payments.ErrPaymentMethodCustodianUnsupported
	}
	if h.Resolver == nil {
		return nil, errors.New("nmi client resolver not wired")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	client, ok, err := h.Resolver.ResolveNMIClient(ctx, mid.UUID(), pm.PspID)
	if err != nil {
		return nil, err
	}
	if !ok || client == nil {
		return nil, errors.New("missing scoped merchant NMI PSP")
	}
	return client, nil
}

func (h *MethodDeleteAdapter) CheckRelevance(ctx context.Context, intent gen.BillingAction) (intents.Relevance, error) {
	if intents.IsRetiredCredentialDelete(intent) {
		return h.checkRetiredRelevance(ctx, intent)
	}
	p, err := decodeNMIVaultDeletePayload(intent)
	if err != nil {
		return intents.StillRelevant(), nil
	}
	pm, err := h.loadPaymentMethod(ctx, intent, p)
	if err != nil {
		switch {
		case db.IsNotFound(err):
			return intents.SupersededBy("payment method row no longer exists"), nil
		case errors.Is(err, payments.ErrPaymentMethodInUse):
			return intents.SupersededBy("payment method is in use and can no longer be deleted"), nil
		case errors.Is(err, payments.ErrPaymentMethodDeleteUnsafe):
			return intents.SupersededBy("payment method target no longer matches accepted removal"), nil
		default:
			return intents.Relevance{}, err
		}
	}
	if pm != nil && pm.ErasedAt != nil {
		return intents.SupersededBy("payment method is already erased"), nil
	}
	return intents.StillRelevant(), nil
}

func (h *MethodDeleteAdapter) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	if intents.IsRetiredCredentialDelete(intent) {
		return h.executeRetired(ctx, intent, true)
	}
	p, err := decodeNMIVaultDeletePayload(intent)
	if err != nil {
		return intents.ParkedBeforeEffect(err.Error())
	}
	pm, err := h.loadPaymentMethod(ctx, intent, p)
	if err != nil {
		return intents.Retryable("load payment method: " + err.Error())
	}
	if h.Resolver == nil {
		return intents.ParkedBeforeEffect("rail client resolver not wired")
	}
	client, err := h.resolveClientForPaymentMethod(ctx, pm)
	if err != nil {
		return intents.BeforeEffect(intents.ParkedOn(fmt.Sprintf("nmi client not configured for provider %q: %v", intent.Rail, err), err))
	}
	if client.ReadOnly {
		return intents.ParkedBeforeEffect("nmi client is read-only (readonly write posture)")
	}
	if nmiEnvironmentMismatch(pm.VaultEnvironment, p.VaultEnvironment, client.Environment) {
		return intents.ParkedBeforeEffect(fmt.Sprintf("nmi vault environment mismatch: card vaulted in %q, active PSP is %q", firstNonEmpty(pm.VaultEnvironment, p.VaultEnvironment), client.Environment))
	}

	vaultID := strings.TrimSpace(pm.RailCustomerRef)
	if vaultID == "" {
		return h.complete(ctx, intent, p, map[string]any{"no_rail_customer_ref": true})
	}

	shared := p.BillingEntryOnly
	if shared && strings.TrimSpace(pm.RailMethodRef) == "" {
		return intents.ParkedBeforeEffect(fmt.Sprintf("vault %s is shared by other stored payment methods and this row carries no billing id to scope the delete", vaultID))
	}

	customer, present, err := h.vaultCustomer(ctx, client, vaultID)
	if err != nil {
		if errors.Is(err, nmiint.ErrCredentialsRejected) {
			if intent.PspID != nil && *intent.PspID != uuid.Nil {
				return intents.BeforeEffect(intents.Blocked(holds.PSPCredentialsRefused(intent.MerchantID, *intent.PspID, intents.NMIDeleteCredentialRejected)))
			}
			if intent.Attempts >= nmiDenialMaxAttempts {
				return intents.Terminal(intents.NMIDeleteCredentialRejected)
			}
			return intents.Retryable(intents.NMIDeleteCredentialRejected)
		}
		if isPermanentNMIV5Refusal(err) {
			return intents.Terminal("provider read before delete refused permanently: " + err.Error())
		}
		return intents.Retryable("provider read before delete failed: " + err.Error())
	}
	if !present || shared && !billingEntryPresent(customer, pm.RailMethodRef) {
		return intents.Retryable(intents.NMIDeleteOriginalVaultMissing)
	}

	if !shared && !wholeVaultQualified(customer, pm.RailMethodRef) {
		return intents.ParkedBeforeEffect(intents.NMIDeleteVaultUnqualified)
	}
	ctx, err = intents.StartProtectedEffect(ctx, h.DB, intent, h.Clock)
	if err != nil {
		return intents.ParkedBeforeEffect(err.Error())
	}
	store := intents.NewStore(h.DB)
	if err := store.RequireClaim(ctx, intent.ID); err != nil {
		return intents.ParkedBeforeEffect("check NMI card removal claim: " + err.Error())
	}
	if err := store.RecordProgress(ctx, intent.ID, map[string]any{nmiCardDeleteCredentialProof: nmiDeleteCredentialProof(intent, client)}); err != nil {
		return intents.ParkedBeforeEffect("record NMI card removal proof: " + err.Error())
	}
	if shared {
		err = client.DeleteCustomerBillingEntry(ctx, vaultID, pm.RailMethodRef)
	} else {
		err = client.DeleteCustomerVault(ctx, nmiint.DeleteCustomerVaultData{CustomerVaultID: vaultID})
	}
	if err != nil {
		return cardDeleteWriteOutcome(intent, err)
	}

	evidence := map[string]any{"deleted": true, "vault_id": vaultID}
	if shared {
		evidence["scoped_to_billing_entry"] = pm.RailMethodRef
	}
	return h.complete(ctx, intent, p, evidence)
}

func cardDeleteWriteOutcome(intent gen.BillingAction, err error) intents.Outcome {
	switch classifyNMIWriteError(err, nmiDestructiveWriteErrors|nmiWriteNotFound|nmiWriteTransportAmbiguous|nmiWriteRefused) {
	case nmiWriteReadOnly:
		return intents.ParkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
	case nmiWriteDisarmed:
		return intents.UnprovenBeforeEffect(intent, "nmi vault delete held by posture gate: "+err.Error())
	case nmiWriteCredentialsRejected:
		if intent.PspID != nil && *intent.PspID != uuid.Nil {
			return intents.Blocked(holds.PSPCredentialsRefused(intent.MerchantID, *intent.PspID, intents.NMIDeleteCredentialRejected))
		}
		if intent.Attempts >= nmiDenialMaxAttempts {
			return intents.Terminal(intents.NMIDeleteCredentialRejected)
		}
		return intents.Retryable(intents.NMIDeleteCredentialRejected)
	case nmiWriteNotDispatched:
		return intents.Retryable("vault delete not dispatched: " + err.Error())
	case nmiWriteNotFound, nmiWriteTransportAmbiguous:
		return intents.Ambiguous("vault delete outcome unknown: " + err.Error())
	case nmiWriteRefused:
		return intents.Terminal("vault delete refused permanently by NMI: " + err.Error())
	default:
		return intents.Retryable("vault delete rejected cleanly: " + err.Error())
	}
}

func (h *MethodDeleteAdapter) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	if intents.IsRetiredCredentialDelete(intent) {
		return h.executeRetired(ctx, intent, false)
	}
	p, err := decodeNMIVaultDeletePayload(intent)
	if err != nil {
		return intents.Parked(err.Error())
	}
	pm, err := h.loadPaymentMethod(ctx, intent, p)
	if err != nil {
		return intents.Ambiguous("load payment method: " + err.Error())
	}
	if h.Resolver == nil {
		return intents.Ambiguous("vault client resolver not wired; cannot verify")
	}
	client, err := h.resolveClientForPaymentMethod(ctx, pm)
	if err != nil {
		return intents.Ambiguous(fmt.Sprintf("nmi client not configured for provider %q; cannot verify", intent.Rail))
	}
	if nmiEnvironmentMismatch(pm.VaultEnvironment, p.VaultEnvironment, client.Environment) {
		return intents.Ambiguous(fmt.Sprintf("nmi vault environment mismatch: card vaulted in %q, active PSP is %q; cannot verify", firstNonEmpty(pm.VaultEnvironment, p.VaultEnvironment), client.Environment))
	}
	vaultID := strings.TrimSpace(pm.RailCustomerRef)
	if vaultID == "" {
		return h.complete(ctx, intent, p, map[string]any{"no_rail_customer_ref": true})
	}
	shared := p.BillingEntryOnly
	customer, present, err := h.vaultCustomer(ctx, client, vaultID)
	if err != nil {
		if errors.Is(err, nmiint.ErrCredentialsRejected) {
			return intents.Ambiguous(intents.NMIDeleteCredentialRejected)
		}
		return intents.Ambiguous("provider read failed: " + err.Error())
	}
	if present && (!shared || billingEntryPresent(customer, pm.RailMethodRef)) {
		return intents.Retryable("vault still present at provider; delete verified not executed")
	}
	if !hmac.Equal([]byte(intents.EvidenceString(intent, nmiCardDeleteCredentialProof)), []byte(nmiDeleteCredentialProof(intent, client))) {
		return intents.Ambiguous(intents.NMIDeleteCredentialUnproven)
	}
	if present {
		return h.complete(ctx, intent, p, map[string]any{"verified_entry_absent": true, "vault_id": vaultID, "billing_id": pm.RailMethodRef})
	}
	return h.complete(ctx, intent, p, map[string]any{"verified_absent": true, "vault_id": vaultID})
}

var (
	_ intents.MethodDeleteAdapter = (*MethodDeleteAdapter)(nil)
	_ intents.OperatorResolver    = (*MethodDeleteAdapter)(nil)
	_ intents.UnsentResolver      = (*MethodDeleteAdapter)(nil)
)

func (h *MethodDeleteAdapter) Resolve(ctx context.Context, intent gen.BillingAction, resolution intents.Resolution) (intents.Outcome, error) {
	return h.resolveAbsent(ctx, intent, resolution)
}

func (h *MethodDeleteAdapter) ResolveUnsent(ctx context.Context, intent gen.BillingAction, resolution intents.Resolution) (intents.Outcome, error) {
	return h.resolveAbsent(ctx, intent, resolution)
}

func (h *MethodDeleteAdapter) resolveAbsent(ctx context.Context, intent gen.BillingAction, resolution intents.Resolution) (intents.Outcome, error) {
	if resolution.NotExecuted || resolution.Step != "" {
		return intents.Outcome{}, fmt.Errorf("%w: a card removal accepts only --receipt naming the card's NMI vault id", intents.ErrResolutionInvalid)
	}
	p, err := decodeNMIVaultDeletePayload(intent)
	if err != nil {
		return intents.Outcome{}, err
	}
	pm, err := h.loadPaymentMethod(ctx, intent, p)
	if err != nil {
		return intents.Outcome{}, intents.RejectResolution("card removal cannot complete: %v", err)
	}
	vaultID := strings.TrimSpace(pm.RailCustomerRef)
	if vaultID == "" || resolution.ProviderReference != vaultID {
		return intents.Outcome{}, intents.RejectResolution("%q is not the card's NMI vault id", resolution.ProviderReference)
	}
	if h.Resolver == nil {
		return intents.Outcome{}, intents.RejectResolution("rail client resolver not wired")
	}
	client, err := h.resolveClientForPaymentMethod(ctx, pm)
	if err != nil {
		return intents.Outcome{}, intents.RejectResolution("no NMI client for the card's PSP: %v", err)
	}
	if nmiEnvironmentMismatch(pm.VaultEnvironment, p.VaultEnvironment, client.Environment) {
		return intents.Outcome{}, intents.RejectResolution("card vaulted in %q environment, active NMI PSP is %q", firstNonEmpty(pm.VaultEnvironment, p.VaultEnvironment), client.Environment)
	}
	customer, present, err := h.vaultCustomer(ctx, client, vaultID)
	if err != nil {
		return intents.Outcome{}, intents.RejectResolution("NMI read of vault %s failed: %v", vaultID, err)
	}
	if present && (!p.BillingEntryOnly || billingEntryPresent(customer, pm.RailMethodRef)) {
		return intents.Outcome{}, intents.RejectResolution("NMI still holds the card in vault %s; retry the removal", vaultID)
	}
	evidence := map[string]any{"operator_attested_absent": true, "vault_id": vaultID, "operator_resolution": intents.OperatorResolutionRecord(ctx)}
	if p.BillingEntryOnly {
		evidence["billing_id"] = pm.RailMethodRef
	}
	return h.complete(ctx, intent, p, evidence), nil
}

// EraseRetiredCredential removes a superseded NMI vault or billing entry
// recorded in billing.retired_credentials after verifying environment parity
// and single-entry qualification.
func (h *MethodDeleteAdapter) EraseRetiredCredential(ctx context.Context, rc gen.BillingRetiredCredential, billingEntryOnly bool) error {
	if rc.Custodian != models.CustodianNMI || rc.PspID == nil || *rc.PspID == uuid.Nil {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	vaultID := strings.TrimSpace(models.DerefStr(rc.RailCustomerRef))
	billingID := strings.TrimSpace(models.DerefStr(rc.RailMethodRef))
	if vaultID == "" {
		return nil
	}
	if billingEntryOnly && billingID == "" {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	if h.Resolver == nil {
		return errors.New("nmi client resolver not wired")
	}
	client, ok, err := h.Resolver.ResolveNMIClient(ctx, rc.MerchantID, rc.PspID)
	if err != nil {
		return err
	}
	if !ok || client == nil {
		return errors.New("missing scoped merchant NMI PSP")
	}
	if client.ReadOnly {
		return nmiint.ErrProviderReadOnly
	}
	if nmiEnvironmentMismatch(models.DerefStr(rc.VaultEnvironment), "", client.Environment) {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	customer, present, err := h.vaultCustomer(ctx, client, vaultID)
	if err != nil {
		return err
	}
	if !present || (billingEntryOnly && !billingEntryPresent(customer, billingID)) {
		return nil
	}
	if !billingEntryOnly && !wholeVaultQualified(customer, billingID) {
		return payments.ErrPaymentMethodVaultUnqualified
	}
	if billingEntryOnly {
		err = client.DeleteCustomerBillingEntry(ctx, vaultID, billingID)
	} else {
		err = client.DeleteCustomerVault(ctx, nmiint.DeleteCustomerVaultData{CustomerVaultID: vaultID})
	}
	if err != nil && !errors.Is(err, nmiint.ErrV5NotFound) {
		return err
	}
	return nil
}

func (h *MethodDeleteAdapter) checkRetiredRelevance(ctx context.Context, intent gen.BillingAction) (intents.Relevance, error) {
	p, err := intents.DecodeRetiredCredentialDelete(intent)
	if err != nil {
		return intents.SupersededBy("invalid retired credential delete payload: " + err.Error()), nil
	}
	if h.DB == nil {
		return intents.StillRelevant(), nil
	}
	q := h.DB.Gen(ctx)
	rows, err := q.ListRetiredCredentialsByIDs(ctx, gen.ListRetiredCredentialsByIDsParams{
		MerchantID: intent.MerchantID,
		Ids:        []uuid.UUID{p.RetiredCredentialID},
	})
	if err != nil {
		return intents.Relevance{}, err
	}
	if len(rows) == 0 {
		return intents.SupersededBy("retired credential is already erased or absent"), nil
	}
	counts, err := q.CountLivePaymentMethodsUsingNativeHandle(ctx, gen.CountLivePaymentMethodsUsingNativeHandleParams{
		MerchantID:      intent.MerchantID,
		PspID:           *p.PspID,
		RailCustomerRef: p.RailCustomerRef,
		RailMethodRef:   p.RailMethodRef,
	})
	if err != nil {
		return intents.Relevance{}, err
	}
	if counts.ExactRows > 0 {
		return intents.SupersededBy("retired NMI credential handle is still used by a live payment method"), nil
	}
	if !p.BillingEntryOnly && counts.VaultRows > 0 {
		return intents.SupersededBy("retired NMI vault is shared with a live payment method"), nil
	}
	return intents.StillRelevant(), nil
}

func (h *MethodDeleteAdapter) executeRetired(ctx context.Context, intent gen.BillingAction, execute bool) intents.Outcome {
	p, err := intents.DecodeRetiredCredentialDelete(intent)
	if err != nil {
		return intents.ParkedBeforeEffect(err.Error())
	}
	q := h.DB.Gen(ctx)
	rows, err := q.ListRetiredCredentialsByIDs(ctx, gen.ListRetiredCredentialsByIDsParams{
		MerchantID: intent.MerchantID,
		Ids:        []uuid.UUID{p.RetiredCredentialID},
	})
	if err != nil {
		if execute {
			return intents.Retryable("load retired credential: " + err.Error())
		}
		return intents.Ambiguous("load retired credential: " + err.Error())
	}
	if len(rows) == 0 {
		return intents.CompleteRetiredCredentialDelete(ctx, h.DB, intent, p, h.Clock.Now(), map[string]any{"already_erased": true})
	}
	rc := rows[0]
	if !execute {
		if h.Resolver == nil {
			return intents.Ambiguous("nmi client resolver not wired; cannot verify")
		}
		client, ok, cerr := h.Resolver.ResolveNMIClient(ctx, rc.MerchantID, rc.PspID)
		if cerr != nil || !ok || client == nil {
			return intents.Ambiguous("nmi client unavailable; cannot verify retired credential deletion")
		}
		vaultID := strings.TrimSpace(p.RailCustomerRef)
		if vaultID == "" {
			return intents.CompleteRetiredCredentialDelete(ctx, h.DB, intent, p, h.Clock.Now(), map[string]any{"verified_absent": true})
		}
		customer, present, verr := h.vaultCustomer(ctx, client, vaultID)
		if verr != nil {
			return intents.Ambiguous("provider read failed: " + verr.Error())
		}
		if present && (!p.BillingEntryOnly || billingEntryPresent(customer, p.RailMethodRef)) {
			return intents.Retryable("retired NMI vault still present; delete verified not executed")
		}
		return intents.CompleteRetiredCredentialDelete(ctx, h.DB, intent, p, h.Clock.Now(), map[string]any{"verified_absent": true, "vault_id": vaultID})
	}
	ctx, err = intents.StartProtectedEffect(ctx, h.DB, intent, h.Clock)
	if err != nil {
		return intents.ParkedBeforeEffect(err.Error())
	}
	if err := h.EraseRetiredCredential(ctx, rc, p.BillingEntryOnly); err != nil {
		return retiredDeleteWriteOutcome(intent, err)
	}
	extra := map[string]any{"vault_id": p.RailCustomerRef}
	if p.BillingEntryOnly {
		extra["scoped_to_billing_entry"] = p.RailMethodRef
	}
	return intents.CompleteRetiredCredentialDelete(ctx, h.DB, intent, p, h.Clock.Now(), extra)
}

func retiredDeleteWriteOutcome(intent gen.BillingAction, err error) intents.Outcome {
	class := classifyNMIWriteError(err, nmiDestructiveWriteErrors|nmiWriteRefused)
	switch {
	case class == nmiWriteReadOnly:
		return intents.ParkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
	case class == nmiWriteDisarmed:
		return intents.UnprovenBeforeEffect(intent, "nmi retired credential delete held by posture gate: "+err.Error())
	case class == nmiWriteCredentialsRejected:
		if intent.PspID != nil && *intent.PspID != uuid.Nil {
			return intents.Blocked(holds.PSPCredentialsRefused(intent.MerchantID, *intent.PspID, intents.NMIDeleteCredentialRejected))
		}
		return intents.Retryable(intents.NMIDeleteCredentialRejected)
	case errors.Is(err, payments.ErrPaymentMethodVaultUnqualified):
		return intents.ParkedBeforeEffect(intents.NMIDeleteVaultUnqualified)
	case errors.Is(err, payments.ErrPaymentMethodDeleteUnsafe):
		return intents.ParkedBeforeEffect(err.Error())
	case class == nmiWriteNotDispatched:
		return intents.Retryable("retired vault delete not dispatched: " + err.Error())
	case class == nmiWriteRefused:
		return intents.Terminal("retired vault delete refused permanently by NMI: " + err.Error())
	default:
		return intents.Ambiguous("retired vault delete outcome unknown: " + err.Error())
	}
}

func nmiDeleteCredentialProof(intent gen.BillingAction, client *nmiint.NMIClient) string {
	mac := hmac.New(sha256.New, []byte(client.SecurityKey))
	fmt.Fprintf(mac, "openrails/nmi-card-delete/v1:%s:%d", intent.ID, intent.Attempts)
	return hex.EncodeToString(mac.Sum(nil))
}

func (h *MethodDeleteAdapter) loadPaymentMethod(ctx context.Context, intent gen.BillingAction, p intents.NMIPaymentMethodDeletePayload) (*models.PaymentMethod, error) {
	scope, scopeErr := merchant.Require(ctx)
	if scopeErr != nil || scope.UUID() != intent.MerchantID || intent.IntentType != intents.TypeMethodDelete || intent.Rail != string(models.RailNMI) {
		return nil, payments.ErrPaymentMethodDeleteUnsafe
	}
	var pm *models.PaymentMethod
	customer, err := uuid.Parse(p.UserID)
	if err != nil {
		return nil, payments.ErrPaymentMethodDeleteUnsafe
	}
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: intent.MerchantID, ID: customer}); err != nil {
			return err
		}
		if err := payments.LockNativeVault(ctx, q, intent.MerchantID, derefUUID(intent.PspID), p.RailCustomerRef); err != nil {
			return err
		}
		row, err := q.LockPaymentMethodForCustodyRemap(ctx, gen.LockPaymentMethodForCustodyRemapParams{MerchantID: intent.MerchantID, ID: p.PaymentMethodID})
		if err != nil {
			return err
		}
		if intent.PspID == nil || row.PspID == nil || *row.PspID != *intent.PspID || row.CustomerID != customer || row.Custodian != models.CustodianNMI || models.DerefStr(row.RailCustomerRef) != p.RailCustomerRef || models.DerefStr(row.RailMethodRef) != p.RailMethodRef || !intents.MethodRemovalMatchesCard(intent, row) {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		autonomous := p.ErasedBy == string(payments.ErasureByRetention)
		if err := intents.CheckDeletionMethodUnused(ctx, q, intent.MerchantID, p.PaymentMethodID, 1, autonomous, h.Clock.Now()); err != nil {
			return err
		}
		pm, err = models.PaymentMethodFromGen(row)
		return err
	})
	return pm, err
}

func (h *MethodDeleteAdapter) vaultCustomer(ctx context.Context, client *nmiint.NMIClient, vaultID string) (*nmiint.V5Customer, bool, error) {
	customer, found, err := client.GetCustomerForErasure(ctx, vaultID)
	if err != nil || !found {
		return nil, false, err
	}
	return &customer, true, nil
}

func (h *MethodDeleteAdapter) Refuse(ctx context.Context, pm *models.PaymentMethod) error {
	vaultID := strings.TrimSpace(pm.RailCustomerRef)
	if h.Resolver == nil || vaultID == "" {
		return nil
	}
	client, err := h.resolveClientForPaymentMethod(ctx, pm)
	if err != nil {
		return nil
	}
	if nmiEnvironmentMismatch(pm.VaultEnvironment, "", client.Environment) {
		return fmt.Errorf("nmi vault environment %q does not match active PSP environment %q: %w", pm.VaultEnvironment, client.Environment, payments.ErrPaymentMethodDeleteUnsafe)
	}
	if client.ReadOnly {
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
		return payments.ErrPaymentMethodVaultUnqualified
	}
	return nil
}

func (h *MethodDeleteAdapter) Admit(ctx context.Context, store *intents.Store, req payments.EraseRequest) (gen.BillingAction, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAction{}, err
	}
	pm := req.PaymentMethod
	origin, actor, reason := intents.PaymentMethodDeleteAuthorityFor(ctx, req)
	return store.Enqueue(ctx, intents.EnqueueParams{
		MerchantID: tid.UUID(),
		Provider:   strings.ToLower(string(pm.Rail)),
		IntentType: intents.TypeMethodDelete,
		PspID:      pm.HoldingPSP(),
		Payload: intents.NMIPaymentMethodDeletePayload{
			UserID:           pm.CustomerID.String(),
			PaymentMethodID:  pm.ID,
			RailCustomerRef:  pm.RailCustomerRef,
			RailMethodRef:    pm.RailMethodRef,
			VaultEnvironment: pm.VaultEnvironment,
			ErasedBy:         string(req.By),
			ErasureReason:    string(req.Reason),
		},
		IdempotencyKey: intents.MethodDeleteKey(pm.ID),
		NextAttemptAt:  h.Clock.Now(),
		Origin:         origin,
		Actor:          actor,
		OriginReason:   reason,
		Inline:         req.Inline,
	})
}

func (*MethodDeleteAdapter) ValidateRequest(in gen.BillingAction) error {
	_, err := decodeNMIVaultDeletePayload(in)
	return err
}

func (*MethodDeleteAdapter) MatchesCard(in gen.BillingAction, pm *models.PaymentMethod) bool {
	p, err := decodeNMIVaultDeletePayload(in)
	return err == nil && p.PaymentMethodID == pm.ID && p.UserID == pm.CustomerID.String()
}

func (*MethodDeleteAdapter) TargetCard(in gen.BillingAction) (uuid.UUID, uuid.UUID, bool) {
	p, err := decodeNMIVaultDeletePayload(in)
	if err != nil || in.IntentType != intents.TypeMethodDelete || in.Rail != string(models.RailNMI) || in.PspID == nil || *in.PspID == uuid.Nil || in.CardVaultID != nil || !intents.MethodDeleteKeyMatches(in.IdempotencyKey, p.PaymentMethodID) {
		return uuid.Nil, uuid.Nil, false
	}
	customer, err := uuid.Parse(p.UserID)
	if err != nil || customer == uuid.Nil {
		return uuid.Nil, uuid.Nil, false
	}
	return p.PaymentMethodID, customer, true
}

func (*MethodDeleteAdapter) ValidateArchived(in gen.BillingAction) (uuid.UUID, uuid.UUID, error) {
	invalid := errors.New("invalid terminal payment-method deletion")
	p, err := decodeNMIVaultDeletePayload(in)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	customer, err := uuid.Parse(p.UserID)
	if err != nil || in.Rail != string(models.RailNMI) || customer == uuid.Nil || in.PspID == nil || *in.PspID == uuid.Nil || in.CardVaultID != nil || !intents.MethodDeleteKeyMatches(in.IdempotencyKey, p.PaymentMethodID) {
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
	if !intents.DeletedMethodActorMatches(in, customer) {
		return uuid.Nil, uuid.Nil, invalid
	}
	return p.PaymentMethodID, customer, nil
}

func (h *MethodDeleteAdapter) complete(ctx context.Context, in gen.BillingAction, p intents.NMIPaymentMethodDeletePayload, evidence map[string]any) intents.Outcome {
	var startErr error
	ctx, startErr = intents.StartLocalCompletion(ctx, in)
	if startErr != nil {
		return intents.ParkedBeforeEffect(startErr.Error())
	}
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	customer, err := uuid.Parse(p.UserID)
	if err != nil {
		return intents.Ambiguous("invalid accepted deletion customer")
	}
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: customer}); err != nil {
			return err
		}
		if err := payments.LockNativeVault(ctx, q, in.MerchantID, derefUUID(in.PspID), p.RailCustomerRef); err != nil {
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
		if accepted != p || current.PspID == nil || in.PspID == nil || *current.PspID != *in.PspID || current.Rail != in.Rail || !intents.MethodDeleteKeyMatches(current.IdempotencyKey, p.PaymentMethodID) {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		if current.Status == intents.StatusSucceeded {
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
		if methodErr != nil {
			return methodErr
		}
		if method.CustomerID != customer || method.PspID == nil || *method.PspID != *current.PspID || method.Custodian != models.CustodianNMI || method.Rail != current.Rail || models.DerefStr(method.RailCustomerRef) != p.RailCustomerRef || models.DerefStr(method.RailMethodRef) != p.RailMethodRef || !intents.MethodRemovalMatchesCard(current, method) {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		by, why := intents.ResolveErasureMetadata(current, p.ErasedBy, p.ErasureReason)
		if err := intents.MarkMethodRemovalErased(ctx, q, in.MerchantID, p.PaymentMethodID, by, why, h.Clock.Now()); err != nil {
			return err
		}
		raw, err := json.Marshal(evidence)
		if err != nil {
			return err
		}
		n, err := q.CompleteCustodianMethodDelete(ctx, gen.CompleteCustodianMethodDeleteParams{MerchantID: in.MerchantID, ID: in.ID, ClaimToken: claimToken, Evidence: raw, Now: h.Clock.Now()})
		if err != nil {
			return err
		}
		if n != 1 {
			return intents.ErrClaimLost
		}
		return intents.FinishIntentActionTx(ctx, tx, in, destructive.OutcomeSucceeded)
	})
	if err != nil {
		return intents.Ambiguous("native deletion confirmed; atomic local completion pending: " + err.Error())
	}
	return intents.Succeeded(evidence)
}

func wholeVaultQualified(customer *nmiint.V5Customer, billingID string) bool {
	if customer == nil || len(customer.Billing) != 1 {
		return false
	}
	billingID = strings.TrimSpace(billingID)
	return billingID == "" || strings.TrimSpace(customer.Billing[0].ID) == billingID
}

func nmiEnvironmentMismatch(pmEnv, payloadEnv, clientEnv string) bool {
	clientEnv = strings.TrimSpace(clientEnv)
	if clientEnv == "" {
		return false
	}
	if env := strings.TrimSpace(pmEnv); env != "" && !strings.EqualFold(env, clientEnv) {
		return true
	}
	if env := strings.TrimSpace(payloadEnv); env != "" && !strings.EqualFold(env, clientEnv) {
		return true
	}
	return false
}

func firstNonEmpty(a, b string) string {
	if s := strings.TrimSpace(a); s != "" {
		return s
	}
	return strings.TrimSpace(b)
}

func billingEntryPresent(customer *nmiint.V5Customer, billingID string) bool {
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
