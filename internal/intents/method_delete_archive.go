package intents

import (
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/gen"
)

// DeletedMethod validates a terminal instrument decision without requiring the
// removed row. Archives use its immutable customer/ID to explain nullable history.
func DeletedMethod(in gen.BillingProviderIntent) (uuid.UUID, uuid.UUID, error) {
	invalid := errors.New("invalid terminal payment-method deletion")
	if in.ID == uuid.Nil || in.MerchantID == uuid.Nil || in.IntentType != TypeMethodDelete || in.Status != StatusSucceeded {
		return uuid.Nil, uuid.Nil, invalid
	}
	adapter, ok := methodDeleteCodec(in.Rail)
	if !ok {
		return uuid.Nil, uuid.Nil, invalid
	}
	return adapter.ValidateArchived(in)
}

func deletedMethodActorMatches(in gen.BillingProviderIntent, customer uuid.UUID) bool {
	switch Origin(in.Origin) {
	case OriginUser:
		if in.Actor == nil {
			return false
		}
		actor, err := uuid.Parse(*in.Actor)
		return err == nil && actor == customer
	case OriginAdmin, OriginSystem:
		return true
	default:
		return false
	}
}
