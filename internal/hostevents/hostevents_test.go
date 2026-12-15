package hostevents

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
)

type issuerRow struct{ issuer string }

func (r issuerRow) Scan(dest ...any) error {
	*(dest[0].(*string)) = r.issuer
	return nil
}

type fakeDBTX struct{ issuer string }

func (fakeDBTX) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (fakeDBTX) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, nil }
func (f fakeDBTX) QueryRow(context.Context, string, ...any) pgx.Row {
	return issuerRow{issuer: f.issuer}
}

func TestHostEventIDUsesEvtPrefix(t *testing.T) {
	id := ID("subscription.created:sub-1")
	require.True(t, strings.HasPrefix(id, "evt_"), id)
	require.Equal(t, id, ID("subscription.created:sub-1"))
	parsed, err := billing.ParseHostEventID(id)
	require.NoError(t, err)
	require.Equal(t, id, parsed.String())
}

func TestCheckAllStandardHostEventShapes(t *testing.T) {
	mid := uuid.New()
	sub := uuid.New()
	pos := int64(5000000)
	zero := int64(0)
	neg := int64(-100)
	usd := "USD"
	credits := "CREDITS"

	valid := []Fact{
		{MerchantID: mid, EventType: string(billing.HostEventPaymentSettled), SubjectType: "payment", SubjectID: sub, PaymentID: &sub, Amount: &pos, Currency: &usd, DedupeKey: "k1"},
		{MerchantID: mid, EventType: string(billing.HostEventPaymentRefunded), SubjectType: "payment", SubjectID: sub, PaymentID: &sub, Amount: &pos, Currency: &usd, DedupeKey: "k2"},
		{MerchantID: mid, EventType: string(billing.HostEventPaymentFailed), SubjectType: "payment_attempt", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k3"},
		{MerchantID: mid, EventType: string(billing.HostEventPaymentFailed), SubjectType: "payment_attempt", SubjectID: sub, DedupeKey: "k3b"},
		{MerchantID: mid, EventType: string(billing.HostEventSubscriptionCreated), SubjectType: "subscription", SubjectID: sub, DedupeKey: "k4"},
		{MerchantID: mid, EventType: string(billing.HostEventSubscriptionUpdated), SubjectType: "subscription", SubjectID: sub, DedupeKey: "k5"},
		{MerchantID: mid, EventType: string(billing.HostEventSubscriptionRenewed), SubjectType: "subscription", SubjectID: sub, DedupeKey: "k6"},
		{MerchantID: mid, EventType: string(billing.HostEventSubscriptionCanceled), SubjectType: "subscription", SubjectID: sub, DedupeKey: "k7"},
		{MerchantID: mid, EventType: string(billing.HostEventSubscriptionPastDue), SubjectType: "subscription", SubjectID: sub, DedupeKey: "k8"},
		{MerchantID: mid, EventType: string(billing.HostEventSubscriptionResumed), SubjectType: "subscription", SubjectID: sub, DedupeKey: "k9"},
		{MerchantID: mid, EventType: string(billing.HostEventSubscriptionEnded), SubjectType: "subscription", SubjectID: sub, DedupeKey: "k10"},
		{MerchantID: mid, EventType: string(billing.HostEventDisputeCreated), SubjectType: "dispute", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k11"},
		{MerchantID: mid, EventType: string(billing.HostEventDisputeUpdated), SubjectType: "dispute", SubjectID: sub, DedupeKey: "k12"},
		{MerchantID: mid, EventType: string(billing.HostEventDisputeClosed), SubjectType: "dispute", SubjectID: sub, Amount: &zero, Currency: &usd, DedupeKey: "k13"},
		{MerchantID: mid, EventType: string(billing.HostEventInvoiceCreated), SubjectType: "invoice", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k14"},
		{MerchantID: mid, EventType: string(billing.HostEventInvoiceFinalized), SubjectType: "invoice", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k15"},
		{MerchantID: mid, EventType: string(billing.HostEventInvoiceMarkedUncollectible), SubjectType: "invoice", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k16"},
		{MerchantID: mid, EventType: string(billing.HostEventCustomerCreated), SubjectType: "customer", SubjectID: sub, DedupeKey: "k17"},
		{MerchantID: mid, EventType: string(billing.HostEventCustomerUpdated), SubjectType: "customer", SubjectID: sub, DedupeKey: "k18"},
		{MerchantID: mid, EventType: string(billing.HostEventPaymentMethodAttached), SubjectType: "payment_method", SubjectID: sub, DedupeKey: "k19"},
		{MerchantID: mid, EventType: string(billing.HostEventPaymentMethodDetached), SubjectType: "payment_method", SubjectID: sub, DedupeKey: "k20"},
		{MerchantID: mid, EventType: string(billing.HostEventPaymentMethodUpdated), SubjectType: "payment_method", SubjectID: sub, DedupeKey: "k21"},
		{MerchantID: mid, EventType: string(billing.HostEventCreditGrantCreated), SubjectType: "credit_grant", SubjectID: sub, Amount: &pos, Currency: &credits, DedupeKey: "k22"},
		{MerchantID: mid, EventType: string(billing.HostEventCreditGrantRevoked), SubjectType: "credit_grant", SubjectID: sub, Amount: &pos, Currency: &credits, DedupeKey: "k23"},
		{MerchantID: mid, EventType: string(billing.HostEventCreditGrantExpired), SubjectType: "credit_grant", SubjectID: sub, Amount: &pos, Currency: &credits, DedupeKey: "k24"},
		{MerchantID: mid, EventType: string(billing.HostEventCheckoutSessionCreated), SubjectType: "checkout_session", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k25"},
		{MerchantID: mid, EventType: string(billing.HostEventCheckoutSessionCompleted), SubjectType: "checkout_session", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k26"},
		{MerchantID: mid, EventType: string(billing.HostEventCheckoutSessionExpired), SubjectType: "checkout_session", SubjectID: sub, Amount: &zero, Currency: &usd, DedupeKey: "k27"},
		{MerchantID: mid, EventType: string(billing.HostEventCommitCreated), SubjectType: "commit", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k28"},
		{MerchantID: mid, EventType: string(billing.HostEventCommitInstallmentInvoiced), SubjectType: "commit", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k29"},
		{MerchantID: mid, EventType: string(billing.HostEventCommitShortfallInvoiced), SubjectType: "commit", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k30"},
		{MerchantID: mid, EventType: string(billing.HostEventCommitCanceled), SubjectType: "commit", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k31"},
		{MerchantID: mid, EventType: string(billing.HostEventCommitCompleted), SubjectType: "commit", SubjectID: sub, Amount: &pos, Currency: &usd, DedupeKey: "k32"},
	}
	for _, f := range valid {
		require.NoError(t, check(f), "%s", f.EventType)
	}

	invalid := []Fact{
		{MerchantID: mid, EventType: "unknown.event", SubjectType: "customer", SubjectID: sub, DedupeKey: "bad1"},
		{MerchantID: mid, EventType: string(billing.HostEventPaymentRefunded), SubjectType: "payment", SubjectID: sub, PaymentID: &sub, Amount: &zero, Currency: &usd, DedupeKey: "bad2"},
		{MerchantID: mid, EventType: string(billing.HostEventPaymentFailed), SubjectType: "payment_attempt", SubjectID: sub, Amount: &pos, DedupeKey: "bad3"},
		{MerchantID: mid, EventType: string(billing.HostEventDisputeCreated), SubjectType: "dispute", SubjectID: sub, Amount: &neg, Currency: &usd, DedupeKey: "bad4"},
		{MerchantID: mid, EventType: string(billing.HostEventDisputeCreated), SubjectType: "dispute", SubjectID: sub, Currency: &usd, DedupeKey: "bad5"},
		{MerchantID: mid, EventType: string(billing.HostEventCreditGrantCreated), SubjectType: "credit_grant", SubjectID: sub, Amount: &zero, Currency: &usd, DedupeKey: "bad6"},
		{MerchantID: mid, EventType: string(billing.HostEventSubscriptionCreated), SubjectType: "customer", SubjectID: sub, DedupeKey: "bad7"},
	}
	for _, f := range invalid {
		require.Error(t, check(f), "%s", f.DedupeKey)
	}
}

func TestEventDropsDuplicateAccountIDAndPrefixesSubjects(t *testing.T) {
	mid := uuid.New()
	cid := uuid.New()
	subID := uuid.New()
	q := gen.New(fakeDBTX{issuer: "https://accounts.example"})

	raw, err := json.Marshal(billing.SubscriptionHostEvent{
		SubscriptionID: billing.SubscriptionID(subID),
		CustomerID:     billing.CustomerID(cid),
		ProductID:      billing.ProductID(uuid.New()),
		Status:         "active",
	})
	require.NoError(t, err)

	ev, err := event(context.Background(), q, Fact{
		MerchantID:  mid,
		EventType:   string(billing.HostEventSubscriptionCreated),
		SubjectType: "subscription",
		SubjectID:   subID,
		OccurredAt:  time.Now().UTC(),
		Data:        raw,
		DedupeKey:   "subscription.created:" + subID.String(),
	})
	require.NoError(t, err)
	require.Equal(t, "host", ev.Source)
	require.True(t, strings.HasPrefix(ev.ID, "evt_"), ev.ID)
	require.Equal(t, "sub_"+subID.String(), ev.SubjectID)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(ev.Data, &decoded))
	require.Equal(t, cid.String(), decoded["customer_id"])
	require.Equal(t, "https://accounts.example", decoded["account_issuer"])
	require.NotContains(t, decoded, "account_id", "duplicate account_id must not be emitted")
	require.Equal(t, "sub_"+subID.String(), decoded["subscription_id"])
}

func TestStoredPayloadsDecodeIntoTheirPublicTypes(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 30, 0, 0, time.UTC)
	later := now.Add(time.Hour)
	usd := catalog.Currency("USD")
	amount := int64(1_250_000)
	invNum := int64(42)
	country := "US"
	attrSource := "newsletter"

	custID := billing.CustomerID(uuid.New())
	invID := billing.InvoiceID(uuid.New())
	payID := billing.PaymentID(uuid.New())
	refundedPayID := billing.PaymentID(uuid.New())
	attID := billing.PaymentAttemptID(uuid.New())
	subID := billing.SubscriptionID(uuid.New())
	csID := billing.CheckoutSessionID(uuid.New())
	prodID := billing.ProductID(uuid.New())
	dispID := billing.DisputeID(uuid.New())
	cgID := billing.CreditGrantID(uuid.New())
	cnID := billing.CreditNoteID(uuid.New())
	opID := billing.ProviderOperationID(uuid.New())
	cmtID := billing.CommitID(uuid.New())
	cmiID := billing.CommitInstallmentID(uuid.New())
	cancelReason := "customer requested"
	invAmt := int64(500_000)
	qualSpend := int64(300_000)
	shortfallAmt := int64(200_000)

	cases := []struct {
		name string
		twin any
		out  any
	}{
		{
			name: "Balance",
			twin: Balance{
				CustomerID:         custID,
				Currency:           usd,
				AvailableAmount:    amount,
				OwedAmount:         500_000,
				AccrualRatePerHour: 100_000,
				LowBalanceAmount:   250_000,
				AsOf:               now,
				DepletesAt:         &later,
			},
			out: new(billing.BalanceHostEvent),
		},
		{
			name: "Receivable",
			twin: Receivable{
				CustomerID:  custID,
				Currency:    usd,
				AmountDue:   amount,
				AlertAmount: 1_000_000,
				AsOf:        now,
			},
			out: new(billing.ReceivableHostEvent),
		},
		{
			name: "Invoice",
			twin: Invoice{
				InvoiceID:        invID,
				CustomerID:       custID,
				Status:           billing.InvoicePaid,
				PaymentStatus:    billing.PaymentIntentSucceeded,
				Amount:           amount,
				Currency:         usd,
				Number:           &invNum,
				PaymentID:        &payID,
				Reason:           billing.DeclineInsufficientFunds,
				SettlementSource: "provider_webhook",
			},
			out: new(billing.InvoiceHostEvent),
		},
		{
			name: "CheckoutSession",
			twin: CheckoutSession{
				CheckoutSessionID: csID,
				CustomerID:        custID,
				InvoiceID:         &invID,
				Amount:            amount,
				Currency:          usd,
				OpenedAt:          &now,
				SubmittedAt:       &later,
				ProductIDs:        []billing.ProductID{prodID},
				Country:           &country,
				Attribution:       &billing.Attribution{Source: &attrSource},
				Livemode:          true,
			},
			out: new(billing.CheckoutSessionHostEvent),
		},
		{
			name: "PaymentSettled",
			twin: PaymentSettled{
				PaymentID:         payID,
				CustomerID:        custID,
				InvoiceID:         &invID,
				SubscriptionID:    &subID,
				CheckoutSessionID: &csID,
				Amount:            amount,
				Currency:          usd,
			},
			out: new(billing.PaymentSettledEvent),
		},
		{
			name: "PaymentRefunded",
			twin: PaymentRefunded{
				PaymentID:         payID,
				RefundedPaymentID: &refundedPayID,
				CustomerID:        custID,
				InvoiceID:         &invID,
				SubscriptionID:    &subID,
				CheckoutSessionID: &csID,
				Amount:            amount,
				Currency:          usd,
				Reason:            billing.RefundRequestedByCustomer,
			},
			out: new(billing.PaymentRefundedEvent),
		},
		{
			name: "PaymentFailed",
			twin: PaymentFailed{
				PaymentAttemptID:  attID,
				CustomerID:        custID,
				InvoiceID:         &invID,
				SubscriptionID:    &subID,
				CheckoutSessionID: &csID,
				Amount:            &amount,
				Currency:          usd,
				DeclineCause:      billing.DeclineCauseIssuer,
				Reason:            billing.DeclineInsufficientFunds,
			},
			out: new(billing.PaymentFailedEvent),
		},
		{
			name: "Dispute",
			twin: Dispute{
				DisputeID:  dispID,
				CustomerID: &custID,
				PaymentID:  &payID,
				Kind:       billing.DisputeChargeback,
				Status:     billing.DisputeOpen,
				Reason:     billing.DisputeFraud,
				Network:    billing.NetworkVisa,
				Amount:     &amount,
				Currency:   usd,
				ClosedAt:   &later,
			},
			out: new(billing.DisputeHostEvent),
		},
		{
			name: "CreditGrant",
			twin: CreditGrant{
				CreditGrantID: cgID,
				CustomerID:    custID,
				Currency:      usd,
				Amount:        amount,
				FundingSource: billing.CreditFundingGrant,
				ProductID:     &prodID,
				PaymentID:     &payID,
				EffectiveAt:   &now,
				ExpiresAt:     &later,
			},
			out: new(billing.CreditGrantHostEvent),
		},
		{
			name: "CreditNote",
			twin: CreditNote{
				CreditNoteID:           cnID,
				Number:                 "CN-0001",
				InvoiceID:              invID,
				InvoiceNumber:          invNum,
				CustomerID:             custID,
				Currency:               usd,
				Subtotal:               1_000_000,
				TaxAmount:              250_000,
				Total:                  amount,
				RefundAmount:           500_000,
				CreditAmount:           400_000,
				AppliedToInvoiceAmount: 200_000,
				OutOfBandAmount:        150_000,
				RefundPaymentID:        &payID,
				RefundActionID:         &opID,
				CreditGrantID:          &cgID,
				Reason:                 billing.CreditNoteReasonGoodwill,
				IssuedAt:               now,
			},
			out: new(billing.CreditNoteHostEvent),
		},
		{
			name: "Commit",
			twin: Commit{
				CommitID:        cmtID,
				CustomerID:      custID,
				Kind:            billing.CommitKindPostpaid,
				Status:          billing.CommitStatusActive,
				Currency:        usd,
				TotalAmount:     amount,
				InstallmentID:   &cmiID,
				InvoiceID:       &invID,
				CreditGrantID:   &cgID,
				InvoiceAmount:   &invAmt,
				QualifiedSpend:  &qualSpend,
				ShortfallAmount: &shortfallAmt,
				CancelReason:    &cancelReason,
			},
			out: new(billing.CommitHostEvent),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.twin)
			require.NoError(t, err)

			wire, err := eventlog.WireData(currency.Registry{}, raw)
			require.NoError(t, err)

			dec := json.NewDecoder(bytes.NewReader(wire))
			dec.DisallowUnknownFields()
			require.NoError(t, dec.Decode(tc.out))

			v := reflect.ValueOf(tc.out).Elem()
			typ := v.Type()
			for i := range v.NumField() {
				f := typ.Field(i)
				if !f.IsExported() {
					continue
				}
				require.False(t, v.Field(i).IsZero(), "%s.%s", typ.Name(), f.Name)
			}
		})
	}
}
