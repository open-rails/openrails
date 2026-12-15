package hyperswitch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// MethodDeletePayload freezes a HyperSwitch card removal or alias detachment.
type MethodDeletePayload struct {
	CustomerID      uuid.UUID                 `json:"customer_id"`
	PaymentMethodID uuid.UUID                 `json:"payment_method_id"`
	Instrument      payments.FrozenInstrument `json:"instrument"`
	Binding         Binding                   `json:"binding"`
	Environment     string                    `json:"environment"`
	DetachOnly      bool                      `json:"detach_only"`
	ErasedBy        string                    `json:"erased_by,omitempty"`
	ErasureReason   string                    `json:"erasure_reason,omitempty"`
}

// DecodeMethodDelete validates and decodes a HyperSwitch card removal intent.
func DecodeMethodDelete(in gen.BillingAction) (MethodDeletePayload, error) {
	var p MethodDeletePayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, err
	}
	if in.ID == uuid.Nil || in.MerchantID == uuid.Nil || in.IntentType != intents.TypeMethodDelete || in.Rail != models.CustodianHyperSwitch || in.PspID != nil || in.SubscriptionID != nil || in.PaymentID != nil || in.PriceID != nil || (in.Origin != string(intents.OriginUser) && in.Origin != string(intents.OriginAdmin) && in.Origin != string(intents.OriginSystem)) || in.CardVaultID == nil || p.CustomerID == uuid.Nil || p.PaymentMethodID == uuid.Nil || p.Instrument.Custodian != models.CustodianHyperSwitch || p.Instrument.CustodianID != *in.CardVaultID || p.Instrument.RailCustomerRef == "" || p.Instrument.RailMethodRef == "" || p.Environment != "test" && p.Environment != "live" || !intents.MethodDeleteKeyMatches(in.IdempotencyKey, p.PaymentMethodID) {
		return p, payments.ErrPaymentMethodDeleteUnsafe
	}
	if err := p.Instrument.ValidateCustody(); err != nil {
		return p, err
	}
	return p, p.Binding.Validate()
}

// MethodDeleteAdapter executes and validates HyperSwitch payment-method
// removals. The native DELETE contract alone permits exact retries after
// uncertainty. Only a later explicit request can repeat it through the
// mutation gates.
type MethodDeleteAdapter struct {
	DB       *db.DB
	Config   *billing.Config
	ConfigFn func() *billing.Config
	Clock    clockwork.Clock
}

var _ intents.MethodDeleteAdapter = (*MethodDeleteAdapter)(nil)

// NewMethodDeleteAdapter constructs the HyperSwitch method-delete adapter.
func NewMethodDeleteAdapter(d *db.DB, cfg *billing.Config, clock clockwork.Clock) *MethodDeleteAdapter {
	return &MethodDeleteAdapter{DB: d, Config: cfg, Clock: timeutil.FirstClock(clock)}
}

func (h *MethodDeleteAdapter) effectiveConfig() *billing.Config {
	if h == nil {
		return nil
	}
	if h.ConfigFn != nil {
		if cfg := h.ConfigFn(); cfg != nil {
			return cfg
		}
	}
	return h.Config
}

func (*MethodDeleteAdapter) Rails() []string { return []string{models.CustodianHyperSwitch} }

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
		Deleted  bool   `json:"physically_deleted"`
		Detached bool   `json:"detached"`
		Method   string `json:"vendor_method_id"`
	}
	if json.Unmarshal(in.ResultEvidence, &receipt) != nil || receipt.Detached != p.DetachOnly || receipt.Deleted == p.DetachOnly || receipt.Method != p.Instrument.RailMethodRef {
		return uuid.Nil, uuid.Nil, invalid
	}
	if !intents.DeletedMethodActorMatches(in, p.CustomerID) {
		return uuid.Nil, uuid.Nil, invalid
	}
	return p.PaymentMethodID, p.CustomerID, nil
}

func (h *MethodDeleteAdapter) Verify(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if intents.IsRetiredCredentialDelete(in) {
		return h.resolveRetired(ctx, in, false)
	}
	current, err := intents.NewStore(h.DB).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("cannot load accepted deletion")
	}
	p, err := DecodeMethodDelete(current)
	if err != nil {
		return intents.Ambiguous("invalid accepted deletion")
	}
	if current.Status == intents.StatusSucceeded {
		return intents.Succeeded(nil)
	}
	if err := h.checkRemoval(ctx, current, p); err != nil {
		return intents.Ambiguous("accepted deletion no longer matches its card")
	}
	if p.DetachOnly {
		if err := h.complete(ctx, current, p); err != nil {
			return intents.Ambiguous("local alias detachment pending")
		}
		return intents.Succeeded(deletionEvidence(p))
	}
	cfg := h.effectiveConfig()
	if cfg == nil {
		return intents.Ambiguous("custodian deletion config is unavailable")
	}
	configuration := merchants.Of(h.DB)
	if configuration == nil {
		return intents.Ambiguous("merchant configuration is unavailable")
	}
	row, ok, err := configuration.CustodianScopeByID(ctx, billing.MerchantID(current.MerchantID), *current.CardVaultID)
	if err != nil || !ok || row.Environment != p.Environment {
		return intents.Ambiguous("accepted custodian account is unavailable")
	}
	binding, err := deletionBinding(row, cfg)
	if err != nil || binding != p.Binding {
		return intents.Ambiguous("accepted custodian binding changed")
	}
	client, err := ClientForCustodian(ctx, cfg, controls.View{DB: h.DB}, billing.MerchantID(current.MerchantID), row)
	if err != nil {
		return intents.Ambiguous("accepted custodian credentials are unavailable")
	}
	if err := client.CheckDeleteContract(ctx); err != nil {
		return intents.Ambiguous("custodian native deletion contract unavailable")
	}
	_, err = client.GetMethod(ctx, p.Instrument.RailMethodRef, p.Instrument.RailCustomerRef)
	if errors.Is(err, ErrNotFound) {
		if err := h.complete(ctx, current, p); err != nil {
			return intents.Ambiguous("custodian card is absent; local completion pending")
		}
		return intents.Succeeded(deletionEvidence(p))
	}
	if err != nil {
		return intents.Ambiguous("custodian readback failed: " + err.Error())
	}
	return intents.Retryable("payment method still present at custodian; retry deletion through write gates")
}

func deletionBinding(row merchants.CustodianScope, cfg *billing.Config) (Binding, error) {
	if cfg == nil || cfg.HyperSwitch == (billing.HyperSwitchConfig{}) || row.Kind != models.CustodianHyperSwitch || row.Environment == config.ClassLive && config.HyperSwitchFixture(cfg) {
		return Binding{}, ErrBinding
	}
	parsed, err := custodians.ParseSettings(row.Kind, row.Settings)
	if err != nil {
		return Binding{}, err
	}
	base, err := CanonicalDeploymentURL(cfg.HyperSwitch.APIBaseURL)
	if err != nil {
		return Binding{}, err
	}
	b := Binding{AccountID: row.AccountID, ProfileID: parsed.ProfileID, APIBaseURL: base}
	return b, b.Validate()
}

func (h *MethodDeleteAdapter) Admit(ctx context.Context, store *intents.Store, req payments.EraseRequest) (gen.BillingAction, error) {
	var operation gen.BillingAction
	mid, err := merchant.Require(ctx)
	if err != nil {
		return operation, err
	}
	pm := req.PaymentMethod
	cfg := h.effectiveConfig()
	if pm == nil || pm.CustomerID == uuid.Nil || pm.Custodian != models.CustodianHyperSwitch || pm.CustodianID == uuid.Nil || pm.RailCustomerRef == "" || pm.RailMethodRef == "" || cfg == nil {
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
		if !intents.SameCustodianDeletionTarget(current, pm) || current.ErasedAt != nil || current.NetworkTokenID != nil || current.ChargeVia != "pan_proxy" {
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
		if aliases.ForeignCustomers != 0 || aliases.Total == 0 {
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
		if !ok {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		binding, err := deletionBinding(account, cfg)
		if err != nil {
			return errors.Join(payments.ErrPaymentMethodProviderUnavailable, err)
		}
		operation, err = store.EnqueueCustodianMethodDelete(ctx, d, intents.EnqueueParams{
			MerchantID: mid.UUID(), Provider: models.CustodianHyperSwitch, CustodianID: pm.CustodianID,
			IntentType: intents.TypeMethodDelete, IdempotencyKey: key, Origin: origin, Actor: actor,
			OriginReason: reason, NextAttemptAt: h.Clock.Now(), Inline: req.Inline,
			Payload: MethodDeletePayload{
				CustomerID: pm.CustomerID, PaymentMethodID: pm.ID, DetachOnly: aliases.Total > 1,
				Instrument: payments.FreezeCustody(current), Binding: binding, Environment: account.Environment,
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
		if row.CustomerID != p.CustomerID || !intents.MethodRemovalMatchesCard(in, row) || p.Instrument.Matches(row) != nil {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		aliases, err := q.CountCustodianMethodAliases(ctx, gen.CountCustodianMethodAliasesParams{MerchantID: in.MerchantID, CardVaultID: *in.CardVaultID, MethodRef: p.Instrument.RailMethodRef, CustomerID: p.CustomerID})
		if err != nil {
			return err
		}
		if aliases.ForeignCustomers != 0 || (!p.DetachOnly && aliases.Total != 1) || (p.DetachOnly && aliases.Total < 2) {
			return payments.ErrPaymentMethodDeleteUnsafe
		}
		return intents.CheckDeletionMethodUnused(ctx, q, in.MerchantID, p.PaymentMethodID, 1, p.ErasedBy == string(payments.ErasureByRetention), h.Clock.Now())
	})
}

func (h *MethodDeleteAdapter) Execute(ctx context.Context, in gen.BillingAction) intents.Outcome {
	if intents.IsRetiredCredentialDelete(in) {
		return h.resolveRetired(ctx, in, true)
	}
	current, err := intents.NewStore(h.DB).Get(ctx, in.ID)
	if err != nil {
		return intents.Ambiguous("cannot load accepted deletion")
	}
	p, err := DecodeMethodDelete(current)
	if err != nil {
		return intents.Ambiguous("invalid accepted deletion")
	}
	if current.Status == intents.StatusSucceeded {
		return intents.Succeeded(nil)
	}
	if current.Status != intents.StatusInFlight && current.Status != intents.StatusUnknownNeedsVerify {
		return intents.Ambiguous("deletion is not claimed")
	}
	cfg := h.effectiveConfig()
	if cfg == nil {
		return intents.ParkedBeforeEffect("custodian deletion is unavailable")
	}
	if err := h.checkRemoval(ctx, current, p); err != nil {
		return intents.ParkedBeforeEffect("accepted deletion no longer matches its card")
	}
	if p.DetachOnly {
		ctx, err = intents.StartProtectedEffect(ctx, h.DB, current, h.Clock)
		if err != nil {
			return intents.ParkedBeforeEffect(err.Error())
		}
		if err := h.complete(ctx, current, p); err != nil {
			return intents.Ambiguous("local alias detachment pending")
		}
		return intents.Succeeded(deletionEvidence(p))
	}
	configuration := merchants.Of(h.DB)
	if configuration == nil {
		return intents.ParkedBeforeEffect("merchant configuration is unavailable")
	}
	row, ok, err := configuration.CustodianScopeByID(ctx, billing.MerchantID(current.MerchantID), *current.CardVaultID)
	if err != nil || !ok || row.Environment != p.Environment {
		return intents.ParkedBeforeEffect("accepted custodian account is unavailable")
	}
	binding, err := deletionBinding(row, cfg)
	if err != nil || binding != p.Binding {
		return intents.ParkedBeforeEffect("accepted custodian binding changed")
	}
	client, err := ClientForCustodian(ctx, cfg, controls.View{DB: h.DB}, billing.MerchantID(current.MerchantID), row)
	if err != nil {
		return intents.ParkedBeforeEffect("accepted custodian credentials are unavailable")
	}
	ctx, err = intents.StartProtectedEffect(ctx, h.DB, current, h.Clock)
	if err != nil {
		return intents.ParkedBeforeEffect(err.Error())
	}
	if err := client.DeleteMethod(ctx, p.Instrument.RailMethodRef); err != nil && !errors.Is(err, ErrNotFound) {
		if errors.Is(err, ErrUnknown) {
			return intents.Ambiguous("exact native deletion outcome unknown; will verify")
		}
		return intents.ParkedBeforeEffect("native deletion capability is unavailable")
	}
	if err := h.complete(ctx, current, p); err != nil {
		return intents.Ambiguous("native deletion completed; local completion pending")
	}
	return intents.Succeeded(deletionEvidence(p))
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
		evidence, _ := json.Marshal(deletionEvidence(p))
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

func deletionEvidence(p MethodDeletePayload) map[string]any {
	key := "physically_deleted"
	if p.DetachOnly {
		key = "detached"
	}
	return map[string]any{key: true, "vendor_method_id": p.Instrument.RailMethodRef}
}

// EraseRetiredCredential deletes a superseded HyperSwitch payment method
// recorded in billing.retired_credentials. Treating 404 as absent makes retries
// idempotent.
func (h *MethodDeleteAdapter) EraseRetiredCredential(ctx context.Context, rc gen.BillingRetiredCredential, _ bool) error {
	methodRef := strings.TrimSpace(models.DerefStr(rc.RailMethodRef))
	if rc.Custodian != models.CustodianHyperSwitch || methodRef == "" {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	cfg := h.effectiveConfig()
	if cfg == nil {
		return errors.New("custodian deletion config is unavailable")
	}
	configuration := merchants.Of(h.DB)
	if configuration == nil {
		return merchants.ErrConfigUnavailable
	}
	mid := billing.MerchantID(rc.MerchantID)
	row, ok, err := configuration.CustodianScopeByID(ctx, mid, rc.CardVaultID)
	if err != nil {
		return err
	}
	if !ok || row.Kind != models.CustodianHyperSwitch {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	if rc.VaultEnvironment != nil && *rc.VaultEnvironment != "" && row.Environment != *rc.VaultEnvironment {
		return payments.ErrPaymentMethodDeleteUnsafe
	}
	if _, err := deletionBinding(row, cfg); err != nil {
		return err
	}
	client, err := ClientForCustodian(ctx, cfg, controls.View{DB: h.DB}, mid, row)
	if err != nil {
		return err
	}
	if err := client.CheckDeleteContract(ctx); err != nil {
		return err
	}
	if err := client.DeleteMethod(ctx, methodRef); err != nil && !errors.Is(err, ErrNotFound) {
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
		return intents.SupersededBy("retired hyperswitch handle is still used by a live payment method"), nil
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
			if errors.Is(err, ErrUnknown) {
				return intents.Ambiguous("retired hyperswitch delete outcome unknown; will verify")
			}
			return intents.ParkedBeforeEffect("retired hyperswitch delete failed: " + err.Error())
		}
		return intents.CompleteRetiredCredentialDelete(ctx, h.DB, in, p, h.Clock.Now(), map[string]any{"vendor_method_id": p.RailMethodRef})
	}
	cfg := h.effectiveConfig()
	configuration := merchants.Of(h.DB)
	if cfg == nil || configuration == nil {
		return intents.Ambiguous("retired hyperswitch config unavailable for verify")
	}
	mid := billing.MerchantID(rc.MerchantID)
	row, ok, err := configuration.CustodianScopeByID(ctx, mid, rc.CardVaultID)
	if err != nil || !ok {
		return intents.Ambiguous("retired hyperswitch account unavailable for verify")
	}
	client, err := ClientForCustodian(ctx, cfg, controls.View{DB: h.DB}, mid, row)
	if err != nil {
		return intents.Ambiguous("retired hyperswitch client unavailable for verify")
	}
	if _, err := client.GetMethod(ctx, p.RailMethodRef, p.RailCustomerRef); err != nil {
		if errors.Is(err, ErrNotFound) {
			return intents.CompleteRetiredCredentialDelete(ctx, h.DB, in, p, h.Clock.Now(), map[string]any{"verified_absent": true, "vendor_method_id": p.RailMethodRef})
		}
		return intents.Ambiguous("retired hyperswitch readback failed: " + err.Error())
	}
	return intents.Retryable("retired hyperswitch method still present; retry removal through write controls")
}
