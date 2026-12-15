package basistheory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

func init() {
	intents.RegisterMethodDeleteCodec((*MethodDeleteAdapter)(nil))
}

// MethodDeletePayload freezes a Basis Theory or hosted platform card removal.
type MethodDeletePayload struct {
	CustomerID      uuid.UUID                 `json:"customer_id"`
	PaymentMethodID uuid.UUID                 `json:"payment_method_id"`
	Instrument      payments.FrozenInstrument `json:"instrument"`
	TenantID        string                    `json:"tenant_id"`
	Environment     string                    `json:"environment"`
	ErasedBy        string                    `json:"erased_by,omitempty"`
	ErasureReason   string                    `json:"erasure_reason,omitempty"`
}

// DecodeMethodDelete validates and decodes a Basis Theory or platform card
// removal intent.
func DecodeMethodDelete(in gen.BillingAction) (MethodDeletePayload, error) {
	var p MethodDeletePayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, err
	}
	desc, ok := custodians.DescriptorOf(p.Instrument.Custodian)
	if in.ID == uuid.Nil ||
		in.MerchantID == uuid.Nil ||
		in.IntentType != intents.TypeMethodDelete ||
		in.Rail != p.Instrument.Custodian ||
		in.PspID != nil ||
		in.SubscriptionID != nil ||
		in.PaymentID != nil ||
		in.PriceID != nil ||
		(in.Origin != string(intents.OriginUser) && in.Origin != string(intents.OriginAdmin) && in.Origin != string(intents.OriginSystem)) ||
		in.CardVaultID == nil ||
		*in.CardVaultID == uuid.Nil ||
		p.CustomerID == uuid.Nil ||
		p.PaymentMethodID == uuid.Nil ||
		!ok ||
		desc.CaptureMode != custodians.CaptureTokenIntent ||
		p.Instrument.CustodianID != *in.CardVaultID ||
		p.Instrument.PSPID != uuid.Nil ||
		p.Instrument.Mandate != nil ||
		p.Instrument.RailCustomerRef != "" ||
		p.Instrument.RailMethodRef == "" ||
		strings.TrimSpace(p.TenantID) == "" ||
		strings.Contains(p.TenantID, "/") ||
		p.Environment != "test" && p.Environment != "live" ||
		!intents.MethodDeleteKeyMatches(in.IdempotencyKey, p.PaymentMethodID) {
		return p, payments.ErrPaymentMethodDeleteUnsafe
	}
	return p, p.Instrument.ValidateCustody()
}

// MethodDeleteAdapter executes and validates payment-method removals for
// Basis Theory and hosted platform vaults.
type MethodDeleteAdapter struct {
	DB      *db.DB
	Methods *payments.RailPaymentMethodService
	Clock   clockwork.Clock
}

var _ intents.MethodDeleteAdapter = (*MethodDeleteAdapter)(nil)

// NewMethodDeleteAdapter constructs the Basis Theory / platform method-delete adapter.
func NewMethodDeleteAdapter(d *db.DB, rails *payments.RailPaymentMethodService, clock clockwork.Clock) *MethodDeleteAdapter {
	return &MethodDeleteAdapter{DB: d, Methods: rails, Clock: timeutil.FirstClock(clock)}
}

func (*MethodDeleteAdapter) Rails() []string {
	return []string{models.CustodianPlatform, models.CustodianBasisTheory}
}

func (*MethodDeleteAdapter) Refuse(context.Context, *models.PaymentMethod) error { return nil }

func (h *MethodDeleteAdapter) CheckRelevance(ctx context.Context, in gen.BillingAction) (intents.Relevance, error) {
	if intents.IsRetiredCredentialDelete(in) {
		return h.checkRetiredRelevance(ctx, in)
	}
	return intents.StillRelevant(), nil
}

func (*MethodDeleteAdapter) ValidateRequest(in gen.BillingAction) error {
	_, err := DecodeMethodDelete(in)
	return err
}

func (*MethodDeleteAdapter) MatchesCard(in gen.BillingAction, pm *models.PaymentMethod) bool {
	p, err := DecodeMethodDelete(in)
	return err == nil && p.PaymentMethodID == pm.ID && p.CustomerID == pm.CustomerID
}

func (*MethodDeleteAdapter) TargetCard(in gen.BillingAction) (uuid.UUID, uuid.UUID, bool) {
	p, err := DecodeMethodDelete(in)
	if err != nil {
		return uuid.Nil, uuid.Nil, false
	}
	return p.PaymentMethodID, p.CustomerID, true
}

func (*MethodDeleteAdapter) ValidateArchived(in gen.BillingAction) (uuid.UUID, uuid.UUID, error) {
	invalid := errors.New("invalid terminal payment-method deletion")
	p, err := DecodeMethodDelete(in)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	var receipt struct {
		Absent bool   `json:"verified_absent"`
		Method string `json:"vendor_method_id"`
	}
	if json.Unmarshal(in.ResultEvidence, &receipt) != nil || !receipt.Absent || receipt.Method != p.Instrument.RailMethodRef || !intents.DeletedMethodActorMatches(in, p.CustomerID) {
		return uuid.Nil, uuid.Nil, invalid
	}
	return p.PaymentMethodID, p.CustomerID, nil
}

func (h *MethodDeleteAdapter) Verify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if intents.IsRetiredCredentialDelete(in) {
		return h.resolveRetired(ctx, in, false)
	}
	return h.resolve(ctx, in, false)
}

func (h *MethodDeleteAdapter) Execute(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if intents.IsRetiredCredentialDelete(in) {
		return h.resolveRetired(ctx, in, true)
	}
	return h.resolve(ctx, in, true)
}

func (h *MethodDeleteAdapter) Admit(ctx context.Context, store *intents.Store, req payments.EraseRequest) (gen.BillingAction, error) {
	var operation gen.BillingAction
	mid, err := merchant.Require(ctx)
	if err != nil {
		return operation, err
	}
	pm := req.PaymentMethod
	desc, ok := custodians.DescriptorOf(pm.Custodian)
	if pm == nil || pm.CustomerID == uuid.Nil || !ok || desc.CaptureMode != custodians.CaptureTokenIntent || pm.CustodianID == uuid.Nil || pm.RailCustomerRef != "" || pm.RailMethodRef == "" || h.Methods == nil {
		return operation, payments.ErrPaymentMethodDeleteUnsafe
	}
	origin, actor, reason := intents.PaymentMethodDeleteAuthorityFor(ctx, req)
	key := intents.MethodDeleteKey(pm.ID)
	err = h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := h.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: pm.CustomerID}); err != nil {
			return err
		}
		scoped := store.WithTxDB(d)
		prior, err := scoped.GetByIdempotencyKey(ctx, key)
		if err == nil && !intents.MethodDeleteRevivable(prior) {
			p, err := DecodeMethodDelete(prior)
			if err != nil {
				return err
			}
			if p.CustomerID != pm.CustomerID || p.PaymentMethodID != pm.ID {
				return payments.ErrPaymentMethodDeleteUnsafe
			}
			operation = prior
			return nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		handle := payments.CustodianHandle{Custodian: pm.CustodianID, Method: pm.RailMethodRef}
		if err := payments.LockCustodianHandles(ctx, q, mid.UUID(), handle); err != nil {
			return err
		}
		current, err := q.LockPaymentMethodForCustodyRemap(ctx, gen.LockPaymentMethodForCustodyRemapParams{MerchantID: mid.UUID(), ID: pm.ID})
		if err != nil {
			return err
		}
		if !intents.SameCustodianDeletionTarget(current, pm) || current.ErasedAt != nil || current.NetworkTokenID != nil || current.ChargeVia != "pan_proxy" || !slices.Contains([]string{"active", "closed", "replaced", "removed"}, current.Status) {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		if err := payments.RequireCustodianHandleAvailable(ctx, q, mid.UUID(), handle); err != nil {
			return err
		}
		if err := intents.CheckDeletionMethodUnused(ctx, q, mid.UUID(), pm.ID, 0, req.By == payments.ErasureByRetention, h.Clock.Now()); err != nil {
			return err
		}
		aliases, err := q.CountCustodianMethodAliases(ctx, gen.CountCustodianMethodAliasesParams{MerchantID: mid.UUID(), CardVaultID: pm.CustodianID, MethodRef: pm.RailMethodRef, CustomerID: pm.CustomerID})
		if err != nil {
			return err
		}
		if aliases.ForeignCustomers != 0 || aliases.Total != 1 {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		if _, err := q.LockCustodianDeletionAccount(ctx, gen.LockCustodianDeletionAccountParams{MerchantID: mid.UUID(), ID: pm.CustodianID}); err != nil {
			return err
		}
		configuration := merchants.Of(h.DB)
		if configuration == nil {
			return merchants.ErrConfigUnavailable
		}
		account, ok, err := configuration.CustodianScopeByID(ctx, mid, pm.CustodianID)
		if err != nil {
			return err
		}
		if !ok || account.Archived || account.Kind != pm.Custodian {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		tenant := account.AccountID
		if desc.Hosted {
			tenant, ok = strings.CutSuffix(account.AccountID, "/"+mid.UUID().String())
		}
		if !ok || tenant == "" || strings.Contains(tenant, "/") {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		operation, err = store.EnqueueCustodianMethodDelete(ctx, d, intents.EnqueueParams{
			MerchantID: mid.UUID(), Provider: pm.Custodian, CustodianID: pm.CustodianID,
			IntentType: intents.TypeMethodDelete, IdempotencyKey: key, Origin: origin, Actor: actor,
			OriginReason: reason, NextAttemptAt: h.Clock.Now(), Inline: req.Inline,
			Payload: MethodDeletePayload{
				CustomerID: pm.CustomerID, PaymentMethodID: pm.ID,
				Instrument: payments.FreezeCustody(current), TenantID: tenant, Environment: account.Environment,
				ErasedBy: string(req.By), ErasureReason: string(req.Reason),
			},
		})
		if err != nil {
			return err
		}
		if _, err := DecodeMethodDelete(operation); err != nil {
			return err
		}
		return intents.MarkMethodRemovalPending(ctx, q, mid.UUID(), pm.ID, operation.ID, h.Clock.Now())
	})
	return operation, err
}

func (h *MethodDeleteAdapter) checkRemoval(ctx context.Context, in gen.BillingAction, p MethodDeletePayload) error {
	return h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.CustomerID}); err != nil {
			return err
		}
		handle := payments.CustodianHandle{Custodian: *in.CardVaultID, Method: p.Instrument.RailMethodRef}
		if err := payments.LockCustodianHandles(ctx, q, in.MerchantID, handle); err != nil {
			return err
		}
		row, err := q.LockPaymentMethodForCustodyRemap(ctx, gen.LockPaymentMethodForCustodyRemapParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID})
		if err != nil {
			return err
		}
		if row.CustomerID != p.CustomerID || !intents.MethodRemovalMatchesCard(in, row) || p.Instrument.Matches(row) != nil || row.NetworkTokenID != nil || row.ChargeVia != "pan_proxy" {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		aliases, err := q.CountCustodianMethodAliases(ctx, gen.CountCustodianMethodAliasesParams{MerchantID: in.MerchantID, CardVaultID: *in.CardVaultID, MethodRef: p.Instrument.RailMethodRef, CustomerID: p.CustomerID})
		if err != nil {
			return err
		}
		if aliases.ForeignCustomers != 0 || aliases.Total != 1 {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		return intents.CheckDeletionMethodUnused(ctx, q, in.MerchantID, p.PaymentMethodID, 1, p.ErasedBy == string(payments.ErasureByRetention), h.Clock.Now())
	})
}

func (h *MethodDeleteAdapter) resolve(ctx context.Context, in gen.BillingAction, execute bool) intents.Outcome {
	current, err := intents.NewStore(h.DB).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("cannot load accepted platform card removal")
	}
	p, err := DecodeMethodDelete(current)
	if err != nil {
		return intents.Ambiguous("invalid accepted platform card removal")
	}
	if current.Status == intents.StatusSucceeded {
		return intents.Succeeded(nil)
	}
	if current.Status != intents.StatusInFlight && current.Status != intents.StatusUnknownNeedsVerify {
		return intents.Ambiguous("platform card removal is not claimed")
	}
	if err := h.checkRemoval(ctx, current, p); err != nil {
		return intents.Ambiguous("accepted platform card removal no longer matches its card")
	}
	configuration := merchants.Of(h.DB)
	if configuration == nil || h.Methods == nil {
		return intents.Ambiguous("platform vault configuration is unavailable")
	}
	mid := billing.MerchantID(current.MerchantID)
	account, ok, err := configuration.CustodianScopeByID(ctx, mid, *current.CardVaultID)
	if err != nil || !ok || account.Environment != p.Environment {
		return intents.Ambiguous("accepted platform vault account is unavailable")
	}
	cfg, err := configuration.CustodianConfig(ctx, mid, *current.CardVaultID)
	transport := h.Methods.CustodianTransport(p.Instrument.Custodian)
	if err != nil || cfg.AccountID != p.TenantID || cfg.Custodian != p.Instrument.Custodian || transport != nil && cfg.Environment != config.ClassTest {
		return intents.Ambiguous("accepted platform vault binding or credentials are unavailable")
	}
	client, err := ClientForMerchant(ctx, controls.View{DB: h.DB}, billing.MerchantID(current.MerchantID), Config{APIKey: cfg.APIKey, BaseURL: cfg.APIBaseURL, Transport: transport})
	if err != nil {
		return intents.Ambiguous("platform vault client is unavailable")
	}
	tenantID, err := client.TenantID(ctx)
	if err != nil {
		return intents.Ambiguous("platform vault could not confirm the API key's tenant")
	}
	if tenantID != p.TenantID {
		return intents.Ambiguous("platform vault API key belongs to another tenant")
	}
	token, err := client.GetToken(ctx, p.Instrument.RailMethodRef)
	if err != nil && !IsNotFound(err) {
		return intents.Ambiguous("platform vault did not confirm whether the card exists")
	}
	if err == nil {
		if token.ID != p.Instrument.RailMethodRef || token.TenantID != p.TenantID || token.Type != "card" || cfg.Container != "" && (len(token.Containers) != 1 || token.Containers[0] != cfg.Container) {
			return intents.Ambiguous("platform token ownership does not match accepted removal")
		}
		if !execute {
			return intents.Retryable("platform card still exists; retry removal through write controls")
		}
		ctx, err = intents.StartProtectedEffect(ctx, h.DB, current, h.Clock)
		if err != nil {
			return intents.ParkedBeforeEffect(err.Error())
		}
		if err := client.DeleteToken(ctx, token.ID); err != nil && !IsNotFound(err) {
			return intents.Ambiguous("platform vault did not confirm card removal")
		}
	}
	if err := h.complete(ctx, current, p); err != nil {
		return intents.Ambiguous("platform card is absent; local removal is pending")
	}
	return intents.Succeeded(deletionEvidence(p))
}

func deletionEvidence(p MethodDeletePayload) map[string]any {
	return map[string]any{"verified_absent": true, "vendor_method_id": p.Instrument.RailMethodRef}
}

func (h *MethodDeleteAdapter) complete(ctx context.Context, in gen.BillingAction, p MethodDeletePayload) error {
	ctx, cancel := intents.LedgerWriteContext(ctx)
	defer cancel()
	return h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.CustomerID}); err != nil {
			return err
		}
		handle := payments.CustodianHandle{Custodian: *in.CardVaultID, Method: p.Instrument.RailMethodRef}
		if err := payments.LockCustodianHandles(ctx, q, in.MerchantID, handle); err != nil {
			return err
		}
		current, err := q.LockCustodianMethodDelete(ctx, gen.LockCustodianMethodDeleteParams{MerchantID: in.MerchantID, ID: in.ID})
		if err != nil {
			return err
		}
		if !bytes.Equal(current.Payload, in.Payload) || current.CardVaultID == nil || *current.CardVaultID != *in.CardVaultID {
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
		method, err := q.LockPaymentMethodForCustodyRemap(ctx, gen.LockPaymentMethodForCustodyRemapParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID})
		if err != nil {
			return err
		}
		if method.CustomerID != p.CustomerID || !intents.MethodRemovalMatchesCard(in, method) || p.Instrument.Matches(method) != nil {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		by, why := intents.ResolveErasureMetadata(current, p.ErasedBy, p.ErasureReason)
		if err := intents.MarkMethodRemovalErased(ctx, q, in.MerchantID, p.PaymentMethodID, by, why, h.Clock.Now()); err != nil {
			return err
		}
		evidence, err := json.Marshal(deletionEvidence(p))
		if err != nil {
			return err
		}
		n, err := q.CompleteCustodianMethodDelete(ctx, gen.CompleteCustodianMethodDeleteParams{MerchantID: in.MerchantID, ID: in.ID, ClaimToken: claimToken, Evidence: evidence, Now: h.Clock.Now()})
		if err != nil {
			return err
		}
		if n != 1 {
			return intents.ErrClaimLost
		}
		return intents.FinishIntentActionTx(ctx, tx, in, destructive.OutcomeSucceeded)
	})
}

// EraseRetiredCredential deletes a superseded Basis Theory or hosted platform
// token recorded in billing.retired_credentials. A 404 on read or delete
// confirms absence and succeeds idempotently.
func (h *MethodDeleteAdapter) EraseRetiredCredential(ctx context.Context, rc gen.BillingRetiredCredential, _ bool) error {
	desc, ok := custodians.DescriptorOf(rc.Custodian)
	tokenID := strings.TrimSpace(models.DerefStr(rc.RailMethodRef))
	if !ok || desc.CaptureMode != custodians.CaptureTokenIntent || tokenID == "" || h.Methods == nil {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	configuration := merchants.Of(h.DB)
	if configuration == nil {
		return merchants.ErrConfigUnavailable
	}
	mid := billing.MerchantID(rc.MerchantID)
	account, ok, err := configuration.CustodianScopeByID(ctx, mid, rc.CardVaultID)
	if err != nil {
		return err
	}
	if !ok || account.Kind != rc.Custodian {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	if rc.VaultEnvironment != nil && *rc.VaultEnvironment != "" && account.Environment != *rc.VaultEnvironment {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	tenant := account.AccountID
	if desc.Hosted {
		tenant, ok = strings.CutSuffix(account.AccountID, "/"+mid.UUID().String())
		if !ok {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
	}
	if tenant == "" || strings.Contains(tenant, "/") {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	cfg, err := configuration.CustodianConfig(ctx, mid, rc.CardVaultID)
	if err != nil {
		return err
	}
	transport := h.Methods.CustodianTransport(rc.Custodian)
	if cfg.AccountID != tenant || cfg.Custodian != rc.Custodian || (transport != nil && cfg.Environment != config.ClassTest) {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	client, err := ClientForMerchant(ctx, controls.View{DB: h.DB}, mid, Config{APIKey: cfg.APIKey, BaseURL: cfg.APIBaseURL, Transport: transport})
	if err != nil {
		return err
	}
	tenantID, err := client.TenantID(ctx)
	if err != nil {
		return err
	}
	if tenantID != tenant {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	token, err := client.GetToken(ctx, tokenID)
	if err != nil {
		if IsNotFound(err) {
			return nil
		}
		return err
	}
	if token.ID != tokenID || token.TenantID != tenant || token.Type != "card" || (cfg.Container != "" && (len(token.Containers) != 1 || token.Containers[0] != cfg.Container)) {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	if err := client.DeleteToken(ctx, token.ID); err != nil && !IsNotFound(err) {
		return err
	}
	return nil
}

func (h *MethodDeleteAdapter) checkRetiredRelevance(ctx context.Context, in gen.BillingAction) (intents.Relevance, error) {
	p, err := intents.DecodeRetiredCredentialDelete(in)
	if err != nil {
		return intents.SupersededBy("invalid retired credential delete payload: " + err.Error()), nil
	}
	if h.DB == nil {
		return intents.StillRelevant(), nil
	}
	q := h.DB.Gen(ctx)
	rows, err := q.ListRetiredCredentialsByIDs(ctx, gen.ListRetiredCredentialsByIDsParams{
		MerchantID: in.MerchantID,
		Ids:        []uuid.UUID{p.RetiredCredentialID},
	})
	if err != nil {
		return intents.Relevance{}, err
	}
	if len(rows) == 0 {
		return intents.SupersededBy("retired credential is already erased or absent"), nil
	}
	live, err := q.CountLivePaymentMethodsUsingCustodianHandle(ctx, gen.CountLivePaymentMethodsUsingCustodianHandleParams{
		MerchantID:    in.MerchantID,
		CardVaultID:   p.CardVaultID,
		RailMethodRef: p.RailMethodRef,
	})
	if err != nil {
		return intents.Relevance{}, err
	}
	if live > 0 {
		return intents.SupersededBy("retired custodian handle is still used by a live payment method"), nil
	}
	return intents.StillRelevant(), nil
}

func (h *MethodDeleteAdapter) resolveRetired(ctx context.Context, in gen.BillingAction, execute bool) intents.Outcome {
	p, err := intents.DecodeRetiredCredentialDelete(in)
	if err != nil {
		return intents.ParkedBeforeEffect(err.Error())
	}
	q := h.DB.Gen(ctx)
	rows, err := q.ListRetiredCredentialsByIDs(ctx, gen.ListRetiredCredentialsByIDsParams{
		MerchantID: in.MerchantID,
		Ids:        []uuid.UUID{p.RetiredCredentialID},
	})
	if err != nil {
		return intents.Ambiguous("load retired credential: " + err.Error())
	}
	if len(rows) == 0 {
		return intents.CompleteRetiredCredentialDelete(ctx, h.DB, in, p, h.Clock.Now(), map[string]any{"already_erased": true})
	}
	rc := rows[0]
	if execute {
		ctx, err = intents.StartProtectedEffect(ctx, h.DB, in, h.Clock)
		if err != nil {
			return intents.ParkedBeforeEffect(err.Error())
		}
		if err := h.EraseRetiredCredential(ctx, rc, p.BillingEntryOnly); err != nil {
			if errors.Is(err, payments.ErrPaymentMethodDeleteUnsafe) {
				return intents.ParkedBeforeEffect(err.Error())
			}
			return intents.Ambiguous("retired platform/basis_theory token delete failed: " + err.Error())
		}
		return intents.CompleteRetiredCredentialDelete(ctx, h.DB, in, p, h.Clock.Now(), map[string]any{"vendor_method_id": p.RailMethodRef})
	}
	// Verify mode: confirm token is absent without deleting.
	desc, ok := custodians.DescriptorOf(rc.Custodian)
	if !ok || desc.CaptureMode != custodians.CaptureTokenIntent || h.Methods == nil {
		return intents.Ambiguous("retired custodian adapter unavailable for verify")
	}
	configuration := merchants.Of(h.DB)
	if configuration == nil {
		return intents.Ambiguous("merchant configuration unavailable for verify")
	}
	mid := billing.MerchantID(rc.MerchantID)
	account, ok, err := configuration.CustodianScopeByID(ctx, mid, rc.CardVaultID)
	if err != nil || !ok {
		return intents.Ambiguous("retired custodian account unavailable for verify")
	}
	tenant := account.AccountID
	if desc.Hosted {
		tenant, ok = strings.CutSuffix(account.AccountID, "/"+mid.UUID().String())
		if !ok {
			return intents.Ambiguous("retired hosted custodian tenant invalid")
		}
	}
	cfg, err := configuration.CustodianConfig(ctx, mid, rc.CardVaultID)
	if err != nil || cfg.AccountID != tenant {
		return intents.Ambiguous("retired custodian config unavailable or mismatched for verify")
	}
	client, err := ClientForMerchant(ctx, controls.View{DB: h.DB}, mid, Config{APIKey: cfg.APIKey, BaseURL: cfg.APIBaseURL, Transport: h.Methods.CustodianTransport(rc.Custodian)})
	if err != nil {
		return intents.Ambiguous("retired custodian client unavailable: " + err.Error())
	}
	tenantID, err := client.TenantID(ctx)
	if err != nil || tenantID != tenant {
		return intents.Ambiguous("retired custodian tenant mismatch for verify")
	}
	if _, err := client.GetToken(ctx, p.RailMethodRef); err != nil {
		if IsNotFound(err) {
			return intents.CompleteRetiredCredentialDelete(ctx, h.DB, in, p, h.Clock.Now(), map[string]any{"verified_absent": true, "vendor_method_id": p.RailMethodRef})
		}
		return intents.Ambiguous("retired custodian readback failed: " + err.Error())
	}
	return intents.Retryable("retired custodian token still present; retry removal through write controls")
}
