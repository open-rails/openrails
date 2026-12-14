package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// intents.TypeNMICardVault vaults a card the server itself received (under
// deployment pci_compliance: saq_d). The card is never stored, so the write cannot be replayed: the
// cardVaultSettle is how long a vault the gateway does not show may still be
// arriving: past the gateway's own mutation deadline. cardVaultAttendance is
// how long the request that carried the card has the operation to itself
// before a worker looks at it; a worker has no card and can only settle.
const (
	cardVaultSettle     = 2 * time.Minute
	cardVaultAttendance = time.Minute
)

type cardVaultBillingKey struct{}

// withCardVaultBilling carries the billing identity sent beside the card to
// the run that sends it; like the card, it is not part of the intent.
func withCardVaultBilling(ctx context.Context, billing nmiint.CreateCustomerVaultData) context.Context {
	return context.WithValue(ctx, cardVaultBillingKey{}, billing)
}

type NMICardVaultHandler struct {
	DB       *db.DB
	Posture  intents.ModeView
	Resolver NMIClientResolver
	Store    *intents.Store
	Clock    clockwork.Clock
	Policy   intents.BackoffPolicy
}

func NewNMICardVaultHandler(d *db.DB, resolver NMIClientResolver, store *intents.Store, posture intents.ModeView, clock clockwork.Clock) *NMICardVaultHandler {
	return &NMICardVaultHandler{DB: d, Resolver: resolver, Store: store, Posture: posture, Clock: clock, Policy: intents.DefaultBackoff}
}

func (h *NMICardVaultHandler) Type() string                         { return intents.TypeNMICardVault }
func (h *NMICardVaultHandler) Backoff(attempts int32) time.Duration { return h.Policy.Delay(attempts) }
func (h *NMICardVaultHandler) PruneTerminalPayload() bool           { return true }
func (h *NMICardVaultHandler) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	return h.advance(ctx, intent, false)
}
func (h *NMICardVaultHandler) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	return h.advance(ctx, intent, true)
}
func (h *NMICardVaultHandler) CheckRelevance(context.Context, gen.BillingAction) (intents.Relevance, error) {
	return intents.StillRelevant(), nil
}

func (h *NMICardVaultHandler) now() time.Time { return timeutil.FirstClock(h.Clock).Now() }

// reenterCard ends a vaulting that cannot be established or repeated.
func reenterCard(reason string) intents.Outcome {
	return intents.TerminalWithEvidence(reason, map[string]any{"retokenize": true})
}

func (h *NMICardVaultHandler) advance(ctx context.Context, intent gen.BillingAction, verifying bool) intents.Outcome {
	var payload intents.NMICardVaultPayload
	if err := json.Unmarshal(intent.Payload, &payload); err != nil || payload.PaymentMethodID == uuid.Nil || !payload.Card.Complete() {
		return intents.Terminal("nmi card vault payload is incomplete")
	}
	var progress struct {
		SubmittedAt *time.Time `json:"submitted_at"`
	}
	if len(intent.ResultEvidence) > 0 {
		if err := json.Unmarshal(intent.ResultEvidence, &progress); err != nil {
			return intents.Terminal("decode nmi card vault progress: " + err.Error())
		}
	}
	if h.Resolver == nil || intent.PspID == nil {
		return intents.Parked("card vault client resolver not wired")
	}
	client, ok, err := h.Resolver.ResolveNMIClient(ctx, intent.MerchantID, intent.PspID)
	if err != nil {
		return intents.ParkedOn(fmt.Sprintf("nmi client not configured for provider %q: %v", intent.Rail, err), err)
	}
	if !ok || client == nil {
		return intents.Parked(fmt.Sprintf("nmi client not configured for provider %q", intent.Rail))
	}
	vault, billingEntry := intents.CardVaultID(intent.ID), intents.CardBillingID(intent.ID)

	// The card rides the request that carried it. A run without one (a worker
	// resuming the operation) has nothing to send and only settles.
	card := cardguard.CardFrom(ctx)
	billing, _ := ctx.Value(cardVaultBillingKey{}).(nmiint.CreateCustomerVaultData)
	attended := card != nil
	uncertain := false
	if progress.SubmittedAt == nil {
		if verifying {
			return intents.Terminal("card vault is missing its durable submission boundary")
		}
		if !attended {
			return reenterCard("the request that carried the card ended before it was sent")
		}
		if blocked, reason := intents.GateExecution(ctx, h.Posture, intent.MerchantID, intents.ActingOrigin(intent)); blocked {
			return intents.Parked(reason)
		}
		if client.ReadOnly {
			return intents.Parked("nmi client is read-only (readonly write posture)")
		}
		if h.Store == nil {
			card.Zero()
			return intents.Parked("card vault progress store not wired")
		}
		submitted := h.now()
		first, err := h.Store.RecordProgressIfAbsent(ctx, intent.ID, "submitted_at", submitted)
		if err != nil {
			card.Zero()
			return intents.Retryable("record card vault submission boundary: " + err.Error())
		}
		if !first {
			card.Zero()
			return intents.Ambiguous("card vault submission boundary already recorded; reconcile via vault read")
		}
		progress.SubmittedAt = &submitted
		created, err := client.CreateCustomerVaultFromCard(ctx, vault, billingEntry, billing, card)
		var refused *nmiint.CustomerVaultError
		class := classifyNMIWriteError(err, nmiWriteReadOnly|nmiWriteTransportAmbiguous)
		switch {
		case err == nil && created.CustomerVaultID == vault:
			return intents.Succeeded(map[string]any{"vault_id": vault, "billing_id": billingEntry, "intent_id": intent.ID})
		case err == nil:
			// The gateway named the vault itself, so a lost answer could never
			// be settled by a read: server card entry is unsafe on it.
			if err := intents.DiscardVault(ctx, h.DB, intent.MerchantID, pspOf(intent), created.CustomerVaultID, h.now()); err != nil {
				return intents.Ambiguous("queue the removal of the vault the gateway named itself: " + err.Error())
			}
			return intents.Terminal("the gateway did not keep the requested customer vault id; server card entry cannot be used with it")
		case class == nmiWriteReadOnly:
			return intents.Parked("nmi provider writes blocked (readonly write posture)")
		case class == nmiWriteTransportAmbiguous:
			uncertain = true
		case errors.As(err, &refused):
			return intents.TerminalWithEvidence("the gateway refused the card: "+refused.Error(), map[string]any{"response_code": refused.ResponseCode})
		default:
			return intents.Terminal("card vault request was not sent: " + err.Error())
		}
	}

	_, found, err := client.GetCustomer(ctx, vault)
	if err != nil {
		return intents.Ambiguous("read the card vault: " + err.Error())
	}
	switch {
	case found && attended:
		return intents.Succeeded(map[string]any{"vault_id": vault, "billing_id": billingEntry, "confirmation": "vault_read", "intent_id": intent.ID})
	case found:
		// The request that carried the card is over and was told the outcome
		// is unknown. Nothing refers to this vault, so the card does not stay.
		saved, err := h.methodSaved(ctx, payload.PaymentMethodID)
		if err != nil {
			return intents.Ambiguous("read the saved payment method: " + err.Error())
		}
		if saved {
			return intents.Succeeded(map[string]any{"vault_id": vault, "billing_id": billingEntry, "confirmation": "payment_method_saved", "intent_id": intent.ID})
		}
		if err := intents.DiscardVault(ctx, h.DB, intent.MerchantID, pspOf(intent), vault, h.now()); err != nil {
			return intents.Ambiguous("queue the unreferenced card vault's removal: " + err.Error())
		}
		return reenterCard("the card was vaulted after its request ended; the vault was removed and the card is entered again")
	case uncertain, h.now().Before(progress.SubmittedAt.Add(cardVaultSettle)):
		return intents.Ambiguous("card vault outcome unknown: the gateway does not show the vault yet")
	}
	return reenterCard("the gateway never vaulted the card; it is entered again")
}

func (h *NMICardVaultHandler) methodSaved(ctx context.Context, id uuid.UUID) (bool, error) {
	_, err := payments.NewPaymentMethodRepo(h.DB).GetByID(ctx, id)
	if errors.Is(err, payments.ErrPaymentMethodNotFound) {
		return false, nil
	}
	return err == nil, err
}

// CardVaultThrough posts the card-vault intent and executes it in this request.
type CardVaultThrough struct{ Runner *intents.Runner }

func (t *CardVaultThrough) ExecuteCardVault(ctx context.Context, req payments.CardVaultRequest) (payments.CardVaultOutcome, error) {
	var out payments.CardVaultOutcome
	if t == nil || t.Runner == nil {
		req.Card.Zero()
		return out, errors.New("card vault intent runner not wired")
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		req.Card.Zero()
		return out, err
	}
	row, err := t.Runner.EnqueueAndExecute(withCardVaultBilling(cardguard.WithCard(ctx, req.Card), nmiVaultDataFromBilling(req.Billing, true)), intents.EnqueueParams{
		MerchantID: tid.UUID(),
		Provider:   strings.ToLower(req.Rail),
		IntentType: intents.TypeNMICardVault,
		PspID:      req.PspID,
		Payload: intents.NMICardVaultPayload{UserID: req.UserID, PaymentMethodID: req.PaymentMethodID,
			Card: intents.NMICard{LastFour: req.Card.LastFour(), CardType: req.Card.Brand(), ExpiryDate: req.Card.Expiry()}},
		IdempotencyKey: intents.NMICardVaultIdempotencyKey(req.PaymentMethodID),
		// A worker has no card: it looks only after this request has had its turn.
		NextAttemptAt: time.Now().UTC().Add(cardVaultAttendance), //openrails:clock queue eligibility: a worker waits for the request carrying the card
		Origin:        intents.OriginUser,
		OriginReason:  "customer card entry",
	})
	// Whatever happened, this request is done with the card.
	req.Card.Zero()
	if err != nil {
		return out, err
	}
	if row.LastFailureReason != nil {
		out.Reason = *row.LastFailureReason
	}
	switch row.Status {
	case intents.StatusSucceeded:
		out.VaultID, out.BillingID = intents.CardVaultID(row.ID), intents.CardBillingID(row.ID)
	case intents.StatusFailedTerminal, intents.StatusSuperseded, intents.StatusExpired:
		if code := intentEvidenceInt(row.ResultEvidence, "response_code"); code != 0 {
			out.Refused, out.ResponseCode = true, code
		}
	default:
		out.Unknown = true
	}
	return out, nil
}

func intentEvidenceInt(raw []byte, key string) int {
	var evidence map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &evidence) != nil {
		return 0
	}
	n, _ := strconv.Atoi(string(evidence[key]))
	return n
}
