package merchants

import (
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestNormalizeClearCredentials(t *testing.T) {
	t.Run("accepts canonical merchant-writable slots and deduplicates", func(t *testing.T) {
		got, err := normalizeClearCredentials("nmi", []string{" Security_Key ", "security_key", "WEBHOOK_SIGNING_SECRET"})
		require.NoError(t, err)
		require.Equal(t, []string{"security_key", "webhook_signing_secret"}, got)

		got, err = normalizeClearCredentials("stripe", []string{"secret_key", "webhook_signing_secret_thin"})
		require.NoError(t, err)
		require.Equal(t, []string{"secret_key", "webhook_signing_secret_thin"}, got)

		got, err = normalizeClearCredentials("ccbill", []string{"salt", "datalink_username", "datalink_password", "webhook_token"})
		require.NoError(t, err)
		require.Equal(t, []string{"salt", "datalink_username", "datalink_password", "webhook_token"}, got)
	})

	t.Run("empty list is a clean no-op", func(t *testing.T) {
		got, err := normalizeClearCredentials("nmi", nil)
		require.NoError(t, err)
		require.Nil(t, got)
	})

	for _, tc := range []struct {
		name string
		rail string
		slot string
	}{
		{name: "empty slot", rail: "nmi", slot: ""},
		{name: "whitespace slot", rail: "nmi", slot: "   "},
		{name: "unknown slot", rail: "nmi", slot: "api_secret"},
		{name: "cross-rail slot on nmi", rail: "nmi", slot: "secret_key"},
		{name: "cross-rail slot on stripe", rail: "stripe", slot: "security_key"},
		{name: "operator-only solana rpc_url", rail: "solana", slot: "rpc_url"},
		{name: "nmi previous webhook secret", rail: "nmi", slot: "webhook_signing_secret_previous"},
		{name: "stripe previous webhook secret", rail: "stripe", slot: "webhook_signing_secret_previous"},
		{name: "ccbill previous webhook token", rail: "ccbill", slot: "webhook_token_previous"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			_, err := normalizeClearCredentials(tc.rail, []string{tc.slot})
			require.Error(t, err)
			var ae *apperr.Error
			require.ErrorAs(t, err, &ae)
			require.Equal(t, http.StatusBadRequest, ae.Status)
			require.Equal(t, billing.CodeInvalidParam, ae.Code)
			require.Equal(t, "clear_credentials", ae.Param)
		})
	}
}

func TestClearCredentialsHelper(t *testing.T) {
	t.Run("clearing NMI security_key marks required account + validation cleared and preserves webhook secret and settings", func(t *testing.T) {
		exp := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
		doc := merchantdocs.PSP{
			Rail:        "nmi",
			Environment: "test",
			AccountID:   "gw_clear_unit",
			Settings: map[string]any{
				"tokenization_key":       "pub_tok_123",
				WebhookOverlapExpiresKey: exp,
			},
			Secrets: map[string]string{
				"security_key":                    "sec_live_do_not_leak",
				"webhook_signing_secret":          "whsec_curr",
				"webhook_signing_secret_previous": "whsec_prev",
			},
		}
		clearedAccount, clearedValidation := clearCredentials(&doc, []string{"security_key"})
		require.True(t, clearedAccount)
		require.True(t, clearedValidation)
		require.NotContains(t, doc.Secrets, "security_key")
		require.Equal(t, "whsec_curr", doc.Secrets["webhook_signing_secret"])
		require.Equal(t, "whsec_prev", doc.Secrets["webhook_signing_secret_previous"])
		require.Equal(t, "pub_tok_123", doc.Settings["tokenization_key"])
		require.Equal(t, exp, doc.Settings[WebhookOverlapExpiresKey])
	})

	t.Run("clearing primary webhook secret clears overlap secret and expiry without marking account cleared", func(t *testing.T) {
		doc := merchantdocs.PSP{
			Rail:        "stripe",
			Environment: "test",
			AccountID:   "acct_clear_unit",
			Settings: map[string]any{
				WebhookOverlapExpiresKey: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
			},
			Secrets: map[string]string{
				"secret_key":                      "sk_test_keep",
				"webhook_signing_secret":          "whsec_curr",
				"webhook_signing_secret_previous": "whsec_prev",
			},
		}
		clearedAccount, clearedValidation := clearCredentials(&doc, []string{"webhook_signing_secret"})
		require.False(t, clearedAccount)
		require.False(t, clearedValidation)
		require.Equal(t, map[string]string{"secret_key": "sk_test_keep"}, doc.Secrets)
		require.Nil(t, doc.Settings)
	})

	t.Run("clearing CCBill optional DataLink pair marks validation cleared only; clearing salt marks account cleared", func(t *testing.T) {
		doc := merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "sandbox",
			AccountID:   "945280-0011",
			Secrets: map[string]string{
				"salt":              "salt_1",
				"datalink_username": "dl_u",
				"datalink_password": "dl_p",
			},
		}
		clearedAccount, clearedValidation := clearCredentials(&doc, []string{"datalink_username", "datalink_password"})
		require.False(t, clearedAccount)
		require.True(t, clearedValidation)
		require.Equal(t, map[string]string{"salt": "salt_1"}, doc.Secrets)

		clearedAccount, clearedValidation = clearCredentials(&doc, []string{"salt"})
		require.True(t, clearedAccount)
		require.False(t, clearedValidation)
		require.Nil(t, doc.Secrets)
	})

	t.Run("clearing all secrets normalizes map to nil", func(t *testing.T) {
		doc := merchantdocs.PSP{
			Rail:        "nmi",
			Environment: "test",
			AccountID:   "gw_clear_all",
			Secrets: map[string]string{
				"security_key": "sec_only",
			},
		}
		clearedAccount, clearedValidation := clearCredentials(&doc, []string{"security_key"})
		require.True(t, clearedAccount)
		require.True(t, clearedValidation)
		require.Nil(t, doc.Secrets)
	})
}

func TestValidatePSPDocumentCCBillDataLinkPairing(t *testing.T) {
	base := merchantdocs.PSP{
		Rail:        "ccbill",
		Environment: "sandbox",
		AccountID:   "945280-0011",
	}

	t.Run("both present accepted", func(t *testing.T) {
		doc := base
		doc.Secrets = map[string]string{"salt": "s", "datalink_username": "u", "datalink_password": "p"}
		require.NoError(t, validatePSPDocument("ccbill-ok", doc, merchantdocs.Set{}))
	})

	t.Run("both absent accepted", func(t *testing.T) {
		doc := base
		doc.Secrets = map[string]string{"salt": "s"}
		require.NoError(t, validatePSPDocument("ccbill-ok", doc, merchantdocs.Set{}))
	})

	t.Run("only username refused", func(t *testing.T) {
		doc := base
		doc.Secrets = map[string]string{"salt": "s", "datalink_username": "u"}
		err := validatePSPDocument("ccbill-bad", doc, merchantdocs.Set{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "datalink_username and datalink_password")
	})

	t.Run("only password refused", func(t *testing.T) {
		doc := base
		doc.Secrets = map[string]string{"salt": "s", "datalink_password": "p"}
		err := validatePSPDocument("ccbill-bad", doc, merchantdocs.Set{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "datalink_username and datalink_password")
	})
}

func TestUpdatePSPArchivedWithClearCredentialsRefused(t *testing.T) {
	src := newMemWritableSource()
	cache := merchantdocs.NewCache(slog.New(slog.NewTextHandler(io.Discard, nil)), src)
	t.Cleanup(cache.Close)
	svc := &Service{config: cache, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	for _, archived := range []bool{true, false} {
		_, err := svc.UpdatePSP(t.Context(), billing.MerchantID(uuid.New()), billing.PSPID(uuid.New()), billing.UpdatePSPParams{
			Archived:         &archived,
			ClearCredentials: []string{"security_key"},
		})
		require.Error(t, err)
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "archived", ae.Param)
	}
}

func TestUpdatePSPClearCredentialsReadOnlyConfigRefused(t *testing.T) {
	fs := merchantdocs.NewFileSource()
	cache := merchantdocs.NewCache(slog.New(slog.NewTextHandler(io.Discard, nil)), fs)
	t.Cleanup(cache.Close)
	svc := &Service{config: cache, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	_, err := svc.UpdatePSP(t.Context(), billing.MerchantID(uuid.New()), billing.PSPID(uuid.New()), billing.UpdatePSPParams{
		ClearCredentials: []string{"security_key"},
	})
	require.ErrorIs(t, err, ErrConfigReadOnly)
}
