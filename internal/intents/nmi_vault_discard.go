package intents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/railresolve"
)

// NMIVaultDiscardPayload names the vault a declined card left at NMI.
type NMIVaultDiscardPayload struct {
	VaultID string `json:"vault_id"`
}

// DiscardVault queues the removal of the vault a declined card left: a
// decline cleanup, on the breaker's allowance of its own. Nothing refers to
// the vault, so the operation is never superseded; a held one waits.
func DiscardVault(ctx context.Context, d *db.DB, merchantID, pspID uuid.UUID, vaultID string, now time.Time) error {
	vaultID = strings.TrimSpace(vaultID)
	if merchantID == uuid.Nil || pspID == uuid.Nil || vaultID == "" {
		return errors.New("a vault discard names its merchant, account and vault")
	}
	_, err := NewStore(d).Enqueue(ctx, EnqueueParams{MerchantID: merchantID, Provider: "nmi", IntentType: TypeNMIVaultDiscard, PspID: pspID,
		Payload: NMIVaultDiscardPayload{VaultID: vaultID}, IdempotencyKey: TypeNMIVaultDiscard + ":" + pspID.String() + ":" + vaultID, NextAttemptAt: now.UTC(),
		Origin: OriginSystem, OriginReason: "a declined card's vault"})
	return err
}

// NMIVaultDiscardHandler removes a declined card's vault. Gone already is
// success; an uncertain delete is read back.
type NMIVaultDiscardHandler struct {
	Resolver railresolve.NMIClientResolver
	Policy   BackoffPolicy
}

func NewNMIVaultDiscardHandler(resolver railresolve.NMIClientResolver) *NMIVaultDiscardHandler {
	return &NMIVaultDiscardHandler{Resolver: resolver, Policy: DefaultBackoff}
}

func (h *NMIVaultDiscardHandler) Type() string { return TypeNMIVaultDiscard }
func (h *NMIVaultDiscardHandler) Backoff(attempts int32) time.Duration {
	return h.Policy.Delay(attempts)
}

func (h *NMIVaultDiscardHandler) CheckRelevance(_ context.Context, intent gen.BillingProviderIntent) (Relevance, error) {
	if _, err := decodeVaultDiscard(intent); err != nil {
		return SupersededBy("unusable vault discard: " + err.Error()), nil
	}
	return StillRelevant(), nil
}

func (h *NMIVaultDiscardHandler) Execute(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	p, err := decodeVaultDiscard(intent)
	if err != nil {
		return Terminal(err.Error())
	}
	client, err := h.client(ctx, intent)
	if err != nil {
		return beforeEffect(ParkedOn(err.Error(), err))
	}
	if client.ReadOnly {
		return parkedBeforeEffect("nmi client is read-only (readonly write posture)")
	}
	present, err := vaultDiscardPresent(ctx, client, p)
	if err != nil {
		return Retryable("read the vault before discarding it: " + err.Error())
	}
	if !present {
		return Succeeded(map[string]any{"already_absent": true, "vault_id": p.VaultID})
	}
	err = client.DeleteCustomerVault(ctx, nmi.DeleteCustomerVaultData{CustomerVaultID: p.VaultID})
	if errors.Is(err, nmi.ErrProviderReadOnly) {
		return parkedBeforeEffect("nmi provider writes blocked (readonly write posture)")
	}
	if err != nil {
		return Ambiguous("discard the vault: " + err.Error())
	}
	return Succeeded(map[string]any{"deleted": true, "vault_id": p.VaultID})
}

func (h *NMIVaultDiscardHandler) Verify(ctx context.Context, intent gen.BillingProviderIntent) Outcome {
	p, err := decodeVaultDiscard(intent)
	if err != nil {
		return Terminal(err.Error())
	}
	client, err := h.client(ctx, intent)
	if err != nil {
		return Ambiguous(err.Error())
	}
	present, err := vaultDiscardPresent(ctx, client, p)
	switch {
	case err != nil:
		return Ambiguous("read the vault: " + err.Error())
	case present:
		return Retryable("the vault is still there; the discard did not apply")
	}
	return Succeeded(map[string]any{"verified_absent": true, "vault_id": p.VaultID})
}

func (h *NMIVaultDiscardHandler) client(ctx context.Context, intent gen.BillingProviderIntent) (*nmi.NMIClient, error) {
	client, ok, err := resolveIntentNMIClient(ctx, h.Resolver, intent)
	if err != nil {
		return nil, fmt.Errorf("nmi rail not armable (fail closed): %w", err)
	}
	if !ok || client == nil {
		return nil, fmt.Errorf("nmi rail is not armed for provider %q", intent.Rail)
	}
	return client, nil
}

func vaultDiscardPresent(ctx context.Context, client *nmi.NMIClient, p NMIVaultDiscardPayload) (bool, error) {
	_, found, err := client.GetCustomer(ctx, p.VaultID)
	return found, err
}

func decodeVaultDiscard(intent gen.BillingProviderIntent) (NMIVaultDiscardPayload, error) {
	var p NMIVaultDiscardPayload
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return p, fmt.Errorf("decode vault discard: %w", err)
	}
	if strings.TrimSpace(p.VaultID) == "" || intent.PspID == nil || *intent.PspID == uuid.Nil {
		return p, errors.New("a vault discard names its account and vault")
	}
	return p, nil
}

func pspOf(in gen.BillingProviderIntent) uuid.UUID {
	if in.PspID == nil {
		return uuid.Nil
	}
	return *in.PspID
}
