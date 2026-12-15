//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/nmimock"
)

func TestNMIChargebackCard(t *testing.T) {
	t.Run("OR-J46-S25/a-nmi-chargeback-matches-the-card-on-the-original-payment", func(t *testing.T) {
		for _, tc := range []struct {
			name                  string
			legacyInvalidSnapshot bool
		}{
			{name: "original-card"},
			{name: "legacy-fallback", legacyInvalidSnapshot: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
				require.NoError(t, err)
				require.Len(t, paid.Items, 1)
				charge := paid.Items[0]
				require.NotNil(t, charge.Card)
				require.Equal(t, ptr("4242"), charge.Card.Last4)
				require.NotNil(t, charge.PSPID)

				status, body := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
					PSPID: *charge.PSPID, Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "1881", Exp: "1235"}),
					BillingDetails: billedTo("US", "10001"),
				})
				require.Equal(t, http.StatusCreated, status, string(body))
				var replacement billing.PaymentMethod
				require.NoError(t, json.Unmarshal(body, &replacement))
				updated, err := invoke[*billing.Subscription](t.Context(), a.alpha, "SetSubscriptionPaymentMethod", sub.ID, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &replacement.ID})
				require.NoError(t, err)
				require.Equal(t, &replacement.ID, updated.PaymentMethodID)

				last4 := "4242"
				if tc.legacyInvalidSnapshot {
					// Older payment evidence may not contain four usable digits.
					tag, err := a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "payments"}.Sanitize()+
						" SET card_last4 = '42?' WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), charge.ID.UUID())
					require.NoError(t, err)
					require.EqualValues(t, 1, tag.RowsAffected())
					last4 = "1881"
				} else {
					other := receiveNMIChargebackForCard(t, a, charge, "replacement-card", "1881")
					require.Nil(t, other.PaymentID, "the replacement card did not make the original charge")
					require.Nil(t, other.ReversalPaymentID)
				}

				dispute := receiveNMIChargebackForCard(t, a, charge, "charge-card", last4)
				require.Equal(t, &charge.ID, dispute.PaymentID)
				require.NotNil(t, dispute.ReversalPaymentID)
				payment, err := a.alpha.Payments().Get(t.Context(), charge.ID)
				require.NoError(t, err)
				require.Len(t, payment.Refunds, 1)
				require.Equal(t, *dispute.ReversalPaymentID, payment.Refunds[0].ID)
			})
		}
	})

	t.Run("OR-J46-S302/an-unreadable-nmi-chargeback-batch-is-recorded-for-a-person-not-dropped", func(t *testing.T) {
		a, _ := newNMIWorld(t)
		// Its chargebacks are no list: nothing is booked, the delivery is
		// answered once, and the batch waits on a person.
		event := map[string]any{"event_id": "unreadable-batch", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
			"merchant": map[string]string{"id": "critical-gateway"}, "count": 1, "chargebacks": "not a list"}}
		for _, nonce := range []string{"unreadable-first", "unreadable-again"} {
			status, body := nmiSignedDelivery(t, a, event, nonce)
			require.Equal(t, http.StatusOK, status, body)
		}
		cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
		require.NoError(t, err)
		require.Empty(t, cases.Items)
		unbooked := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", "")
		require.Len(t, unbooked, 1)
		require.Equal(t, "nmi:chargeback_batch:unreadable-batch", unbooked[0].ItemKey)
	})
}

func receiveNMIChargebackForCard(t *testing.T, a *authorityWorld, charge billing.Payment, ref, last4 string) billing.Dispute {
	t.Helper()
	return reportNMIChargeback(t, a, ref, "10.00", "", charge.CreatedAt, last4)
}

func reportNMIChargeback(t *testing.T, a *authorityWorld, ref, amount, transactionID string, date time.Time, last4 string) billing.Dispute {
	t.Helper()
	status, body := nmiSignedDelivery(t, a, map[string]any{
		"event_id": ref, "event_type": "chargeback.batch.complete", "event_body": map[string]any{
			"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
			"chargebacks": []map[string]string{{
				"id": ref, "transaction_id": transactionID, "date": date.UTC().Format(time.DateOnly), "cc_number": "************" + last4,
				"amount": amount, "reason_code": "10.4", "reason": "Fraud",
			}},
		},
	}, ref)
	require.Equal(t, http.StatusOK, status, body)
	cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
	require.NoError(t, err)
	for _, dispute := range cases.Items {
		if dispute.ProviderRef == ref {
			return dispute
		}
	}
	t.Fatalf("chargeback %s was not recorded", ref)
	return billing.Dispute{}
}
