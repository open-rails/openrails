package nmi

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
)

func TestCardVaultEditObserved(t *testing.T) {
	edit := cardVaultUpdate("vault", "second", billing.UpdatePaymentMethodParams{
		ExpMonth: new(3), ExpYear: new(2036),
		BillingDetails: &billing.BillingDetails{Address: &billing.BillingAddress{PostalCode: new("62702")}},
	})
	customer := nmiint.V5Customer{ID: "vault", Billing: []nmiint.V5CustomerBilling{
		{ID: "first", Zip: "62702", PaymentDetails: nmiint.V5BillingCardData{CardExp: "0336"}},
		{ID: "second", Zip: "62701", PaymentDetails: nmiint.V5BillingCardData{CardExp: "0336"}},
	}}
	require.False(t, cardVaultEditObserved(customer, edit), "another entry cannot confirm the edit")
	customer.Billing[1].Zip = "62702"
	customer.Billing[1].PaymentDetails.CardExp = "0436"
	require.False(t, cardVaultEditObserved(customer, edit), "every changed field must match")
	customer.Billing[1].PaymentDetails.CardExp = "0336"
	require.True(t, cardVaultEditObserved(customer, edit))
	customer.ID = "other-vault"
	require.False(t, cardVaultEditObserved(customer, edit))
}
