package webhookendpoints

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/helpers/notify/webhook"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/stretchr/testify/require"
)

func TestGenerateSecret(t *testing.T) {
	secret, hint, err := GenerateSecret()
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(secret, "whsec_"))
	require.Len(t, hint, 4)
	require.NotContains(t, hint, "whsec_")
	require.NotContains(t, hint, "=")
	require.True(t, strings.HasSuffix(strings.TrimRight(secret, "="), hint))

	_, err = webhook.ParseSecret(secret)
	require.NoError(t, err)

	secret2, _, err := GenerateSecret()
	require.NoError(t, err)
	require.NotEqual(t, secret, secret2)
}

func TestSecretBundleActiveSecrets(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	exp := now.Add(time.Hour)
	bundle := SecretBundle{
		Active:            "whsec_active",
		Version:           2,
		Previous:          "whsec_previous",
		PreviousExpiresAt: &exp,
	}

	require.Equal(t, []string{"whsec_active", "whsec_previous"}, bundle.ActiveSecrets(now))
	require.Equal(t, []string{"whsec_active", "whsec_previous"}, bundle.ActiveSecrets(exp.Add(-time.Second)))
	require.Equal(t, []string{"whsec_active"}, bundle.ActiveSecrets(exp))
	require.Equal(t, []string{"whsec_active"}, bundle.ActiveSecrets(exp.Add(time.Second)))

	immediate := SecretBundle{Active: "whsec_only", Version: 2}
	require.Equal(t, []string{"whsec_only"}, immediate.ActiveSecrets(now))
}

func TestValidateURL(t *testing.T) {
	valid := map[string]string{
		"https://hooks.example.com/openrails":                     "https://hooks.example.com/openrails",
		"HTTPS://hooks.example.com/openrails":                     "https://hooks.example.com/openrails",
		"HtTpS://hooks.example.com:8443/v1/events?source=billing": "https://hooks.example.com:8443/v1/events?source=billing",
		"http://127.0.0.1:8080/webhooks":                          "http://127.0.0.1:8080/webhooks",
		"HTTP://127.0.0.1:8080/webhooks":                          "http://127.0.0.1:8080/webhooks",
		"http://localhost:3000/webhooks":                          "http://localhost:3000/webhooks",
		"http://[::1]:8080/webhooks":                              "http://[::1]:8080/webhooks",
		"https://localhost:8443/webhooks":                         "https://localhost:8443/webhooks",
		"https://123.example.com/webhooks":                        "https://123.example.com/webhooks",
		"https://0xdead.example.com/webhooks":                     "https://0xdead.example.com/webhooks",
	}
	for raw, want := range valid {
		got, err := ValidateURL(raw)
		require.NoError(t, err, raw)
		require.Equal(t, want, got, raw)
	}

	invalid := []string{
		"",
		"http://",
		"https://example.com/" + strings.Repeat("a", 2040),
		"http://hooks.example.com/webhooks",
		"ftp://hooks.example.com/webhooks",
		"javascript:alert(1)",
		"https://user:pass@hooks.example.com/webhooks",
		"https://hooks.example.com/webhooks#frag",
		"https://169.254.169.254/latest/meta-data",
		"https://169.254.169.254./latest/meta-data",
		"https://10.0.0.1/webhooks",
		"https://192.168.1.10/webhooks",
		"https://172.16.0.1/webhooks",
		"https://100.64.0.1/webhooks",
		"http://0.0.0.0/webhooks",
		"https://[fe80::1]/webhooks",
		"https://[fc00::1]/webhooks",
		// IPv6 zone IDs and IPv4-mapped IPv6 literals.
		"https://[fe80::1%25eth0]/webhooks",
		"https://[::1%25lo]/webhooks",
		"https://[::ffff:169.254.169.254]/webhooks",
		"https://[::ffff:a9fe:a9fe]/webhooks",
		// Non-canonical numeric IPv4 encodings (hex, decimal integer, octal, shorthand).
		"https://0xa9fea9fe/webhooks",
		"https://2852039166/webhooks",
		"https://0251.0376.0251.0376/webhooks",
		"https://0x0a000001/webhooks",
		"https://0/webhooks",
		"https://127.1/webhooks",
		"http://127.1/webhooks",
		"https://0177.0.0.1/webhooks",
		"https://0x7f.0.0.1/webhooks",
		"https://169.254.43518/webhooks",
	}
	for _, raw := range invalid {
		_, err := ValidateURL(raw)
		require.Error(t, err, raw)
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae, raw)
		require.Equal(t, http.StatusBadRequest, ae.Status, raw)
		require.Equal(t, billing.CodeWebhookInvalid, ae.Code, raw)
		require.Equal(t, "url", ae.Param, raw)
	}
}

func TestValidateEventTypes(t *testing.T) {
	got, err := ValidateEventTypes([]string{"*"})
	require.NoError(t, err)
	require.Equal(t, []string{"*"}, got)

	got, err = ValidateEventTypes([]string{"invoice.paid", "payment.settled", "invoice.paid", " customer.created "})
	require.NoError(t, err)
	require.Equal(t, []string{"customer.created", "invoice.paid", "payment.settled"}, got)

	badCases := [][]string{
		nil,
		{},
		{""},
		{"   "},
		{"*", "invoice.paid"},
		{"not.a.real.event"},
		{"balance_low"},
	}
	for _, tc := range badCases {
		_, err := ValidateEventTypes(tc)
		require.Error(t, err, "%v", tc)
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae)
		require.Equal(t, billing.CodeWebhookInvalid, ae.Code)
		require.Equal(t, "event_types", ae.Param)
	}
}

func TestValidateGracePeriod(t *testing.T) {
	secs, err := ValidateGracePeriod(nil)
	require.NoError(t, err)
	require.Equal(t, billing.DefaultWebhookSecretGracePeriodSeconds, secs)

	for _, okVal := range []int{0, 60, 86400, 604800} {
		v := okVal
		secs, err := ValidateGracePeriod(&v)
		require.NoError(t, err)
		require.Equal(t, okVal, secs)
	}

	for _, badVal := range []int{-1, 604801} {
		v := badVal
		_, err := ValidateGracePeriod(&v)
		require.Error(t, err)
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae)
		require.Equal(t, billing.CodeWebhookInvalid, ae.Code)
		require.Equal(t, "grace_period_seconds", ae.Param)
	}
}

func TestVaultSecretStorePathAndValidation(t *testing.T) {
	_, err := NewVaultSecretStore(nil, "")
	require.Error(t, err)

	mid := billing.MerchantID(uuid.MustParse("11111111-1111-4111-8111-111111111111"))
	epID := billing.WebhookEndpointID(uuid.MustParse("22222222-2222-4222-8222-222222222222"))
	store := &VaultSecretStore{prefix: "openrails"}
	require.Equal(t,
		"openrails/merchants/11111111-1111-4111-8111-111111111111/webhook_endpoints/22222222-2222-4222-8222-222222222222",
		store.SecretPath(mid, epID),
	)
}

type memCASSecretStore struct {
	mu      sync.Mutex
	entries map[string]struct {
		bundle SecretBundle
		cas    int64
	}
}

func newMemCASSecretStore() *memCASSecretStore {
	return &memCASSecretStore{entries: map[string]struct {
		bundle SecretBundle
		cas    int64
	}{}}
}

func (m *memCASSecretStore) key(mid billing.MerchantID, id billing.WebhookEndpointID) string {
	return mid.String() + "/" + id.String()
}

func (m *memCASSecretStore) Get(_ context.Context, mid billing.MerchantID, id billing.WebhookEndpointID) (SecretBundle, int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[m.key(mid, id)]
	if !ok {
		return SecretBundle{}, 0, false, nil
	}
	return e.bundle, e.cas, true, nil
}

func (m *memCASSecretStore) Put(_ context.Context, mid billing.MerchantID, id billing.WebhookEndpointID, bundle SecretBundle, expectedCAS int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.key(mid, id)
	cur := m.entries[k]
	if cur.cas != expectedCAS {
		return 0, ErrSecretCASMismatch
	}
	nextCAS := cur.cas + 1
	m.entries[k] = struct {
		bundle SecretBundle
		cas    int64
	}{bundle: bundle, cas: nextCAS}
	return nextCAS, nil
}

func (m *memCASSecretStore) Delete(_ context.Context, mid billing.MerchantID, id billing.WebhookEndpointID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, m.key(mid, id))
	return nil
}

func TestCompensateSecretRotationRespectsCAS(t *testing.T) {
	ctx := t.Context()
	store := newMemCASSecretStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mid := billing.MerchantID(uuid.New())
	epID := billing.WebhookEndpointID(uuid.New())

	v1 := SecretBundle{Active: "whsec_v1", Version: 1}
	cas1, err := store.Put(ctx, mid, epID, v1, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), cas1)

	// Rotation A writes v2-attempt at CAS 2, then its DB commit fails.
	v2Attempt := SecretBundle{Active: "whsec_v2_attempt", Version: 2, Previous: "whsec_v1"}
	cas2, err := store.Put(ctx, mid, epID, v2Attempt, cas1)
	require.NoError(t, err)
	require.Equal(t, int64(2), cas2)

	// When no concurrent writer moved CAS, compensation restores v1 cleanly.
	require.NoError(t, compensateSecretRotation(ctx, logger, store, mid, epID, v1, cas2))
	got, casAfterRestore, found, err := store.Get(ctx, mid, epID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, v1.Active, got.Active)
	require.Equal(t, v1.Version, got.Version)
	require.Equal(t, v1.Previous, got.Previous)
	require.Nil(t, got.PreviousExpiresAt)
	require.Equal(t, int64(3), casAfterRestore)

	// Now Rotation B writes v2-failed at CAS 4, AND a concurrent Rotation C commits v3 at CAS 5.
	v2Failed := SecretBundle{Active: "whsec_v2_failed", Version: 2, Previous: "whsec_v1"}
	cas4, err := store.Put(ctx, mid, epID, v2Failed, casAfterRestore)
	require.NoError(t, err)
	v3Committed := SecretBundle{Active: "whsec_v3_committed", Version: 3, Previous: "whsec_v2_failed"}
	cas5, err := store.Put(ctx, mid, epID, v3Committed, cas4)
	require.NoError(t, err)
	require.Equal(t, int64(5), cas5)

	// Stale compensation from Rotation B (expectedCAS=cas4) MUST fail with
	// ErrSecretCASMismatch and MUST NOT clobber v3Committed!
	err = compensateSecretRotation(ctx, logger, store, mid, epID, v1, cas4)
	require.ErrorIs(t, err, ErrSecretCASMismatch)

	current, currentCAS, found, err := store.Get(ctx, mid, epID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, v3Committed.Active, current.Active)
	require.Equal(t, v3Committed.Version, current.Version)
	require.Equal(t, v3Committed.Previous, current.Previous)
	require.Nil(t, current.PreviousExpiresAt)
	require.Equal(t, cas5, currentCAS)
}

func TestDeliveryServiceValidation(t *testing.T) {
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())
	epID := billing.WebhookEndpointID(uuid.New())
	delID := billing.WebhookDeliveryID(uuid.New())

	readOnlySvc := NewService(nil, nil, nil, nil)
	_, err := readOnlySvc.Test(ctx, mid, epID)
	require.ErrorIs(t, err, ErrReadOnly)

	_, err = readOnlySvc.ReplayDelivery(ctx, mid, epID, delID)
	require.ErrorIs(t, err, ErrReadOnly)

	svc := NewService(nil, nil, newMemCASSecretStore(), nil)
	_, err = svc.Test(ctx, mid, billing.WebhookEndpointID{})
	require.ErrorIs(t, err, ErrInvalidID)

	_, err = svc.ListDeliveries(ctx, mid, billing.WebhookEndpointID{}, billing.WebhookDeliveryListParams{})
	require.ErrorIs(t, err, ErrInvalidID)

	badStatus := billing.WebhookDeliveryStatus("bogus")
	_, err = svc.ListDeliveries(ctx, mid, epID, billing.WebhookDeliveryListParams{Status: &badStatus})
	var ae *apperr.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusBadRequest, ae.Status)
	require.Equal(t, billing.CodeInvalidQuery, ae.Code)
	require.Equal(t, "status", ae.Param)

	tooLongType := strings.Repeat("a", 129)
	_, err = svc.ListDeliveries(ctx, mid, epID, billing.WebhookDeliveryListParams{EventType: &tooLongType})
	ae = nil
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusBadRequest, ae.Status)
	require.Equal(t, billing.CodeInvalidQuery, ae.Code)
	require.Equal(t, "event_type", ae.Param)

	_, err = svc.ReplayDelivery(ctx, mid, billing.WebhookEndpointID{}, delID)
	require.ErrorIs(t, err, ErrInvalidID)

	_, err = svc.ReplayDelivery(ctx, mid, epID, billing.WebhookDeliveryID{})
	require.ErrorIs(t, err, ErrInvalidDeliveryID)
}
