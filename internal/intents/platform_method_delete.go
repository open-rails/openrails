package intents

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
	"github.com/open-rails/openrails/internal/integrations/basistheory"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

type PlatformMethodDeletePayload struct {
	CustomerID      uuid.UUID               `json:"customer_id"`
	PaymentMethodID uuid.UUID               `json:"payment_method_id"`
	Instrument      charge.FrozenInstrument `json:"instrument"`
	TenantID        string                  `json:"tenant_id"`
	Environment     string                  `json:"environment"`
}

func DecodePlatformMethodDelete(in gen.BillingProviderIntent) (PlatformMethodDeletePayload, error) {
	var p PlatformMethodDeletePayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		return p, err
	}
	if in.ID == uuid.Nil ||
		in.MerchantID == uuid.Nil ||
		in.IntentType != TypeMethodDelete ||
		in.Rail != p.Instrument.Custodian ||
		in.PspID != nil ||
		in.SubscriptionID != nil ||
		in.PaymentID != nil ||
		in.PriceID != nil ||
		(in.Origin != string(OriginUser) && in.Origin != string(OriginAdmin)) ||
		in.CustodianID == nil ||
		*in.CustodianID == uuid.Nil ||
		p.CustomerID == uuid.Nil ||
		p.PaymentMethodID == uuid.Nil ||
		custodians.ProtocolOf(p.Instrument.Custodian) != custodians.ProtocolBasisTheory ||
		p.Instrument.CustodianID != *in.CustodianID ||
		p.Instrument.PSPID != uuid.Nil ||
		p.Instrument.Mandate != nil ||
		p.Instrument.RailCustomerRef != "" ||
		p.Instrument.RailMethodRef == "" ||
		strings.TrimSpace(p.TenantID) == "" ||
		strings.Contains(p.TenantID, "/") ||
		p.Environment != "test" && p.Environment != "live" ||
		!methodDeleteKeyMatches(in.IdempotencyKey, p.PaymentMethodID) {
		return p, paymentmethods.ErrPaymentMethodDeleteUnsafe
	}
	return p, p.Instrument.ValidateCustody()
}

type platformMethodDeleteAdapter struct {
	DB      *db.DB
	Methods *paymentmethods.RailPaymentMethodService
	Clock   clockwork.Clock
}

var _ MethodDeleteAdapter = (*platformMethodDeleteAdapter)(nil)

func newPlatformMethodDeleteAdapter(d *db.DB, rails *paymentmethods.RailPaymentMethodService, clock clockwork.Clock) *platformMethodDeleteAdapter {
	return &platformMethodDeleteAdapter{DB: d, Methods: rails, Clock: timeutil.FirstClock(clock)}
}

func (*platformMethodDeleteAdapter) Rails() []string {
	return []string{models.CustodianPlatform, models.CustodianBasisTheory}
}
func (*platformMethodDeleteAdapter) Refuse(context.Context, *models.PaymentMethod) error { return nil }
func (*platformMethodDeleteAdapter) CheckRelevance(context.Context, gen.BillingProviderIntent) (Relevance, error) {
	return StillRelevant(), nil
}
func (*platformMethodDeleteAdapter) MatchesCard(in gen.BillingProviderIntent, pm *models.PaymentMethod) bool {
	p, err := DecodePlatformMethodDelete(in)
	return err == nil && p.PaymentMethodID == pm.ID && p.CustomerID == pm.CustomerID
}
func (*platformMethodDeleteAdapter) TargetCard(in gen.BillingProviderIntent) (uuid.UUID, uuid.UUID, bool) {
	p, err := DecodePlatformMethodDelete(in)
	if err != nil {
		return uuid.Nil, uuid.Nil, false
	}
	return p.PaymentMethodID, p.CustomerID, true
}
func (*platformMethodDeleteAdapter) ValidateArchived(in gen.BillingProviderIntent) (uuid.UUID, uuid.UUID, error) {
	invalid := errors.New("invalid terminal payment-method deletion")
	p, err := DecodePlatformMethodDelete(in)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	var receipt struct {
		Absent bool   `json:"verified_absent"`
		Method string `json:"vendor_method_id"`
	}
	if json.Unmarshal(in.ResultEvidence, &receipt) != nil || !receipt.Absent || receipt.Method != p.Instrument.RailMethodRef || !deletedMethodActorMatches(in, p.CustomerID) {
		return uuid.Nil, uuid.Nil, invalid
	}
	return p.PaymentMethodID, p.CustomerID, nil
}
func (h *platformMethodDeleteAdapter) Verify(ctx context.Context, in gen.BillingProviderIntent) Outcome {
	return h.resolve(ctx, in, false)
}
func (h *platformMethodDeleteAdapter) Execute(ctx context.Context, in gen.BillingProviderIntent) Outcome {
	return h.resolve(ctx, in, true)
}

func (h *platformMethodDeleteAdapter) resolve(ctx context.Context, in gen.BillingProviderIntent, execute bool) Outcome {
	current, err := NewStore(h.DB).Get(ctx, in.ID)
	if err != nil {
		return Ambiguous("cannot load accepted platform card removal")
	}
	p, err := DecodePlatformMethodDelete(current)
	if err != nil {
		return Ambiguous("invalid accepted platform card removal")
	}
	if current.Status == StatusSucceeded {
		return Succeeded(nil)
	}
	if current.Status != StatusInFlight && current.Status != StatusUnknownNeedsVerify {
		return Ambiguous("platform card removal is not claimed")
	}
	if err := h.checkRemoval(ctx, current, p); err != nil {
		return Ambiguous("accepted platform card removal no longer matches its card")
	}
	configuration := merchants.Of(h.DB)
	if configuration == nil || h.Methods == nil {
		return Ambiguous("platform vault configuration is unavailable")
	}
	mid := billing.MerchantID(current.MerchantID)
	account, ok, err := configuration.CustodianScopeByID(ctx, mid, *current.CustodianID)
	if err != nil || !ok || account.Environment != p.Environment {
		return Ambiguous("accepted platform vault account is unavailable")
	}
	cfg, err := configuration.BasisTheoryCustodianConfig(ctx, mid, *current.CustodianID)
	transport := h.Methods.CustodianTransport(p.Instrument.Custodian)
	if err != nil || cfg.AccountID != p.TenantID || cfg.Custodian != p.Instrument.Custodian || transport != nil && cfg.Environment != config.ClassTest {
		return Ambiguous("accepted platform vault binding or credentials are unavailable")
	}
	client, err := railresolve.BasisTheoryClient(ctx, controls.View{DB: h.DB}, billing.MerchantID(current.MerchantID), basistheory.Config{APIKey: cfg.APIKey, BaseURL: cfg.APIBaseURL, Transport: transport})
	if err != nil {
		return Ambiguous("platform vault client is unavailable")
	}
	tenantID, err := client.TenantID(ctx)
	if err != nil {
		return Ambiguous("platform vault could not confirm the API key's tenant")
	}
	if tenantID != p.TenantID {
		return Ambiguous("platform vault API key belongs to another tenant")
	}
	token, err := client.GetToken(ctx, p.Instrument.RailMethodRef)
	if err != nil && !basistheory.IsNotFound(err) {
		return Ambiguous("platform vault did not confirm whether the card exists")
	}
	if err == nil {
		if token.ID != p.Instrument.RailMethodRef || token.TenantID != p.TenantID || token.Type != "card" || cfg.Container != "" && (len(token.Containers) != 1 || token.Containers[0] != cfg.Container) {
			return Ambiguous("platform token ownership does not match accepted removal")
		}
		if !execute {
			return Retryable("platform card still exists; retry removal through write controls")
		}
		ctx, err = startProtectedEffect(ctx, h.DB, current, h.Clock)
		if err != nil {
			return parkedBeforeEffect(err.Error())
		}
		if err := client.DeleteToken(ctx, token.ID); err != nil && !basistheory.IsNotFound(err) {
			return Ambiguous("platform vault did not confirm card removal")
		}
	}
	if err := h.complete(ctx, current, p); err != nil {
		return Ambiguous("platform card is absent; local removal is pending")
	}
	return Succeeded(platformDeletionEvidence(p))
}

func platformDeletionEvidence(p PlatformMethodDeletePayload) map[string]any {
	return map[string]any{"verified_absent": true, "vendor_method_id": p.Instrument.RailMethodRef}
}

func (h *platformMethodDeleteAdapter) complete(ctx context.Context, in gen.BillingProviderIntent, p PlatformMethodDeletePayload) error {
	ctx, cancel := LedgerWriteContext(ctx)
	defer cancel()
	return h.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: in.MerchantID, ID: p.CustomerID}); err != nil {
			return err
		}
		handle := paymentmethods.CustodianHandle{Custodian: *in.CustodianID, Method: p.Instrument.RailMethodRef}
		if err := paymentmethods.LockCustodianHandles(ctx, q, in.MerchantID, handle); err != nil {
			return err
		}
		current, err := q.LockCustodianMethodDelete(ctx, gen.LockCustodianMethodDeleteParams{MerchantID: in.MerchantID, ID: in.ID})
		if err != nil {
			return err
		}
		if !bytes.Equal(current.Payload, in.Payload) || current.CustodianID == nil || *current.CustodianID != *in.CustodianID {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		if current.Status == StatusSucceeded {
			return nil
		}
		method, err := q.LockPaymentMethodForCustodyRemap(ctx, gen.LockPaymentMethodForCustodyRemapParams{MerchantID: in.MerchantID, ID: p.PaymentMethodID})
		if err != nil {
			return err
		}
		if method.CustomerID != p.CustomerID || !removalOf(in, method) || p.Instrument.Matches(method) != nil {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		if err := removalErased(ctx, q, in.MerchantID, p.PaymentMethodID, h.Clock.Now()); err != nil {
			return err
		}
		evidence, err := json.Marshal(platformDeletionEvidence(p))
		if err != nil {
			return err
		}
		n, err := q.CompleteCustodianMethodDelete(ctx, gen.CompleteCustodianMethodDeleteParams{MerchantID: in.MerchantID, ID: in.ID, Evidence: evidence, Now: h.Clock.Now()})
		if err != nil {
			return err
		}
		if n != 1 {
			return paymentmethods.ErrPaymentMethodDeleteUnsafe
		}
		return finishIntentActionTx(ctx, tx, in, destructive.OutcomeSucceeded)
	})
}
