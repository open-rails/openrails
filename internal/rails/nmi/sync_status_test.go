package nmi

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestCardsCompleteRequiresVerifiedSyncStatus(t *testing.T) {
	brand := "visa"
	last4 := "4242"
	month := int16(12)
	year := int16(2030)

	verified := gen.BillingPaymentMethod{
		CardBrand:    &brand,
		CardLast4:    &last4,
		CardExpMonth: &month,
		CardExpYear:  &year,
		SyncStatus:   string(models.SyncStatusVerified),
	}
	require.True(t, cardsComplete([]gen.BillingPaymentMethod{verified}))

	unverified := verified
	unverified.SyncStatus = string(models.SyncStatusUnverified)
	require.False(t, cardsComplete([]gen.BillingPaymentMethod{unverified}), "unverified cards must not skip vault re-pulls")

	unconfirmed := verified
	unconfirmed.SyncStatus = string(models.SyncStatusUnconfirmed)
	require.False(t, cardsComplete([]gen.BillingPaymentMethod{unconfirmed}), "unconfirmed cards must not skip vault re-pulls")

	require.False(t, cardsComplete([]gen.BillingPaymentMethod{verified, unverified}))
}
