package service

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestCreateMerchantInvoiceRejectsPANInNonCardFields(t *testing.T) {
	svc := &Service{}
	_, _, err := svc.CreateMerchantInvoice(t.Context(), billing.CreateInvoiceParams{
		CustomerID: billing.CustomerID(uuid.New()),
		PayURL: &billing.InvoicePayURLParams{
			SuccessURL: "https://shop.example/return?card=4111111111111111",
		},
	}, "idem-pan-invoice")
	require.Error(t, err)
	var apiErr *apperr.Error
	require.True(t, errors.As(err, &apiErr), "expected apperr.Error, got %T: %v", err, err)
	require.Equal(t, billing.CodeInvalidParam, apiErr.Code)
	require.Contains(t, apiErr.Message, "a card number is accepted only in a card field")
	require.Equal(t, "pay_url.success_url", apiErr.Param)
}
