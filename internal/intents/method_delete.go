package intents

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// TypeMethodDelete is the rail-agnostic payment-method removal operation;
// intent.Rail selects the custodian or native-vault adapter.
const TypeMethodDelete = custodians.DeleteMethod

// MethodDeleteAdapter implements one custodian or native vault's card removal
// behavior behind MethodDeleteHandler.
type MethodDeleteAdapter interface {
	Rails() []string
	Refuse(ctx context.Context, pm *models.PaymentMethod) error
	Admit(ctx context.Context, store *Store, pm *models.PaymentMethod) (gen.BillingProviderIntent, error)
	CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error)
	Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome
	Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome
	ValidateRequest(in gen.BillingProviderIntent) error
	MatchesCard(in gen.BillingProviderIntent, pm *models.PaymentMethod) bool
	TargetCard(in gen.BillingProviderIntent) (paymentMethodID, customerID uuid.UUID, ok bool)
	ValidateArchived(in gen.BillingProviderIntent) (paymentMethodID, customerID uuid.UUID, err error)
}

var (
	methodDeleteCodecsMu sync.RWMutex
	methodDeleteCodecs   = map[string]MethodDeleteAdapter{
		string(models.RailNMI): (*nmiMethodDeleteAdapter)(nil),
	}
)

// RegisterMethodDeleteCodec registers a stateless MethodDeleteAdapter for row
// inspection (archive validation, authority checks, request decoding, card
// matching) for each rail/custodian kind returned by adapter.Rails().
func RegisterMethodDeleteCodec(adapter MethodDeleteAdapter) {
	if adapter == nil {
		return
	}
	methodDeleteCodecsMu.Lock()
	defer methodDeleteCodecsMu.Unlock()
	for _, r := range adapter.Rails() {
		rail := strings.ToLower(strings.TrimSpace(r))
		if rail != "" {
			methodDeleteCodecs[rail] = adapter
		}
	}
}

// MethodDeleteHandler dispatches payment-method removals by custodian or rail.
type MethodDeleteHandler struct {
	Policy   BackoffPolicy
	adapters map[string]MethodDeleteAdapter
}

// NewMethodDeleteHandler constructs the payment-method removal handler,
// always wiring the built-in NMI native-vault adapter plus any custodian
// method-delete adapters supplied by the composition root.
func NewMethodDeleteHandler(d *db.DB, rails *payments.RailPaymentMethodService, clock clockwork.Clock, extra ...MethodDeleteAdapter) *MethodDeleteHandler {
	clock = timeutil.FirstClock(clock)
	adapters := make([]MethodDeleteAdapter, 0, 1+len(extra))
	adapters = append(adapters, newNMIMethodDeleteAdapter(d, rails, clock))
	adapters = append(adapters, extra...)
	return newMethodDeleteHandler(DefaultBackoff, adapters...)
}

func newMethodDeleteHandler(policy BackoffPolicy, adapters ...MethodDeleteAdapter) *MethodDeleteHandler {
	byRail := make(map[string]MethodDeleteAdapter, len(adapters))
	for _, a := range adapters {
		if a == nil {
			panic("intents: newMethodDeleteHandler(nil adapter)")
		}
		for _, r := range a.Rails() {
			rail := strings.ToLower(strings.TrimSpace(r))
			if rail == "" {
				panic("intents: newMethodDeleteHandler(empty rail)")
			}
			if _, dup := byRail[rail]; dup {
				panic("intents: duplicate method delete adapter for rail " + rail)
			}
			byRail[rail] = a
		}
		RegisterMethodDeleteCodec(a)
	}
	return &MethodDeleteHandler{Policy: policy, adapters: byRail}
}

var (
	_ Handler              = (*MethodDeleteHandler)(nil)
	_ OperatorResolver     = (*MethodDeleteHandler)(nil)
	_ UnsentResolver       = (*MethodDeleteHandler)(nil)
	_ resolveSupport       = (*MethodDeleteHandler)(nil)
	_ unsentResolveSupport = (*MethodDeleteHandler)(nil)
	_ cardRemoval          = (*MethodDeleteHandler)(nil)
	_ prunePolicy          = (*MethodDeleteHandler)(nil)
)

func (h *MethodDeleteHandler) adapter(rail string) (MethodDeleteAdapter, bool) {
	a, ok := h.adapters[strings.ToLower(strings.TrimSpace(rail))]
	return a, ok
}

func (h *MethodDeleteHandler) Type() string               { return TypeMethodDelete }
func (*MethodDeleteHandler) CommitsTerminalOutcome() bool { return true }
func (*MethodDeleteHandler) PrunePolicy() (bool, bool)    { return true, true }
func (h *MethodDeleteHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func (h *MethodDeleteHandler) CheckRelevance(ctx context.Context, intent gen.BillingProviderIntent) (Relevance, error) {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return StillRelevant(), nil
	}
	return adapter.CheckRelevance(ctx, intent)
}

func (h *MethodDeleteHandler) Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return parkedBeforeEffect(fmt.Sprintf("unsupported payment-method delete rail %q", intent.Rail))
	}
	return adapter.Execute(ctx, intent)
}

func (h *MethodDeleteHandler) Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Ambiguous(fmt.Sprintf("unsupported payment-method delete rail %q", intent.Rail))
	}
	return adapter.Verify(ctx, intent)
}

func (h *MethodDeleteHandler) SupportsResolve(in gen.BillingProviderIntent) bool {
	adapter, ok := h.adapter(in.Rail)
	if !ok {
		return false
	}
	_, ok = adapter.(OperatorResolver)
	return ok
}

func (h *MethodDeleteHandler) Resolve(ctx context.Context, intent gen.BillingProviderIntent, resolution Resolution) (Outcome, error) {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Outcome{}, fmt.Errorf("%w: %s", ErrResolutionUnsupported, intent.IntentType)
	}
	resolver, ok := adapter.(OperatorResolver)
	if !ok {
		return Outcome{}, fmt.Errorf("%w: %s", ErrResolutionUnsupported, intent.IntentType)
	}
	return resolver.Resolve(ctx, intent, resolution)
}

func (h *MethodDeleteHandler) SupportsUnsentResolve(in gen.BillingProviderIntent) bool {
	adapter, ok := h.adapter(in.Rail)
	if !ok {
		return false
	}
	_, ok = adapter.(UnsentResolver)
	return ok
}

func (h *MethodDeleteHandler) ResolveUnsent(ctx context.Context, intent gen.BillingProviderIntent, resolution Resolution) (Outcome, error) {
	adapter, ok := h.adapter(intent.Rail)
	if !ok {
		return Outcome{}, fmt.Errorf("%w (status=%s)", ErrResolutionNotUnknown, intent.Status)
	}
	resolver, ok := adapter.(UnsentResolver)
	if !ok {
		return Outcome{}, fmt.Errorf("%w (status=%s)", ErrResolutionNotUnknown, intent.Status)
	}
	return resolver.ResolveUnsent(ctx, intent, resolution)
}

func (h *MethodDeleteHandler) refuse(ctx context.Context, pm *models.PaymentMethod) error {
	adapter, ok := h.adapter(custodians.Normalize(pm.Custodian))
	if !ok {
		return fmt.Errorf("card removal from a %s vault is not wired", pm.Custodian)
	}
	return adapter.Refuse(ctx, pm)
}

func (h *MethodDeleteHandler) admit(ctx context.Context, store *Store, pm *models.PaymentMethod) (gen.BillingProviderIntent, error) {
	adapter, ok := h.adapter(custodians.Normalize(pm.Custodian))
	if !ok {
		return gen.BillingProviderIntent{}, fmt.Errorf("card removal from a %s vault is not wired", pm.Custodian)
	}
	return adapter.Admit(ctx, store, pm)
}

// methodDeleteCodec returns a stateless adapter for pure row inspection
// (archive validation, authority checks, card matching) without a DB or handler.
func methodDeleteCodec(rail string) (MethodDeleteAdapter, bool) {
	methodDeleteCodecsMu.RLock()
	defer methodDeleteCodecsMu.RUnlock()
	a, ok := methodDeleteCodecs[strings.ToLower(strings.TrimSpace(rail))]
	return a, ok
}

// EnqueueCustodianMethodDelete records an already-admitted custodian
// payment-method removal inside the caller's admission transaction.
func (s *Store) EnqueueCustodianMethodDelete(ctx context.Context, txdb *db.DB, p EnqueueParams) (gen.BillingProviderIntent, error) {
	if p.IntentType != TypeMethodDelete || p.CustodianID == uuid.Nil {
		return gen.BillingProviderIntent{}, errors.New("custodian method delete enqueue requires custodian scope")
	}
	return s.withTxDB(txdb).enqueue(ctx, p)
}

// WithTxDB rebinds this Store onto a transaction-scoped DB.
func (s *Store) WithTxDB(txdb *db.DB) *Store {
	return s.withTxDB(txdb)
}
