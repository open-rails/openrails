package recommend

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestMultiActionOffersRoundTrip(t *testing.T) {
	subID := billing.SubscriptionID(uuid.New())
	pspID := billing.PSPID(uuid.New())
	payID := billing.PaymentID(uuid.New())

	offers := NewOffers(ActionCancelAndRefund, map[string]ActionOffer{
		ActionAdoptOrRevive:          AdoptOrReviveParams(subID, pspID, "nmi_123"),
		ActionCancelProviderSchedule: CancelProviderScheduleParams(pspID, "nmi_123", subID),
		ActionCancelAndRefund:        CancelAndRefundScheduleParams(pspID, "nmi_123", subID, []billing.PaymentID{payID}),
	})

	ev := map[string]any{"drift_class": "still_billing_canceled_solo"}
	offers.Apply(ev)

	b, err := json.Marshal(map[string]any{"local": ev})
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(b, &decoded))

	got, ok := FromEvidence(decoded)
	require.True(t, ok)
	require.Equal(t, ActionCancelAndRefund, got.RecommendedAction)
	require.Len(t, got.Actions, 3)

	adoptParams, ok := got.Params(ActionAdoptOrRevive)
	require.True(t, ok)
	require.Equal(t, subID.String(), adoptParams["subscription_id"])
	require.Equal(t, pspID.String(), adoptParams["psp_id"])
	require.Equal(t, "nmi_123", adoptParams["rail_subscription_id"])

	cancelOnlyParams, ok := got.Params(ActionCancelProviderSchedule)
	require.True(t, ok)
	require.Equal(t, subID.String(), cancelOnlyParams["subscription_id"])

	cancelRefundParams, ok := got.Params(ActionCancelAndRefund)
	require.True(t, ok)
	require.Equal(t, []any{payID.String()}, cancelRefundParams["payment_ids"])

	_, ok = got.Params(ActionRefundCharge)
	require.False(t, ok)
}

func TestFromEvidencePreservesExactJSONNumbers(t *testing.T) {
	ev := map[string]any{
		ActionsKey: map[string]any{
			ActionRefundCharge: map[string]any{
				"refund_payment_id": billing.PaymentID(uuid.New()).String(),
				"amount":            int64(9990000),
			},
		},
		RecommendedActionKey: ActionRefundCharge,
	}
	got, ok := FromEvidence(ev)
	require.True(t, ok)
	params, ok := got.Params(ActionRefundCharge)
	require.True(t, ok)
	num, isNum := params["amount"].(json.Number)
	require.True(t, isNum, "amount decodes as json.Number, got %T", params["amount"])
	require.Equal(t, "9990000", num.String())
}

func TestFromEvidenceEmptyReturnsFalse(t *testing.T) {
	_, ok := FromEvidence(nil)
	require.False(t, ok)
	_, ok = FromEvidence(map[string]any{})
	require.False(t, ok)
	_, ok = FromEvidence(map[string]any{"actions": map[string]any{}})
	require.False(t, ok)
}

func TestDuplicateSubscriptionOffersAlwaysScopesLatest(t *testing.T) {
	dupID := billing.SubscriptionID(uuid.New())
	keptID := billing.SubscriptionID(uuid.New())
	pspID := billing.PSPID(uuid.New())
	payID := billing.PaymentID(uuid.New())

	offers := DuplicateSubscriptionOffers(dupID, keptID, pspID, "nmi_42", payID, ActionCancelAndRefund)
	require.Equal(t, ActionCancelAndRefund, offers.RecommendedAction)

	cancelRefund, ok := offers.Params(ActionCancelAndRefund)
	require.True(t, ok)
	require.Equal(t, dupID.String(), cancelRefund["subscription_id"])
	require.Equal(t, keptID.String(), cancelRefund["kept_subscription_id"])
	require.Equal(t, "latest", cancelRefund["refund_scope"])
	require.Equal(t, payID.String(), cancelRefund["refund_payment_id"])
	require.Equal(t, pspID.String(), cancelRefund["psp_id"])
	require.Equal(t, "nmi_42", cancelRefund["rail_subscription_id"])

	cancelOnly, ok := offers.Params(ActionCancelProviderSchedule)
	require.True(t, ok)
	require.NotContains(t, cancelOnly, "refund_scope")
	require.NotContains(t, cancelOnly, "refund_payment_id")

	withCredit := offers.WithCreditAndTakeover(dupID, keptID, pspID, "nmi_42", "USD", 28_000_000)
	require.Equal(t, ActionCreditAndTakeover, withCredit.RecommendedAction)
	require.Equal(t, ActionCancelAndRefund, offers.RecommendedAction, "original Offers must not be mutated")
	creditParams, ok := withCredit.Params(ActionCreditAndTakeover)
	require.True(t, ok)
	require.Equal(t, dupID.String(), creditParams["subscription_id"])
	require.Equal(t, keptID.String(), creditParams["kept_subscription_id"])
	require.Equal(t, pspID.String(), creditParams["psp_id"])
	require.Equal(t, "nmi_42", creditParams["rail_subscription_id"])
	require.Equal(t, "USD", creditParams["currency"])
	require.Equal(t, "28000000", creditParams["credit_amount"])
}
