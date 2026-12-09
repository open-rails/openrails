package merchants

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

type recordingCCBillProber struct {
	rails.StaticRail
	reqs []rails.CredentialProbeRequest
}

func (p *recordingCCBillProber) ProbeCredentials(_ context.Context, req rails.CredentialProbeRequest) (bool, error) {
	p.reqs = append(p.reqs, req)
	return true, nil
}

func TestCCBillSubaccountsCRUDValidationAndPosture(t *testing.T) {
	salt0 := "super-secret-salt-0000"
	salt1 := "super-secret-salt-0001"
	salt1Rotated := "super-secret-salt-0001-rotated"

	t.Run("applyCCBillSubaccounts creates single auto-default and multi-subaccount configs", func(t *testing.T) {
		doc := merchantdocs.PSP{Rail: "ccbill", Environment: "live", AccountID: "945280"}
		defaultCleared, err := applyCCBillSubaccounts(&doc, []billing.CCBillSubaccountParams{
			{Subaccount: "0000", Salt: &salt0},
		}, true)
		require.NoError(t, err)
		require.False(t, defaultCleared)
		require.Equal(t, []string{"0000"}, doc.Settings[config.CCBillSubaccountsKey])
		require.Equal(t, "0000", doc.Settings[config.CCBillDefaultSubaccountKey])
		require.Equal(t, salt0, doc.Secrets["salt.0000"])

		// Update: keep 0000 (omitting salt preserves it), add 0001 with salt and make it default.
		defaultCleared, err = applyCCBillSubaccounts(&doc, []billing.CCBillSubaccountParams{
			{Subaccount: "0000"},
			{Subaccount: "0001", Default: true, Salt: &salt1},
		}, false)
		require.NoError(t, err)
		require.False(t, defaultCleared)
		require.Equal(t, []string{"0000", "0001"}, doc.Settings[config.CCBillSubaccountsKey])
		require.Equal(t, "0001", doc.Settings[config.CCBillDefaultSubaccountKey])
		require.Equal(t, salt0, doc.Secrets["salt.0000"])
		require.Equal(t, salt1, doc.Secrets["salt.0001"])

		// Update: rotate 0001 salt, remove 0000 (prunes salt.0000).
		defaultCleared, err = applyCCBillSubaccounts(&doc, []billing.CCBillSubaccountParams{
			{Subaccount: "0001", Default: true, Salt: &salt1Rotated},
		}, false)
		require.NoError(t, err)
		require.False(t, defaultCleared)
		require.Equal(t, []string{"0001"}, doc.Settings[config.CCBillSubaccountsKey])
		require.NotContains(t, doc.Secrets, "salt.0000")
		require.Equal(t, salt1Rotated, doc.Secrets["salt.0001"])

		// Update: clear default subaccount salt signals defaultSaltCleared=true.
		defaultCleared, err = applyCCBillSubaccounts(&doc, []billing.CCBillSubaccountParams{
			{Subaccount: "0001", Default: true, ClearSalt: true},
		}, false)
		require.NoError(t, err)
		require.True(t, defaultCleared)
		require.NotContains(t, doc.Secrets, "salt.0001")
	})

	t.Run("applyCCBillSubaccounts flags defaultSaltCleared when switching default to saltless subaccount", func(t *testing.T) {
		doc := merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "live",
			AccountID:   "945280",
			Settings: map[string]any{
				config.CCBillSubaccountsKey:       []string{"0000", "0001"},
				config.CCBillDefaultSubaccountKey: "0000",
			},
			Secrets: map[string]string{"salt.0000": salt0},
		}
		defaultCleared, err := applyCCBillSubaccounts(&doc, []billing.CCBillSubaccountParams{
			{Subaccount: "0000"},
			{Subaccount: "0001", Default: true},
		}, false)
		require.NoError(t, err)
		require.True(t, defaultCleared)
		require.Equal(t, "0001", doc.Settings[config.CCBillDefaultSubaccountKey])
		require.Equal(t, salt0, doc.Secrets["salt.0000"])
	})

	t.Run("applyCCBillSubaccounts rejects invalid inputs", func(t *testing.T) {
		cases := []struct {
			name string
			in   []billing.CCBillSubaccountParams
		}{
			{name: "empty list on create", in: nil},
			{name: "explicit empty slice on update", in: []billing.CCBillSubaccountParams{}},
			{name: "non-digit subaccount", in: []billing.CCBillSubaccountParams{{Subaccount: "00ab", Default: true}}},
			{name: "duplicate subaccount", in: []billing.CCBillSubaccountParams{{Subaccount: "0000", Default: true}, {Subaccount: "0000"}}},
			{name: "two defaults", in: []billing.CCBillSubaccountParams{{Subaccount: "0000", Default: true}, {Subaccount: "0001", Default: true}}},
			{name: "zero defaults with multiple", in: []billing.CCBillSubaccountParams{{Subaccount: "0000"}, {Subaccount: "0001"}}},
			{name: "both salt and clear_salt", in: []billing.CCBillSubaccountParams{{Subaccount: "0000", Default: true, Salt: &salt0, ClearSalt: true}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				doc := merchantdocs.PSP{Rail: "ccbill", Environment: "live", AccountID: "945280"}
				_, err := applyCCBillSubaccounts(&doc, tc.in, tc.in == nil)
				require.Error(t, err)
				var ae *apperr.Error
				require.ErrorAs(t, err, &ae)
				require.Equal(t, http.StatusBadRequest, ae.Status)
				require.Equal(t, billing.CodeInvalidParam, ae.Code)
				require.Equal(t, "subaccounts", ae.Param)
			})
		}
	})

	t.Run("pspFields emits Subaccounts with SaltConfigured booleans and never echoes raw salts", func(t *testing.T) {
		scope := PSPScope{
			Rail:      "ccbill",
			AccountID: "945280",
			Settings: map[string]any{
				config.CCBillSubaccountsKey:       []string{"0000", "0001"},
				config.CCBillDefaultSubaccountKey: "0001",
			},
			secrets: map[string]string{"salt.0001": salt1},
		}
		fields := pspFields(scope)
		require.Equal(t, "945280", fields.ClientAccnum)
		require.Equal(t, []billing.CCBillSubaccount{
			{Subaccount: "0000", Default: false, SaltConfigured: false},
			{Subaccount: "0001", Default: true, SaltConfigured: true},
		}, fields.Subaccounts)
		encoded, err := json.Marshal(fields)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), salt1)
	})

	t.Run("normalizeCredentials and normalizeClearCredentials refuse CCBill salt slots", func(t *testing.T) {
		svc := &Service{}
		for _, key := range []string{"salt", "salt.0000"} {
			_, err := svc.normalizeCredentials(t.Context(), "ccbill", map[string]string{key: "val"})
			require.Error(t, err)
			require.Contains(t, err.Error(), "subaccounts")

			_, err = normalizeClearCredentials("ccbill", []string{key})
			require.Error(t, err)
			require.Contains(t, err.Error(), "subaccounts")
		}
	})

	t.Run("probePaymentProviderCredentials forwards subaccounts settings to rail prober", func(t *testing.T) {
		prober := &recordingCCBillProber{StaticRail: rails.StaticRailFor(models.RailCCBill)}
		svc := &Service{
			rails: rails.NewRegistry(prober),
			Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		probed, err := svc.probePaymentProviderCredentials(t.Context(), billing.MerchantID(uuid.New()), merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "live",
			AccountID:   "945280",
			Settings: map[string]any{
				config.CCBillSubaccountsKey:       []string{"0000", "0001"},
				config.CCBillDefaultSubaccountKey: "0000",
			},
			Secrets: map[string]string{"datalink_username": "u", "datalink_password": "p"},
		})
		require.NoError(t, err)
		require.True(t, probed)
		require.Len(t, prober.reqs, 1)
		require.Equal(t, []string{"0000", "0001"}, prober.reqs[0].Settings[config.CCBillSubaccountsKey])
	})

	t.Run("UpdatePSP refuses combining archived with subaccounts", func(t *testing.T) {
		src := newMemWritableSource()
		cache := merchantdocs.NewCache(slog.New(slog.NewTextHandler(io.Discard, nil)), src)
		t.Cleanup(cache.Close)
		svc := &Service{config: cache, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

		archived := true
		subs := []billing.CCBillSubaccountParams{{Subaccount: "0000", Default: true}}
		_, err := svc.UpdatePSP(t.Context(), billing.MerchantID(uuid.New()), billing.PSPID(uuid.New()), billing.UpdatePSPParams{
			Archived:    &archived,
			Subaccounts: subs,
		})
		require.Error(t, err)
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "archived", ae.Param)
	})
}
