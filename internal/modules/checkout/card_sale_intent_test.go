package checkout

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestCardSaleIntentHandlerCanonicalAndLegacyNMISale(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(now)
	collector := NewCollector(Deps{Clock: clock})
	h := NewCardSaleIntentHandler(slog.Default(), collector)

	require.Equal(t, payments.TypeCardSale, h.Type())
	require.True(t, h.CommitsTerminalOutcome())
	keepPayload, keepEvidence := h.PrunePolicy()
	require.True(t, keepPayload)
	require.True(t, keepEvidence)
	require.Equal(t, "nmi_sale:order:abc", NMISaleIdempotencyKey("order:abc"), "idempotency key namespace stays nmi_sale: for rolling-deploy replay safety")

	pspID := uuid.New()
	mid := uuid.New()
	customerID := uuid.New()
	invoiceID := uuid.New()
	amount := int64(5_000_000)
	currency := "USD"
	fp := sha256.Sum256([]byte("fp"))

	for _, intentType := range []string{payments.TypeCardSale, payments.TypeNMISale} {
		t.Run(intentType, func(t *testing.T) {
			opID := uuid.New()
			payload := payments.NMISalePayload{
				RequestFingerprint: hex.EncodeToString(fp[:]),
				Provider:           "stripe",
				PSP:                "primary",
				Amount:             amount,
				Currency:           currency,
				Description:        "Invoice test",
				UserID:             customerID.String(),
				PaymentMethodID:    uuid.New(),
				Instrument: payments.FrozenInstrument{
					Custodian:       models.CustodianStripe,
					CustodianID:     pspID,
					PSPID:           pspID,
					RailCustomerRef: "cus_123",
					RailMethodRef:   "pm_123",
				},
				PaymentID:  uuid.New(),
				AcceptedAt: now.Add(-(subscriptions.EngineAuthenticationWindow + time.Minute)),
				InvoiceID:  invoiceID,
			}
			raw, err := json.Marshal(payload)
			require.NoError(t, err)

			row := gen.BillingProviderIntent{
				ID:             opID,
				MerchantID:     mid,
				Rail:           "stripe",
				IntentType:     intentType,
				PspID:          &pspID,
				CustomerID:     &customerID,
				InvoiceID:      &invoiceID,
				Amount:         &amount,
				Currency:       &currency,
				Payload:        raw,
				IdempotencyKey: NMISaleIdempotencyKey("order:" + opID.String()),
				NextAttemptAt:  now,
				Origin:         string(intents.OriginUser),
			}

			// Replay preserves the stored intent_type (legacy nmi_sale stays nmi_sale, new card_sale stays card_sale).
			replay := saleReplayParams(row)
			require.Equal(t, intentType, replay.IntentType)
			require.Equal(t, opID, replay.OperationID)

			// Relevance and abandoned-authentication checks accept both canonical and legacy intent types.
			rel, err := h.CheckRelevance(t.Context(), row)
			require.NoError(t, err)
			require.True(t, rel.Applicable)
			require.True(t, h.authenticationAbandoned(row))

			// Execute parks cleanly when DB is unwired (confirming handler accepts both intent types).
			out := h.Execute(t.Context(), row)
			require.Equal(t, intents.OutcomeParked, out.Class)
		})
	}

	// Empty IntentType on saleReplayParams defaults to canonical card_sale.
	defaultReplay := saleReplayParams(gen.BillingProviderIntent{PspID: &pspID, Rail: "nmi"})
	require.Equal(t, payments.TypeCardSale, defaultReplay.IntentType)
}
