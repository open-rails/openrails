package basistheory

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
)

func TestDecodeMethodDeleteAcceptsSystemRetentionOrigin(t *testing.T) {
	mid, cid, pmid, vaultID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, kind := range []string{models.CustodianPlatform, models.CustodianBasisTheory} {
		payload, err := json.Marshal(MethodDeletePayload{
			CustomerID:      cid,
			PaymentMethodID: pmid,
			Instrument: payments.FrozenInstrument{
				Custodian:     kind,
				CustodianID:   vaultID,
				RailMethodRef: "tok_abc123",
			},
			TenantID:      "tenant_1",
			Environment:   "test",
			ErasedBy:      string(payments.ErasureByRetention),
			ErasureReason: string(payments.ErasureReasonExpired),
		})
		require.NoError(t, err)
		action := gen.BillingAction{
			ID:             uuid.New(),
			MerchantID:     mid,
			IntentType:     intents.TypeMethodDelete,
			Rail:           kind,
			CardVaultID:    &vaultID,
			Origin:         string(intents.OriginSystem),
			IdempotencyKey: intents.MethodDeleteKey(pmid),
			Payload:        payload,
		}
		decoded, err := DecodeMethodDelete(action)
		require.NoError(t, err, "kind=%s", kind)
		require.Equal(t, string(payments.ErasureByRetention), decoded.ErasedBy)
		require.Equal(t, string(payments.ErasureReasonExpired), decoded.ErasureReason)
	}
}
