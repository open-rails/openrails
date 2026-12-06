package webhookendpoints

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/vault"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

const (
	secretPrefix      = "whsec_"
	secretRandomBytes = 32
	secretHintLen     = 4
	endpointsDir      = "webhook_endpoints/"
)

// ErrSecretCASMismatch is returned when Put's expectedCAS does not match the
// secret's current revision in the backing store.
var ErrSecretCASMismatch = errors.New("webhookendpoints: secret version mismatch")

// SecretBundle holds an endpoint's active signing secret and optional previous
// signing secret retained during a rotation grace window. Secret material is
// kept outside Postgres and never serialized to SQL or logs.
type SecretBundle struct {
	Active            string     `json:"active"`
	Version           int32      `json:"version"`
	Previous          string     `json:"previous,omitempty"`
	PreviousExpiresAt *time.Time `json:"previous_expires_at,omitempty"`
}

// ActiveSecrets returns the signing secrets valid at now: always the active
// secret first, followed by the previous secret while within its grace window.
func (b SecretBundle) ActiveSecrets(now time.Time) []string {
	var out []string
	if b.Active != "" {
		out = append(out, b.Active)
	}
	if b.Previous != "" && b.PreviousExpiresAt != nil && now.Before(*b.PreviousExpiresAt) {
		out = append(out, b.Previous)
	}
	return out
}

// SecretStore persists per-endpoint signing secrets outside the relational
// database using check-and-set (CAS) revisions.
type SecretStore interface {
	// Get reads the secret bundle and its current store CAS revision.
	// When no secret exists at the path, found is false and cas is the path's
	// current revision (0 if never written).
	Get(ctx context.Context, merchantID billing.MerchantID, endpointID billing.WebhookEndpointID) (bundle SecretBundle, cas int64, found bool, err error)
	// Put writes bundle only when the store's current revision equals
	// expectedCAS (0 creates a new path), returning the newly written revision
	// or ErrSecretCASMismatch on conflict.
	Put(ctx context.Context, merchantID billing.MerchantID, endpointID billing.WebhookEndpointID, bundle SecretBundle, expectedCAS int64) (newCAS int64, err error)
	// Delete permanently removes the endpoint's secret.
	Delete(ctx context.Context, merchantID billing.MerchantID, endpointID billing.WebhookEndpointID) error
}

// GenerateSecret creates a new Standard Webhooks signing secret ("whsec_" +
// base64 of 32 random bytes) and its non-secret 4-character display hint taken
// from the unpadded base64 tail.
func GenerateSecret() (secret string, hint string, err error) {
	raw := make([]byte, secretRandomBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("webhookendpoints: generate signing secret: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(raw)
	unpadded := strings.TrimRight(encoded, "=")
	return secretPrefix + encoded, unpadded[len(unpadded)-secretHintLen:], nil
}

// VaultSecretStore stores webhook signing secrets in HashiCorp Vault KV v2
// under <prefix>/merchants/<merchant_uuid>/webhook_endpoints/<endpoint_uuid>.
type VaultSecretStore struct {
	kv     *vault.KVv2Adapter
	prefix string
}

// NewVaultSecretStore creates a Vault-backed SecretStore. An empty prefix
// defaults to billing.DefaultConfig().Vault.ScopePrefix.
func NewVaultSecretStore(kv *vault.KVv2Adapter, prefix string) (*VaultSecretStore, error) {
	if kv == nil {
		return nil, fmt.Errorf("webhookendpoints: Vault secret store needs a KV client")
	}
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		prefix = billing.DefaultConfig().Vault.ScopePrefix
	}
	if path.Clean(prefix) != prefix || strings.Contains(prefix, "..") {
		return nil, fmt.Errorf("webhookendpoints: invalid Vault path prefix %q", prefix)
	}
	return &VaultSecretStore{kv: kv, prefix: prefix}, nil
}

// SecretPath is the Vault KV path for one merchant's webhook endpoint secret.
func (s *VaultSecretStore) SecretPath(merchantID billing.MerchantID, endpointID billing.WebhookEndpointID) string {
	return s.prefix + "/merchants/" + merchantID.UUID().String() + "/" + endpointsDir + endpointID.UUID().String()
}

func (s *VaultSecretStore) Get(ctx context.Context, merchantID billing.MerchantID, endpointID billing.WebhookEndpointID) (SecretBundle, int64, bool, error) {
	doc, err := s.kv.ReadDocument(ctx, s.SecretPath(merchantID, endpointID))
	if err != nil {
		return SecretBundle{}, 0, false, unavailable(err)
	}
	if !doc.Found {
		return SecretBundle{}, doc.Version, false, nil
	}
	var bundle SecretBundle
	if err := json.Unmarshal(doc.Data, &bundle); err != nil {
		return SecretBundle{}, 0, false, fmt.Errorf("webhookendpoints: decode secret bundle: %w", err)
	}
	return bundle, doc.Version, true, nil
}

func (s *VaultSecretStore) Put(ctx context.Context, merchantID billing.MerchantID, endpointID billing.WebhookEndpointID, bundle SecretBundle, expectedCAS int64) (int64, error) {
	rel := s.SecretPath(merchantID, endpointID)
	data, err := json.Marshal(bundle)
	if err != nil {
		return 0, fmt.Errorf("webhookendpoints: encode secret bundle: %w", err)
	}
	written, err := s.kv.WriteDocument(ctx, rel, data, expectedCAS)
	if err != nil {
		if errors.Is(err, vault.ErrCASMismatch) {
			return 0, ErrSecretCASMismatch
		}
		return 0, unavailable(err)
	}
	return written.Version, nil
}

func (s *VaultSecretStore) Delete(ctx context.Context, merchantID billing.MerchantID, endpointID billing.WebhookEndpointID) error {
	if err := s.kv.DeleteDocument(ctx, s.SecretPath(merchantID, endpointID)); err != nil {
		return unavailable(err)
	}
	return nil
}

func unavailable(err error) error {
	if errors.Is(err, merchantdocs.ErrUnavailable) {
		return err
	}
	return errors.Join(merchantdocs.ErrUnavailable, err)
}
