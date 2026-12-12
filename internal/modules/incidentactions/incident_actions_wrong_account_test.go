package incidentactions

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

func TestDriftWrongAccountItemOffers(t *testing.T) {
	mid := uuid.New()
	pspID := billing.PSPID(uuid.New())
	subNoPay := billing.SubscriptionID(uuid.New())
	subPaid := billing.SubscriptionID(uuid.New())

	row := gen.BillingIncident{
		ID:         uuid.New(),
		MerchantID: &mid,
		Type:       incidents.DriftWrongAccount,
		State:      incidents.StateOpen,
	}

	noPayBody, err := json.Marshal(recommend.WrongAccountOffers(subNoPay, pspID, "ccbill-sub-0pay", true).Map())
	require.NoError(t, err)
	paidBody, err := json.Marshal(recommend.WrongAccountOffers(subPaid, pspID, "ccbill-sub-paid", false).Map())
	require.NoError(t, err)

	noPayItem := gen.BillingIncidentItem{Key: "subscription:" + subNoPay.UUID().String(), Body: noPayBody}
	paidItem := gen.BillingIncidentItem{Key: "subscription:" + subPaid.UUID().String(), Body: paidBody}

	require.Equal(t,
		[]string{string(incidents.ActionEndSubscription), string(incidents.ActionSoftDeleteSubscription)},
		ItemOffers(row, noPayItem, false),
		"zero-payment wrong-account item offers both end_subscription and soft_delete_subscription",
	)
	require.Equal(t,
		[]string{string(incidents.ActionEndSubscription)},
		ItemOffers(row, paidItem, false),
		"wrong-account item with recorded payments offers only end_subscription",
	)
}
