package intents

import (
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func invalidParam(field, message string) error {
	return apperr.Invalidf("%s", message).WithParam(field)
}

func requireUUID(field string, id uuid.UUID) error {
	if id == uuid.Nil {
		return invalidParam(field, field+" is required")
	}
	return nil
}

func requireMerchantID(field string, id billing.MerchantID) error {
	if id.IsZero() {
		return invalidParam(field, field+" is required")
	}
	return nil
}
