package ccbill_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/modules/collection"
	railccbill "github.com/open-rails/openrails/internal/rails/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
)

func newCCBillProber(t *testing.T, body string) *railccbill.SubscriptionProber {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	client := ccbillint.NewDataLinkClient(slog.New(slog.DiscardHandler), &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0001"},
		DatalinkUsername: "probe-" + t.Name(),
		DatalinkPassword: "p",
	})
	client.BaseURL = server.URL
	return &railccbill.SubscriptionProber{Client: client}
}

func TestSubscriptionProberNotFoundVsWrongAccount(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	lapsed := now.Add(-72 * time.Hour)

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "xml results=-3", body: "<?xml version='1.0'?><results>-3</results>"},
		{name: "bare -3", body: "-3"},
	} {
		t.Run(tc.name+" yields exhaustive empty snapshot that decides terminal cancel", func(t *testing.T) {
			prober := newCCBillProber(t, tc.body)
			snap, err := prober.ProbeSubscription(t.Context(), reconcile.ProbeSubject{
				LocalID:            uuid.New(),
				RailSubscriptionID: "0223344556600000001",
				PeriodEnd:          &lapsed,
				ObservedAt:         now,
			})
			require.NoError(t, err)
			require.NotNil(t, snap)
			require.Equal(t, reconcile.ProviderCCBill, snap.Provider)
			require.True(t, snap.FetchedAt.Equal(now))
			require.True(t, snap.Coverage.SubscriptionsExhaustive)
			require.True(t, snap.Capabilities.Subscriptions)
			require.Empty(t, snap.Subscriptions)

			ev := reconcile.EvidenceBundle{Snapshot: snap, EvidenceFloor: now.Add(-24 * time.Hour)}
			for _, sub := range []reconcile.SubscriptionState{
				{
					CollectionPolicy:   models.CollectionPolicyProvider,
					Status:             string(models.StatusActive),
					Rail:               string(models.RailCCBill),
					RailSubscriptionID: "0223344556600000001",
					PeriodEnd:          &lapsed,
				},
				{
					CollectionPolicy:   models.CollectionPolicyProvider,
					Status:             string(models.StatusActive),
					Unread:             true,
					Rail:               string(models.RailCCBill),
					RailSubscriptionID: "0223344556600000001",
				},
				{
					CollectionPolicy:   models.CollectionPolicyProvider,
					Status:             string(models.StatusPastDue),
					Rail:               string(models.RailCCBill),
					RailSubscriptionID: "0223344556600000001",
					PeriodEnd:          &lapsed,
				},
			} {
				d := reconcile.Decide(sub, ev, now, 0)
				require.Equal(t, reconcile.TransitionCancel, d.Kind)
				require.True(t, d.RemoteGone)
				require.Equal(t, collection.CertaintyProviderConfirmedDead, d.Certainty)
				require.Equal(t, "absent_from_exhaustive_roster", d.Reason)
			}
		})
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "xml results=-4", body: "<?xml version='1.0'?><results>-4</results>"},
		{name: "bare -4", body: "-4"},
	} {
		t.Run(tc.name+" stays distinct wrong-account error and never cancels", func(t *testing.T) {
			prober := newCCBillProber(t, tc.body)
			snap, err := prober.ProbeSubscription(t.Context(), reconcile.ProbeSubject{
				LocalID:            uuid.New(),
				RailSubscriptionID: "0223344556600000002",
				PeriodEnd:          &lapsed,
				ObservedAt:         now,
			})
			require.Nil(t, snap)
			require.ErrorIs(t, err, ccbillint.ErrSubscriptionWrongAccount)
			require.ErrorIs(t, err, ccbillint.ErrStatusUnanswered)
			require.ErrorIs(t, err, reconcile.ErrWrongProviderAccount)
			require.True(t, reconcile.IsWrongAccount(err))
			require.NotErrorIs(t, err, ccbillint.ErrSubscriptionNotFound)
		})
	}

	t.Run("other non-record codes remain errors", func(t *testing.T) {
		for _, tc := range []struct {
			body string
			want error
		}{
			{body: "<results>-2</results>", want: ccbillint.ErrStatusUnanswered},
			{body: "<results>-7</results>", want: ccbillint.ErrDataLinkIndeterminate},
			{body: "<results>-1</results>", want: ccbillint.ErrDataLinkAuth},
		} {
			prober := newCCBillProber(t, tc.body)
			snap, err := prober.ProbeSubscription(t.Context(), reconcile.ProbeSubject{
				LocalID:            uuid.New(),
				RailSubscriptionID: "0223344556600000003",
				ObservedAt:         now,
			})
			require.Nil(t, snap)
			require.ErrorIs(t, err, tc.want)
			require.NotErrorIs(t, err, ccbillint.ErrSubscriptionNotFound)
			require.False(t, reconcile.IsWrongAccount(err))
		}
	})
}
