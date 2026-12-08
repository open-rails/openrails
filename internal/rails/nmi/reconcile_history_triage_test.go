package nmi

import (
	"testing"

	"github.com/stretchr/testify/require"

	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
)

func TestHasMoneyMovement(t *testing.T) {
	at := "20261101120000"
	cases := []struct {
		name string
		raw  nmiint.QueryTransaction
		want bool
	}{
		{
			name: "approved_sale_settled",
			raw: nmiint.QueryTransaction{
				TransactionID: "tx_sale_ok",
				Condition:     "complete",
				Currency:      "USD",
				Actions: []nmiint.QueryAction{
					{Amount: "23.00", ActionType: "sale", Date: at, Success: "1"},
					{Amount: "23.00", ActionType: "settle", Date: at, Success: "1"},
				},
			},
			want: true,
		},
		{
			name: "voided_sale",
			raw: nmiint.QueryTransaction{
				TransactionID: "tx_sale_void",
				Condition:     "canceled",
				Currency:      "USD",
				Actions: []nmiint.QueryAction{
					{Amount: "23.00", ActionType: "sale", Date: at, Success: "1"},
					{Amount: "23.00", ActionType: "void", Date: at, Success: "1"},
				},
			},
			want: true,
		},
		{
			name: "approved_refund",
			raw: nmiint.QueryTransaction{
				TransactionID: "tx_refund_ok",
				Condition:     "complete",
				Currency:      "USD",
				Actions: []nmiint.QueryAction{
					{Amount: "-23.00", ActionType: "refund", Date: at, Success: "1"},
					{Amount: "-23.00", ActionType: "settle", Date: at, Success: "1"},
				},
			},
			want: true,
		},
		{
			name: "approved_credit",
			raw: nmiint.QueryTransaction{
				TransactionID: "tx_credit_ok",
				Condition:     "complete",
				Currency:      "USD",
				Actions: []nmiint.QueryAction{
					{Amount: "-10.00", ActionType: "credit", Date: at, Success: "1"},
				},
			},
			want: true,
		},
		{
			name: "declined_sale",
			raw: nmiint.QueryTransaction{
				TransactionID: "tx_sale_declined",
				Condition:     "failed",
				Currency:      "USD",
				Actions: []nmiint.QueryAction{
					{Amount: "23.00", ActionType: "sale", Date: at, Success: "0"},
				},
			},
			want: false,
		},
		{
			name: "failed_refund",
			raw: nmiint.QueryTransaction{
				TransactionID: "tx_refund_failed",
				Condition:     "failed",
				Currency:      "USD",
				Actions: []nmiint.QueryAction{
					{Amount: "-23.00", ActionType: "refund", Date: at, Success: "0"},
				},
			},
			want: false,
		},
		{
			name: "auth_only_succeeded",
			raw: nmiint.QueryTransaction{
				TransactionID: "tx_auth_ok",
				Condition:     "pendingsettlement",
				Currency:      "USD",
				Actions: []nmiint.QueryAction{
					{Amount: "0.00", ActionType: "auth", Date: at, Success: "1"},
				},
			},
			want: false,
		},
		{
			name: "auth_only_declined",
			raw: nmiint.QueryTransaction{
				TransactionID: "tx_auth_failed",
				Condition:     "failed",
				Currency:      "USD",
				Actions: []nmiint.QueryAction{
					{Amount: "0.00", ActionType: "auth", Date: at, Success: "0"},
				},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, qualifyNMITransaction(tc.raw))
			txns := normalizeNMITransaction(tc.raw)
			require.NotEmpty(t, txns)
			require.Equal(t, tc.want, hasMoneyMovement(txns))
		})
	}
}
