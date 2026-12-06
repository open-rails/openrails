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

func TestDirectCardIdempotencyDigestsDistinguishCards(t *testing.T) {
	visa, err := billing.NewCard("4000000000000366", 12, 2035, "123")
	require.NoError(t, err)
	defer visa.Zero()

	visaSame, err := billing.NewCard("4000000000000366", 12, 2035, "123")
	require.NoError(t, err)
	defer visaSame.Zero()

	amex, err := billing.NewCard("378282246310005", 12, 2035, "8473")
	require.NoError(t, err)
	defer amex.Zero()

	visaDiffExp, err := billing.NewCard("4000000000000366", 11, 2036, "123")
	require.NoError(t, err)
	defer visaDiffExp.Zero()

	d1 := invoiceDigest(billing.PayParams{Payment: billing.PaymentParams{Card: visa}})
	dSame := invoiceDigest(billing.PayParams{Payment: billing.PaymentParams{Card: visaSame}})
	dAmex := invoiceDigest(billing.PayParams{Payment: billing.PaymentParams{Card: amex}})
	dExp := invoiceDigest(billing.PayParams{Payment: billing.PaymentParams{Card: visaDiffExp}})
	require.Equal(t, d1, dSame)
	require.NotEqual(t, d1, dAmex)
	require.NotEqual(t, d1, dExp)

	c1, err := checkoutRequestDigest(billing.CreateMyCheckoutSessionParams{Payment: &billing.PaymentParams{Card: visa}})
	require.NoError(t, err)
	cSame, err := checkoutRequestDigest(billing.CreateMyCheckoutSessionParams{Payment: &billing.PaymentParams{Card: visaSame}})
	require.NoError(t, err)
	cAmex, err := checkoutRequestDigest(billing.CreateMyCheckoutSessionParams{Payment: &billing.PaymentParams{Card: amex}})
	require.NoError(t, err)
	cExp, err := checkoutRequestDigest(billing.CreateMyCheckoutSessionParams{Payment: &billing.PaymentParams{Card: visaDiffExp}})
	require.NoError(t, err)
	require.Equal(t, c1, cSame)
	require.NotEqual(t, c1, cAmex)
	require.NotEqual(t, c1, cExp)
}
