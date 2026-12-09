//go:build integration

package merchants

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/secretset"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Owner decision (2026-12-07): Add explicit admin action to clear a PSP's
// stored Vault credentials without archiving the PSP.
func TestUpdatePSPClearCredentialsLifecycleAndGuards(t *testing.T) {
	svc, database, src, alpha, _ := testSolanaPostgres(t)
	fpKey := make([]byte, 32)
	for i := range fpKey {
		fpKey[i] = byte(i + 1)
	}
	fp, err := NewCredentialFingerprinter(fpKey)
	require.NoError(t, err)
	svc.WithCredentialFingerprinter(fp)
	svc.config.SetRecord(svc.RecordConfigWrite)

	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")

	// Seed NMI, Stripe, CCBill, and Solana PSPs in Vault.
	const (
		nmiSecretKey     = "nmi_secret_key_never_echo_12345"
		nmiWebhookSecret = "nmi_whsec_preserve_me_67890"
		stripeSecretKey  = "sk_test_clear_never_echo_99999"
		stripeWhCurr     = "whsec_clear_curr_11111"
		stripeWhPrev     = "whsec_clear_prev_22222"
		ccbillSalt       = "ccbill_salt_never_echo_33333"
		ccbillDLUser     = "ccbill_dl_user_44444"
		ccbillDLPass     = "ccbill_dl_pass_55555"
	)

	_, err = src.PutPSP(ctx, alpha, "nmi-clear", merchantdocs.PSP{
		Rail:             "nmi",
		Environment:      "test",
		AccountID:        "gw_clear_1",
		TakesNewPayments: true,
		Settings:         map[string]any{"tokenization_key": "pub_nmi_keep"},
		Secrets: map[string]string{
			"security_key":           nmiSecretKey,
			"webhook_signing_secret": nmiWebhookSecret,
		},
	}, 0)
	require.NoError(t, err)

	overlapUntil := time.Now().UTC().Add(12 * time.Hour).Truncate(time.Second)
	_, err = src.PutPSP(ctx, alpha, "stripe-clear", merchantdocs.PSP{
		Rail:             "stripe",
		Environment:      "test",
		AccountID:        "acct_clear_1",
		TakesNewPayments: true,
		Settings: map[string]any{
			"publishable_key": "pk_test_keep_me",
		},
		Secrets: map[string]string{
			"secret_key":             stripeSecretKey,
			"webhook_signing_secret": stripeWhCurr,
		},
		WebhookSecretRing: &secretset.Ring{
			Current: &secretset.Entry{ID: "sec_curr", Value: stripeWhCurr, Hint: secretset.MaskHint(stripeWhCurr), CreatedAt: overlapUntil.Add(-12 * time.Hour)},
			Retiring: []secretset.Entry{
				{ID: "sec_prev", Value: stripeWhPrev, Hint: secretset.MaskHint(stripeWhPrev), CreatedAt: overlapUntil.Add(-24 * time.Hour), ExpiresAt: &overlapUntil},
			},
		},
	}, 0)
	require.NoError(t, err)

	_, err = src.PutPSP(ctx, alpha, "ccbill-clear", merchantdocs.PSP{
		Rail:             "ccbill",
		Environment:      "sandbox",
		AccountID:        "945280",
		TakesNewPayments: true,
		Settings: map[string]any{
			"subaccounts":        []string{"0011"},
			"default_subaccount": "0011",
		},
		Secrets: map[string]string{
			"salt.0011":         ccbillSalt,
			"datalink_username": ccbillDLUser,
			"datalink_password": ccbillDLPass,
		},
	}, 0)
	require.NoError(t, err)

	_, err = src.PutPSP(ctx, alpha, "solana-clear", merchantdocs.PSP{
		Rail:        "solana",
		Environment: "devnet",
		AccountID:   testSolanaTreasuryA,
		Secrets:     map[string]string{"rpc_url": "https://api.devnet.solana.com"},
	}, 0)
	require.NoError(t, err)

	_, err = svc.config.Reload(ctx, alpha)
	require.NoError(t, err)

	nmiPSP, err := svc.pspByKey(ctx, alpha, "nmi-clear")
	require.NoError(t, err)
	stripePSP, err := svc.pspByKey(ctx, alpha, "stripe-clear")
	require.NoError(t, err)
	ccbillPSP, err := svc.pspByKey(ctx, alpha, "ccbill-clear")
	require.NoError(t, err)
	solanaPSP, err := svc.pspByKey(ctx, alpha, "solana-clear")
	require.NoError(t, err)

	// Mark NMI and Stripe credentials validated, and bind a managed Stripe webhook endpoint.
	validatedAt := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	endpointID := "we_managed_clear_1"
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		q := database.Gen(ctx)
		if err := q.SetPSPCredentialsValidated(ctx, gen.SetPSPCredentialsValidatedParams{
			MerchantID: alpha.UUID(), ID: nmiPSP.ID.UUID(), ValidatedAt: &validatedAt,
		}); err != nil {
			return err
		}
		if err := q.SetPSPCredentialsValidated(ctx, gen.SetPSPCredentialsValidatedParams{
			MerchantID: alpha.UUID(), ID: stripePSP.ID.UUID(), ValidatedAt: &validatedAt,
		}); err != nil {
			return err
		}
		return q.SetPSPWebhookEndpoint(ctx, gen.SetPSPWebhookEndpointParams{
			MerchantID: alpha.UUID(), ID: stripePSP.ID.UUID(), EndpointID: &endpointID,
		})
	}))

	// 1. Refusals: unknown slot, operator-only slot, previous overlap slot, same-slot set+clear conflict,
	// takes_new_payments=true with account credential clear, single-half CCBill DataLink clear, CAS mismatch.
	t.Run("validation and CAS refusals", func(t *testing.T) {
		_, err := svc.UpdatePSP(ctx, alpha, nmiPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &nmiPSP.Revision,
			ClearCredentials: []string{"nonexistent_slot"},
		})
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "clear_credentials", ae.Param)
		require.NotContains(t, err.Error(), nmiSecretKey)

		_, err = svc.UpdatePSP(ctx, alpha, solanaPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &solanaPSP.Revision,
			ClearCredentials: []string{"rpc_url"},
		})
		ae = nil
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "clear_credentials", ae.Param)

		_, err = svc.UpdatePSP(ctx, alpha, nmiPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &nmiPSP.Revision,
			ClearCredentials: []string{"webhook_signing_secret_previous"},
		})
		ae = nil
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "clear_credentials", ae.Param)

		_, err = svc.UpdatePSP(ctx, alpha, nmiPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &nmiPSP.Revision,
			Credentials:      map[string]string{"security_key": "new_nmi_key"},
			ClearCredentials: []string{"security_key"},
		})
		ae = nil
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "clear_credentials", ae.Param)
		require.NotContains(t, err.Error(), "new_nmi_key")

		_, err = svc.UpdatePSP(ctx, alpha, nmiPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &nmiPSP.Revision,
			ClearCredentials: []string{"security_key"},
			TakesNewPayments: boolPtr(true),
		})
		ae = nil
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "takes_new_payments", ae.Param)

		for _, half := range []string{"datalink_username", "datalink_password"} {
			_, err = svc.UpdatePSP(ctx, alpha, ccbillPSP.ID, billing.UpdatePSPParams{
				ExpectedRevision: &ccbillPSP.Revision,
				ClearCredentials: []string{half},
			})
			ae = nil
			require.ErrorAs(t, err, &ae)
			require.Equal(t, http.StatusBadRequest, ae.Status)
			require.Equal(t, billing.CodeInvalidParam, ae.Code)
			require.Equal(t, "clear_credentials", ae.Param)
		}

		staleRev := nmiPSP.Revision + 99
		_, err = svc.UpdatePSP(ctx, alpha, nmiPSP.ID, billing.UpdatePSPParams{
			ExpectedRevision: &staleRev,
			ClearCredentials: []string{"security_key"},
		})
		require.ErrorIs(t, err, ErrRevisionMismatch)
	})

	// 2. Clearing NMI security_key removes it from Vault, turns takes_new_payments off, preserves
	// non-secret config & webhook_signing_secret, clears credentials_validated_at + credential_fingerprint,
	// keeps PSP unarchived, and audits without secret values.
	clearedNMI, err := svc.UpdatePSP(ctx, alpha, nmiPSP.ID, billing.UpdatePSPParams{
		ExpectedRevision: &nmiPSP.Revision,
		ClearCredentials: []string{"security_key"},
	})
	require.NoError(t, err)
	require.False(t, clearedNMI.Archived)
	require.False(t, clearedNMI.TakesNewPayments, "clearing required account credential must turn takes_new_payments off")
	require.Equal(t, billing.RailNMI, clearedNMI.Rail)
	require.Equal(t, billing.EnvironmentTest, clearedNMI.Environment)
	require.Equal(t, "gw_clear_1", clearedNMI.GatewayID)
	require.Equal(t, "pub_nmi_keep", clearedNMI.TokenizationKey)
	require.False(t, clearedNMI.Credentials["security_key"].Configured)
	require.Nil(t, clearedNMI.Credentials["security_key"].ValidatedAt)
	require.True(t, clearedNMI.Credentials["webhook_signing_secret"].Configured)
	require.Greater(t, clearedNMI.Revision, nmiPSP.Revision)

	// Response JSON must never contain the cleared or preserved secret values.
	respJSON, err := json.Marshal(clearedNMI)
	require.NoError(t, err)
	require.NotContains(t, string(respJSON), nmiSecretKey)
	require.NotContains(t, string(respJSON), nmiWebhookSecret)

	// Verify Vault document directly.
	reloaded, err := svc.config.Reload(ctx, alpha)
	require.NoError(t, err)
	nmiDoc := reloaded.PSPs["nmi-clear"].Value
	require.NotContains(t, nmiDoc.Secrets, "security_key")
	require.Equal(t, nmiWebhookSecret, nmiDoc.Secrets["webhook_signing_secret"])
	require.Equal(t, "gw_clear_1", nmiDoc.AccountID)
	require.False(t, nmiDoc.Archived)
	require.False(t, nmiDoc.TakesNewPayments)

	// Verify Postgres row cleared credentials_validated_at and credential_fingerprint.
	var row gen.BillingPsp
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		var err error
		row, err = database.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: nmiPSP.ID.UUID()})
		return err
	}))
	require.Nil(t, row.CredentialsValidatedAt)
	require.Nil(t, row.CredentialFingerprint)

	// Verify merchant_config_changes recorded the cleared slot without any secret value leakage.
	var changes []gen.ListConfigurationChangeLogRow
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		var err error
		changes, err = database.Gen(ctx).ListConfigurationChangeLog(ctx, alpha.UUID())
		return err
	}))
	foundNMIClearAudit := false
	for _, ch := range changes {
		raw := string(ch.Changes)
		require.NotContains(t, raw, nmiSecretKey, "audit log must never leak secret values")
		require.NotContains(t, raw, nmiWebhookSecret, "audit log must never leak secret values")
		if ch.ObjectType == string(billing.LogObjectPSP) && ch.ObjectID == "nmi-clear" && ch.Action == string(billing.LogActionUpdate) {
			var parsed struct {
				Fields map[string]json.RawMessage `json:"fields"`
			}
			require.NoError(t, json.Unmarshal(ch.Changes, &parsed))
			if _, hasSecretChange := parsed.Fields["secrets.security_key"]; hasSecretChange {
				foundNMIClearAudit = true
			}
		}
	}
	require.True(t, foundNMIClearAudit, "expected merchant_config_changes update recording secrets.security_key change")

	// 3. Clearing an already-empty valid slot is idempotent at current revision and refuses stale revision.
	_, err = svc.UpdatePSP(ctx, alpha, nmiPSP.ID, billing.UpdatePSPParams{
		ExpectedRevision: &nmiPSP.Revision,
		ClearCredentials: []string{"security_key"},
	})
	require.ErrorIs(t, err, ErrRevisionMismatch)

	idempotentNMI, err := svc.UpdatePSP(ctx, alpha, nmiPSP.ID, billing.UpdatePSPParams{
		ExpectedRevision: &clearedNMI.Revision,
		ClearCredentials: []string{"security_key"},
	})
	require.NoError(t, err)
	require.Equal(t, clearedNMI.Revision, idempotentNMI.Revision)
	require.False(t, idempotentNMI.Credentials["security_key"].Configured)
	require.False(t, idempotentNMI.TakesNewPayments)

	// 4. Stripe: clearing secret_key turns takes_new_payments off and preserves webhook_signing_secret + overlap +
	// managed endpoint; clearing webhook_signing_secret removes overlap and unbinds managed webhook_endpoint_id
	// synchronously inside SyncConfig (before any followStripeWebhooks pass).
	clearedStripeKey, err := svc.UpdatePSP(ctx, alpha, stripePSP.ID, billing.UpdatePSPParams{
		ExpectedRevision: &stripePSP.Revision,
		ClearCredentials: []string{"secret_key"},
	})
	require.NoError(t, err)
	require.False(t, clearedStripeKey.TakesNewPayments)
	require.False(t, clearedStripeKey.Credentials["secret_key"].Configured)
	require.Nil(t, clearedStripeKey.Credentials["secret_key"].ValidatedAt)
	require.True(t, clearedStripeKey.Credentials["webhook_signing_secret"].Configured)
	require.NotNil(t, clearedStripeKey.WebhookSecretRing)
	require.Len(t, clearedStripeKey.WebhookSecretRing.Retiring, 1)
	require.Equal(t, "pk_test_keep_me", clearedStripeKey.PublishableKey)
	require.Equal(t, "acct_clear_1", clearedStripeKey.AccountID)

	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		var err error
		row, err = database.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: stripePSP.ID.UUID()})
		return err
	}))
	require.NotNil(t, row.WebhookEndpointID, "clearing secret_key alone must preserve webhook_endpoint_id")
	require.Equal(t, endpointID, *row.WebhookEndpointID)

	clearedStripeWebhook, err := svc.UpdatePSP(ctx, alpha, stripePSP.ID, billing.UpdatePSPParams{
		ExpectedRevision: &clearedStripeKey.Revision,
		ClearCredentials: []string{"webhook_signing_secret"},
	})
	require.NoError(t, err)
	require.False(t, clearedStripeWebhook.Credentials["webhook_signing_secret"].Configured)
	require.Nil(t, clearedStripeWebhook.WebhookSecretRing)

	reloaded, err = svc.config.Reload(ctx, alpha)
	require.NoError(t, err)
	require.Empty(t, reloaded.PSPs["stripe-clear"].Value.Secrets)

	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		var err error
		row, err = database.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: stripePSP.ID.UUID()})
		return err
	}))
	require.Nil(t, row.WebhookEndpointID, "clearing webhook_signing_secret must unbind managed webhook_endpoint_id inside SyncConfig")

	// 5. CCBill: clearing BOTH optional DataLink credentials together preserves per-subaccount salt and takes_new_payments;
	// clearing the default subaccount's salt turns takes_new_payments off while keeping PSP unarchived.
	clearedCCBillDL, err := svc.UpdatePSP(ctx, alpha, ccbillPSP.ID, billing.UpdatePSPParams{
		ExpectedRevision: &ccbillPSP.Revision,
		ClearCredentials: []string{"datalink_username", "datalink_password"},
	})
	require.NoError(t, err)
	require.True(t, clearedCCBillDL.TakesNewPayments, "clearing optional DataLink credentials must keep takes_new_payments intact")
	require.Equal(t, []billing.CCBillSubaccount{{Subaccount: "0011", Default: true, SaltConfigured: true}}, clearedCCBillDL.Subaccounts)
	require.False(t, clearedCCBillDL.Credentials["datalink_username"].Configured)
	require.False(t, clearedCCBillDL.Credentials["datalink_password"].Configured)
	require.Equal(t, "945280", clearedCCBillDL.ClientAccnum)

	clearDefaultSalt := []billing.CCBillSubaccountParams{{Subaccount: "0011", Default: true, ClearSalt: true}}
	clearedCCBillAll, err := svc.UpdatePSP(ctx, alpha, ccbillPSP.ID, billing.UpdatePSPParams{
		ExpectedRevision: &clearedCCBillDL.Revision,
		Subaccounts:      clearDefaultSalt,
	})
	require.NoError(t, err)
	require.False(t, clearedCCBillAll.TakesNewPayments, "clearing default subaccount salt must turn takes_new_payments off")
	require.Equal(t, []billing.CCBillSubaccount{{Subaccount: "0011", Default: true, SaltConfigured: false}}, clearedCCBillAll.Subaccounts)
	require.False(t, clearedCCBillAll.Archived)

	// 6. Attempting to enable takes_new_payments while required payment credentials are missing is refused.
	for _, tc := range []struct {
		name string
		psp  billing.PSP
		slot string
	}{
		{name: "nmi missing security_key", psp: idempotentNMI, slot: "security_key"},
		{name: "stripe missing secret_key", psp: clearedStripeWebhook, slot: "secret_key"},
		{name: "ccbill missing salt", psp: clearedCCBillAll, slot: "salt"},
	} {
		_, err = svc.UpdatePSP(ctx, alpha, tc.psp.ID, billing.UpdatePSPParams{
			ExpectedRevision: &tc.psp.Revision,
			TakesNewPayments: boolPtr(true),
		})
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae, tc.name)
		require.Equal(t, http.StatusBadRequest, ae.Status, tc.name)
		require.Equal(t, billing.CodeInvalidParam, ae.Code, tc.name)
		require.Equal(t, "takes_new_payments", ae.Param, tc.name)
		require.Contains(t, ae.Message, tc.slot, tc.name)
	}
}

func TestStripeWebhookEndpointBindingAcrossReplicasAndManualRotation(t *testing.T) {
	svcA, database, src, alpha, _ := testSolanaPostgres(t)
	svcA.config.SetRecord(svcA.RecordConfigWrite)

	// Second replica sharing the same Vault source and Postgres DB.
	cacheB := merchantdocs.NewCache(svcA.Log, src)
	t.Cleanup(cacheB.Close)
	fpKey := make([]byte, 32)
	for i := range fpKey {
		fpKey[i] = byte(i + 1)
	}
	require.NoError(t, cacheB.SetDestructiveAdmissions(destructive.NewAdmissions(database, clockwork.NewRealClock(), destructive.ProviderOperations{}), fpKey))
	svcB, err := NewService(svcA.Log, database.DataPool(), cacheB, &billing.Config{})
	require.NoError(t, err)
	svcB.WithRails(rails.DefaultStatic())
	cacheB.SetSync(svcB.SyncConfig)
	cacheB.SetRecord(svcB.RecordConfigWrite)

	ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")
	_, err = src.PutPSP(ctx, alpha, "stripe-multi", merchantdocs.PSP{
		Rail:             "stripe",
		Environment:      "test",
		AccountID:        "acct_multi_1",
		TakesNewPayments: true,
		Secrets: map[string]string{
			"secret_key":             "sk_test_multi_11111",
			"webhook_signing_secret": "whsec_initial_11111",
		},
	}, 0)
	require.NoError(t, err)

	// Both replicas load the initial revision with whsec_initial_11111.
	_, err = svcA.config.Reload(ctx, alpha)
	require.NoError(t, err)
	_, err = svcB.config.Reload(ctx, alpha)
	require.NoError(t, err)

	psp, err := svcB.pspByKey(ctx, alpha, "stripe-multi")
	require.NoError(t, err)

	// Replica B publishes a managed Stripe webhook endpoint with a new signing secret.
	pub := svcB.StripeWebhookPublication(alpha, psp.ID.UUID())
	_, err = pub.Load(ctx)
	require.NoError(t, err)
	require.NoError(t, pub.Publish(ctx, "we_managed_replica_b", "whsec_managed_22222"))

	// Replica A reloads from its stale cached secret (whsec_initial_11111 -> whsec_managed_22222):
	// it must preserve Replica B's managed webhook_endpoint_id.
	_, err = svcA.config.Reload(ctx, alpha)
	require.NoError(t, err)

	var row gen.BillingPsp
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		var getErr error
		row, getErr = database.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: psp.ID.UUID()})
		return getErr
	}))
	require.NotNil(t, row.WebhookEndpointID, "peer replica reload must preserve managed webhook_endpoint_id")
	require.Equal(t, "we_managed_replica_b", *row.WebhookEndpointID)

	// An operator manually rotating webhook_signing_secret via UpdatePSP must unbind webhook_endpoint_id
	// synchronously before Reload/followStripeWebhooks runs.
	loaded, err := svcA.pspByKey(ctx, alpha, "stripe-multi")
	require.NoError(t, err)
	_, err = svcA.UpdatePSP(ctx, alpha, loaded.ID, billing.UpdatePSPParams{
		ExpectedRevision: &loaded.Revision,
		Credentials:      map[string]string{"webhook_signing_secret": "whsec_manual_33333"},
	})
	require.NoError(t, err)

	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, alpha), func(ctx context.Context) error {
		var getErr error
		row, getErr = database.Gen(ctx).GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: psp.ID.UUID()})
		return getErr
	}))
	require.Nil(t, row.WebhookEndpointID, "manual webhook_signing_secret rotation must unbind managed webhook_endpoint_id")
}
