package checkout

import (
	"encoding/json"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
)

func saleReplayParams(in gen.BillingProviderIntent) intents.EnqueueParams {
	intentType := in.IntentType
	if intentType == "" {
		intentType = payments.TypeCardSale
	}
	return intents.EnqueueParams{MerchantID: in.MerchantID, Provider: in.Rail, PspID: *in.PspID, IntentType: intentType, OperationID: in.ID, PriceID: in.PriceID, Payload: json.RawMessage(in.Payload), IdempotencyKey: in.IdempotencyKey, NextAttemptAt: in.NextAttemptAt, Origin: intents.Origin(in.Origin)}
}
