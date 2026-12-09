package merchants

import (
	"context"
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

func TestCCBillDataLinkAccountLevelSettingsRoundTripAndValidation(t *testing.T) {
	on := true
	off := false

	t.Run("validatePSPSettings accepts boolean on ccbill and rejects other rails", func(t *testing.T) {
		require.NoError(t, validatePSPSettings("ccbill", apiSettings(nil, nil, &on), nil))
		require.NoError(t, validatePSPSettings("ccbill", apiSettings(nil, nil, &off), nil))

		for _, rail := range []string{"nmi", "stripe", "solana"} {
			err := validatePSPSettings(rail, apiSettings(nil, nil, &on), nil)
			require.Error(t, err, "rail=%s must reject datalink_account_level", rail)
			var ae *apperr.Error
			require.ErrorAs(t, err, &ae)
			require.Equal(t, http.StatusBadRequest, ae.Status)
			require.Equal(t, billing.CodeInvalidParam, ae.Code)
			require.Equal(t, config.DataLinkAccountLevelKey, ae.Param)
		}

		err := validatePSPSettings("ccbill", map[string]any{config.DataLinkAccountLevelKey: "true"}, nil)
		require.Error(t, err)
	})

	t.Run("mergeSettings stores true and clears default-off false", func(t *testing.T) {
		merged := mergeSettings(nil, apiSettings(nil, nil, &on))
		require.Equal(t, map[string]any{config.DataLinkAccountLevelKey: true}, merged)

		cleared := mergeSettings(merged, apiSettings(nil, nil, &off))
		require.Nil(t, cleared)
	})

	t.Run("pspFields maps DataLinkAccountLevel from scope settings", func(t *testing.T) {
		scope := PSPScope{
			Rail:      "ccbill",
			AccountID: "945280-0001",
			Settings:  map[string]any{config.DataLinkAccountLevelKey: true},
		}
		fields := pspFields(scope)
		require.Equal(t, "945280", fields.ClientAccnum)
		require.Equal(t, "0001", fields.ClientSubacc)
		require.True(t, fields.DataLinkAccountLevel)

		scope.Settings = nil
		require.False(t, pspFields(scope).DataLinkAccountLevel)
	})

	t.Run("shouldReprobeCCBillDataLink triggers only when toggling with datalink credentials configured", func(t *testing.T) {
		creds := map[string]string{"salt": "s", "datalink_username": "u", "datalink_password": "p"}
		prevOff := map[string]any(nil)
		nextOn := map[string]any{config.DataLinkAccountLevelKey: true}

		require.True(t, shouldReprobeCCBillDataLink("ccbill", &on, prevOff, nextOn, creds))
		require.True(t, shouldReprobeCCBillDataLink("ccbill", &off, nextOn, prevOff, creds))
		require.False(t, shouldReprobeCCBillDataLink("ccbill", &on, nextOn, nextOn, creds))
		require.False(t, shouldReprobeCCBillDataLink("ccbill", nil, prevOff, nextOn, creds))
		require.False(t, shouldReprobeCCBillDataLink("ccbill", &on, prevOff, nextOn, map[string]string{"salt": "s"}))
		require.False(t, shouldReprobeCCBillDataLink("stripe", &on, prevOff, nextOn, creds))
	})

	t.Run("probePaymentProviderCredentials forwards Settings to rail prober", func(t *testing.T) {
		prober := &recordingCCBillProber{StaticRail: rails.StaticRailFor(models.RailCCBill)}
		svc := &Service{
			rails: rails.NewRegistry(prober),
			Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		probed, err := svc.probePaymentProviderCredentials(t.Context(), billing.MerchantID(uuid.New()), merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "live",
			AccountID:   "945280-0001",
			Settings:    map[string]any{config.DataLinkAccountLevelKey: true},
			Secrets:     map[string]string{"salt": "s", "datalink_username": "u", "datalink_password": "p"},
		})
		require.NoError(t, err)
		require.True(t, probed)
		require.Len(t, prober.reqs, 1)
		require.Equal(t, true, prober.reqs[0].Settings[config.DataLinkAccountLevelKey])
	})

	t.Run("UpdatePSP refuses combining archived with datalink_account_level", func(t *testing.T) {
		src := newMemWritableSource()
		cache := merchantdocs.NewCache(slog.New(slog.NewTextHandler(io.Discard, nil)), src)
		t.Cleanup(cache.Close)
		svc := &Service{config: cache, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

		archived := true
		_, err := svc.UpdatePSP(t.Context(), billing.MerchantID(uuid.New()), billing.PSPID(uuid.New()), billing.UpdatePSPParams{
			Archived:             &archived,
			DataLinkAccountLevel: &on,
		})
		require.Error(t, err)
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "archived", ae.Param)
	})
}
