package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/intents"
)

// NMIVaultDiscardHandler removes a declined card's vault. Gone already is
// success; an uncertain delete is read back.
type NMIVaultDiscardHandler struct {
	Resolver NMIClientResolver
	Policy   intents.BackoffPolicy
}

func NewNMIVaultDiscardHandler(resolver NMIClientResolver) *NMIVaultDiscardHandler {
	return &NMIVaultDiscardHandler{Resolver: resolver, Policy: intents.DefaultBackoff}
}

func (h *NMIVaultDiscardHandler) Type() string { return intents.TypeNMIVaultDiscard }
func (h *NMIVaultDiscardHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func (h *NMIVaultDiscardHandler) CheckRelevance(_ context.Context, intent gen.BillingAction) (intents.Relevance, error) {
	if _, err := decodeVaultDiscard(intent); err != nil {
		return intents.SupersededBy("unusable vault discard: " + err.Error()), nil
	}
	return intents.StillRelevant(), nil
}

func (h *NMIVaultDiscardHandler) Execute(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	p, err := decodeVaultDiscard(intent)
	if err != nil {
		return intents.Terminal(err.Error())
	}
	client, err := h.client(ctx, intent)
	if err != nil {
		return intents.BeforeEffect(intents.ParkedOn(err.Error(), err))
	}
	if client.ReadOnly {
		return intents.ParkedBeforeEffect("nmi client is read-only (readonly write posture)")
	}
	present, err := vaultDiscardPresent(ctx, client, p)
	if err != nil {
		if errors.Is(err, nmiint.ErrCredentialsRejected) {
			return nmiAuthDenialOutcome(intent.Attempts, "read the vault before discarding it", err)
		}
		if isPermanentNMIV5Refusal(err) {
			return intents.Terminal("read the vault before discarding it refused permanently: " + err.Error())
		}
		return intents.Retryable("read the vault before discarding it: " + err.Error())
	}
	if !present {
		return intents.Succeeded(map[string]any{"already_absent": true, "vault_id": p.VaultID})
	}
	err = client.DeleteCustomerVault(ctx, nmiint.DeleteCustomerVaultData{CustomerVaultID: p.VaultID})
	if err != nil {
		return vaultDiscardWriteOutcome(ctx, client, intent, p, err)
	}
	return intents.Succeeded(map[string]any{"deleted": true, "vault_id": p.VaultID})
}

func vaultDiscardWriteOutcome(ctx context.Context, client *nmiint.NMIClient, intent gen.BillingAction, p intents.NMIVaultDiscardPayload, err error) intents.Outcome {
	switch classifyNMIWriteError(err, nmiDestructiveWriteErrors|nmiWriteRefused) {
	case nmiWriteReadOnly:
		return intents.ParkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
	case nmiWriteDisarmed:
		return intents.UnprovenBeforeEffect(intent, "nmi vault discard held by posture gate: "+err.Error())
	case nmiWriteCredentialsRejected:
		return nmiAuthDenialOutcome(intent.Attempts, "discard the vault", err)
	case nmiWriteNotDispatched:
		return intents.Retryable("discard the vault not dispatched: " + err.Error())
	case nmiWriteRefused:
		present, perr := vaultDiscardPresent(ctx, client, p)
		if perr != nil {
			return intents.Ambiguous("discard the vault refused; status check failed: " + perr.Error())
		}
		if !present {
			return intents.Succeeded(map[string]any{"verified_absent": true, "vault_id": p.VaultID})
		}
		return intents.Terminal("discard the vault refused permanently by NMI: " + err.Error())
	default:
		return intents.Ambiguous("discard the vault: " + err.Error())
	}
}

func (h *NMIVaultDiscardHandler) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	p, err := decodeVaultDiscard(intent)
	if err != nil {
		return intents.Terminal(err.Error())
	}
	client, err := h.client(ctx, intent)
	if err != nil {
		return intents.Ambiguous(err.Error())
	}
	present, err := vaultDiscardPresent(ctx, client, p)
	switch {
	case err != nil:
		return intents.Ambiguous("read the vault: " + err.Error())
	case present:
		return intents.Retryable("the vault is still there; the discard did not apply")
	}
	return intents.Succeeded(map[string]any{"verified_absent": true, "vault_id": p.VaultID})
}

func (h *NMIVaultDiscardHandler) client(ctx context.Context, intent gen.BillingAction) (*nmiint.NMIClient, error) {
	client, ok, err := resolveIntentClient(ctx, h.Resolver, intent)
	if err != nil {
		return nil, fmt.Errorf("nmi rail not armable (fail closed): %w", err)
	}
	if !ok || client == nil {
		return nil, fmt.Errorf("nmi rail is not armed for provider %q", intent.Rail)
	}
	return client, nil
}

func vaultDiscardPresent(ctx context.Context, client *nmiint.NMIClient, p intents.NMIVaultDiscardPayload) (bool, error) {
	_, found, err := client.GetCustomer(ctx, p.VaultID)
	return found, err
}

func decodeVaultDiscard(intent gen.BillingAction) (intents.NMIVaultDiscardPayload, error) {
	var p intents.NMIVaultDiscardPayload
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return p, fmt.Errorf("decode vault discard: %w", err)
	}
	if strings.TrimSpace(p.VaultID) == "" || intent.PspID == nil || *intent.PspID == uuid.Nil {
		return p, errors.New("a vault discard names its account and vault")
	}
	return p, nil
}

func pspOf(in gen.BillingAction) uuid.UUID {
	if in.PspID == nil {
		return uuid.Nil
	}
	return *in.PspID
}
