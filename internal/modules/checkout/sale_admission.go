package checkout

import (
	"encoding/json"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/payments"
)

func saleReplayParams(in gen.BillingAction) intents.EnqueueParams {
	return intents.EnqueueParams{
		MerchantID:           in.MerchantID,
		Provider:             in.Rail,
		PspID:                *in.PspID,
		IntentType:           payments.TypeCardSale,
		OperationID:          in.ID,
		PriceID:              in.PriceID,
		Payload:              json.RawMessage(in.Payload),
		IdempotencyKey:       in.IdempotencyKey,
		NextAttemptAt:        in.NextAttemptAt,
		Origin:               intents.Origin(in.Origin),
		FailoverGroupID:      in.FailoverGroupID,
		FailoverHop:          in.FailoverHop,
		FailoverFromActionID: in.FailoverFromActionID,
	}
}
