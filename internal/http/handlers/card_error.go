package handlers

import (
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/service"
)

// paymentRefusalError maps an NMI failure code (localization id or numeric
// response code) onto the shared payment refusal envelope.
func paymentRefusalError(failureCode string) *api.APIError {
	return service.RailPaymentRefusalError("nmi", failureCode, "")
}
