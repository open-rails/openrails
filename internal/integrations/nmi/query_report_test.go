package nmi_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/integrations/nmi"
)

func TestQueryTransactionRecurringScheduleID(t *testing.T) {
	at := "20261120120000"
	cases := []struct {
		name string
		txn  nmi.QueryTransaction
		want string
	}{
		{
			name: "explicit_subscription_id_takes_precedence",
			txn: nmi.QueryTransaction{
				TransactionID:         "12829570369",
				OriginalTransactionID: "4823304363",
				SubscriptionID:        "  sched_explicit  ",
				Actions: []nmi.QueryAction{
					{ActionType: "sale", Source: "recurring", Success: "1", Date: at, Amount: "29.99"},
				},
			},
			want: "sched_explicit",
		},
		{
			name: "approved_recurring_sale_uses_original_transaction_id",
			txn: nmi.QueryTransaction{
				TransactionID:         "12829570369",
				OriginalTransactionID: "4823304363",
				Actions: []nmi.QueryAction{
					{ActionType: "sale", Source: "recurring", Success: "1", Date: at, Amount: "29.99"},
					{ActionType: "settle", Source: "internal", Success: "1", Date: at, Amount: "29.99"},
				},
			},
			want: "4823304363",
		},
		{
			name: "declined_recurring_attempt_uses_original_transaction_id",
			txn: nmi.QueryTransaction{
				TransactionID:         "12829570370",
				OriginalTransactionID: "4823304363",
				Condition:             "failed",
				Actions: []nmi.QueryAction{
					{ActionType: "sale", Source: "recurring", Success: "0", ResponseCode: "202", Date: at, Amount: "29.99"},
				},
			},
			want: "4823304363",
		},
		{
			name: "recurring_auth_case_insensitive_source",
			txn: nmi.QueryTransaction{
				TransactionID:         "12829570371",
				OriginalTransactionID: "  4823304363 ",
				Actions: []nmi.QueryAction{
					{ActionType: "auth", Source: " RECURRING ", Success: "1", Date: at, Amount: "29.99"},
				},
			},
			want: "4823304363",
		},
		{
			name: "voided_recurring_sale_retains_schedule_id",
			txn: nmi.QueryTransaction{
				TransactionID:         "12829570372",
				OriginalTransactionID: "4823304363",
				Condition:             "canceled",
				Actions: []nmi.QueryAction{
					{ActionType: "sale", Source: "recurring", Success: "1", Date: at, Amount: "29.99"},
					{ActionType: "void", Source: "api", Success: "1", Date: at, Amount: "29.99"},
				},
			},
			want: "4823304363",
		},
		{
			name: "refund_with_original_transaction_id_returns_empty",
			txn: nmi.QueryTransaction{
				TransactionID:         "12829999001",
				OriginalTransactionID: "12829570369",
				Actions: []nmi.QueryAction{
					{ActionType: "refund", Source: "api", Success: "1", Date: at, Amount: "-29.99"},
				},
			},
			want: "",
		},
		{
			name: "refund_even_with_recurring_source_returns_empty",
			txn: nmi.QueryTransaction{
				TransactionID:         "12829999002",
				OriginalTransactionID: "12829570369",
				Actions: []nmi.QueryAction{
					{ActionType: "refund", Source: "recurring", Success: "1", Date: at, Amount: "-29.99"},
				},
			},
			want: "",
		},
		{
			name: "void_only_with_original_transaction_id_returns_empty",
			txn: nmi.QueryTransaction{
				TransactionID:         "12829999003",
				OriginalTransactionID: "12829570369",
				Actions: []nmi.QueryAction{
					{ActionType: "void", Source: "api", Success: "1", Date: at, Amount: "29.99"},
				},
			},
			want: "",
		},
		{
			name: "standalone_api_sale_returns_empty",
			txn: nmi.QueryTransaction{
				TransactionID:         "12829570373",
				OriginalTransactionID: "12829000001",
				Actions: []nmi.QueryAction{
					{ActionType: "sale", Source: "api", Success: "1", Date: at, Amount: "29.99"},
				},
			},
			want: "",
		},
		{
			name: "recurring_sale_without_ids_returns_empty",
			txn: nmi.QueryTransaction{
				TransactionID: "12829570374",
				Actions: []nmi.QueryAction{
					{ActionType: "sale", Source: "recurring", Success: "1", Date: at, Amount: "29.99"},
				},
			},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.txn.RecurringScheduleID())
		})
	}
}

func TestParseTransactionReportRecurringScheduleIDAndScheduleSales(t *testing.T) {
	rawXML := `<?xml version="1.0" encoding="UTF-8"?>
<nm_response>
  <transaction>
    <transaction_id>12829570369</transaction_id>
    <original_transaction_id>4823304363</original_transaction_id>
    <subscription_id></subscription_id>
    <condition>complete</condition>
    <currency>USD</currency>
    <action>
      <amount>29.99</amount>
      <action_type>sale</action_type>
      <date>20261120120000</date>
      <success>1</success>
      <source>recurring</source>
      <response_code>100</response_code>
      <response_text>SUCCESS</response_text>
    </action>
  </transaction>
  <transaction>
    <transaction_id>12829999001</transaction_id>
    <original_transaction_id>12829570369</original_transaction_id>
    <condition>complete</condition>
    <currency>USD</currency>
    <action>
      <amount>-29.99</amount>
      <action_type>refund</action_type>
      <date>20261120130000</date>
      <success>1</success>
      <source>api</source>
      <response_code>100</response_code>
      <response_text>SUCCESS</response_text>
    </action>
  </transaction>
</nm_response>`

	report, err := nmi.ParseTransactionReport(rawXML)
	require.NoError(t, err)
	require.Len(t, report.Transactions, 2)

	require.Equal(t, "recurring", report.Transactions[0].Actions[0].Source)
	require.Equal(t, "4823304363", report.Transactions[0].RecurringScheduleID())
	require.Equal(t, "", report.Transactions[1].RecurringScheduleID())

	sales := nmi.ScheduleSales(report.Transactions, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))
	require.Len(t, sales, 1)
	require.Equal(t, "12829570369", sales[0].TransactionID)
	require.Equal(t, "4823304363", sales[0].SubscriptionID)
}
