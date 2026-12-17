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
	client, early := armNMIIntentClient(ctx, h.Resolver, intent)
	if early != nil {
		return *early
	}
	present, err := vaultDiscardPresent(ctx, client, p)
	if err != nil {
		return classifyNMIReadError(intent, "read the vault before discarding it", err)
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
	return ClassifyWriteOutcome(intent, err, nmiWriteOutcomeConfig{
		Policy:         nmiDestructiveWriteErrors | nmiWriteRefused,
		Action:         "discard the vault",
		DisarmedPrefix: "nmi vault discard held by posture gate: ",
		OnRefused: func(werr error) intents.Outcome {
			present, perr := vaultDiscardPresent(ctx, client, p)
			if perr != nil {
				return intents.Ambiguous("discard the vault refused; status check failed: " + perr.Error())
			}
			if !present {
				return intents.Succeeded(map[string]any{"verified_absent": true, "vault_id": p.VaultID})
			}
			return intents.Terminal("discard the vault refused permanently by NMI: " + werr.Error())
		},
		OnDefault: func(werr error) intents.Outcome {
			return intents.Ambiguous("discard the vault: " + werr.Error())
		},
	})
}

func (h *NMIVaultDiscardHandler) Verify(ctx context.Context, intent gen.BillingAction) intents.Outcome {
	p, err := decodeVaultDiscard(intent)
	if err != nil {
		return intents.Terminal(err.Error())
	}
	client, early := armNMIIntentClientForVerify(ctx, h.Resolver, intent, "; cannot verify")
	if early != nil {
		return *early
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
