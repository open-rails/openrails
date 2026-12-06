package webhooks

import (
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

// ProviderOperationID reads the pin_ collection id a provider echoes back.
func ProviderOperationID(raw string) (uuid.UUID, bool) {
	id, err := billing.ParseProviderOperationID(strings.TrimSpace(raw))
	if err != nil || id.IsZero() {
		return uuid.Nil, false
	}
	return id.UUID(), true
}

type BillingError struct {
	Type    string                 `json:"type"`
	Message string                 `json:"message"`
	Context map[string]interface{} `json:"context"`
	Err     error                  `json:"-"`
}

func (be *BillingError) Error() string {
	if be.Err != nil {
		return fmt.Sprintf("%s: %s (%v)", be.Type, be.Message, be.Err)
	}
	return fmt.Sprintf("%s: %s", be.Type, be.Message)
}

func (be *BillingError) Unwrap() error {
	return be.Err
}

const (
	ErrorTypeValidation    = "validation_error"
	ErrorTypeAmount        = "amount_mismatch"
	ErrorTypeDuplicate     = "duplicate_transaction"
	ErrorTypeStatusChange  = "invalid_status_change"
	ErrorTypeBusinessLogic = "business_logic_error"
	ErrorTypeDatabase      = "database_error"
	ErrorTypeNotFound      = "not_found"
)

func NewBillingError(errorType, message string, context map[string]interface{}, err error) *BillingError {
	return &BillingError{
		Type:    errorType,
		Message: message,
		Context: context,
		Err:     err,
	}
}
