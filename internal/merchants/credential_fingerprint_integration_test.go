//go:build integration

package merchants

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
)

func TestSupersededPSPGuardsCredentialAndWebhookUpdates(t *testing.T) {
	_, database, _, alpha, _ := testSolanaPostgres(t)
	ctx := merchant.WithID(t.Context(), alpha)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	fpSum := sha256.Sum256([]byte("shared-gateway-secret"))
	fp := hex.EncodeToString(fpSum[:])
	digestSum := sha256.Sum256([]byte("webhook-config-v1"))
	digest := hex.EncodeToString(digestSum[:])
	endpoint := "we_12345"

	pspA := uuid.New()
	pspB := uuid.New()

	err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspA, MerchantID: alpha.UUID(), Key: "stripe-primary", Rail: "stripe", Environment: "test", AccountID: "acct_old",
		})
		require.NoError(t, err)
		n, err := q.SupersedePSP(ctx, gen.SupersedePSPParams{MerchantID: alpha.UUID(), ID: pspA})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)

		// Register replacement live PSP under the same key.
		_, err = q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspB, MerchantID: alpha.UUID(), Key: "stripe-primary", Rail: "stripe", Environment: "test", AccountID: "acct_new",
		})
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	// Stale pod sync tries to write fingerprint, duplicate marker, validated_at,
	// webhook_endpoint_id, and webhook_digest onto superseded PSP A.
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		dup, err := recordCredentialFingerprint(ctx, tx, alpha.UUID(), pspA, fp, now)
		require.NoError(t, err)
		require.False(t, dup)

		marked, err := markDuplicate(ctx, q, alpha.UUID(), pspA, &fp, now)
		require.NoError(t, err)
		require.False(t, marked)

		require.NoError(t, q.SetPSPCredentialsValidated(ctx, gen.SetPSPCredentialsValidatedParams{
			MerchantID: alpha.UUID(), ID: pspA, ValidatedAt: &now,
		}))
		require.NoError(t, q.SetPSPWebhookEndpoint(ctx, gen.SetPSPWebhookEndpointParams{
			MerchantID: alpha.UUID(), ID: pspA, EndpointID: &endpoint,
		}))
		require.NoError(t, q.SetPSPWebhookDigest(ctx, gen.SetPSPWebhookDigestParams{
			MerchantID: alpha.UUID(), ID: pspA, Digest: digest,
		}))

		rowA, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: pspA})
		require.NoError(t, err)
		require.NotNil(t, rowA.SupersededAt)
		require.Nil(t, rowA.CredentialFingerprint, "superseded PSP must not reclaim a live fingerprint")
		require.Nil(t, rowA.CredentialDuplicateAt, "superseded PSP must not be marked duplicate")
		require.Nil(t, rowA.CredentialsValidatedAt, "superseded PSP must not update credentials_validated_at")
		require.Nil(t, rowA.WebhookEndpointID, "superseded PSP must not update webhook_endpoint_id")
		require.Nil(t, rowA.WebhookDigest, "superseded PSP must not update webhook_digest")

		// Live PSP B can claim the fingerprint without colliding on psps_live_credential_fingerprint_key,
		// and accepts all live metadata updates normally.
		dup, err = recordCredentialFingerprint(ctx, tx, alpha.UUID(), pspB, fp, now)
		require.NoError(t, err)
		require.False(t, dup)
		require.NoError(t, q.SetPSPCredentialsValidated(ctx, gen.SetPSPCredentialsValidatedParams{
			MerchantID: alpha.UUID(), ID: pspB, ValidatedAt: &now,
		}))
		require.NoError(t, q.SetPSPWebhookEndpoint(ctx, gen.SetPSPWebhookEndpointParams{
			MerchantID: alpha.UUID(), ID: pspB, EndpointID: &endpoint,
		}))
		require.NoError(t, q.SetPSPWebhookDigest(ctx, gen.SetPSPWebhookDigestParams{
			MerchantID: alpha.UUID(), ID: pspB, Digest: digest,
		}))

		rowB, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: alpha.UUID(), ID: pspB})
		require.NoError(t, err)
		require.NotNil(t, rowB.CredentialFingerprint)
		require.Equal(t, fp, *rowB.CredentialFingerprint)
		require.NotNil(t, rowB.CredentialsValidatedAt)
		require.NotNil(t, rowB.WebhookEndpointID)
		require.Equal(t, endpoint, *rowB.WebhookEndpointID)
		require.NotNil(t, rowB.WebhookDigest)
		require.Equal(t, digest, *rowB.WebhookDigest)
		return nil
	})
	require.NoError(t, err)

	require.Zero(t, countIncidentsByType(t, ctx, database, alpha, incidents.ConfigInvalid),
		"superseded PSP must not raise config.invalid gateway_account incidents")
}
