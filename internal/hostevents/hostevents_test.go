package hostevents

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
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
