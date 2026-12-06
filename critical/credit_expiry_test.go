//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

// The host queue's public persisted kind is an external integration boundary;
// the actual registered worker decodes the payload and performs the work.
type registeredJob struct {
	KindName string `json:"-"`
}

func (j registeredJob) Kind() string { return j.KindName }

func TestCreditExpiry(t *testing.T) {
	t.Run("OR-J22-S03/usage-before-a-lapse-spends-the-grant-before-it-expires", func(t *testing.T) {
		w := newWorld(t)
		meterForCapture(t, w)
		customer := billing.CustomerID(uuid.New())
		expiring, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "expiring", ExpiresAt: ptr(w.clock.Now().Add(time.Hour))}})
		require.NoError(t, err)
		spend(t, w.alpha, customer, "already-spent", 450)
		w.clock.Advance(time.Second)
		_, err = w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(500), Source: "critical", SourceID: "lasting"}})
		require.NoError(t, err)
		// The usage is pending; the grant did not post it.
		walletBalance(t, w.alpha, customer, 1050, 450, 1500)
		w.clock.Advance(time.Hour)
		runRegistered(t, startFleet(t, w), "openrails.billing_pass", 1)
		// The expiry posted the usage first, through the lapse: it drew the
		// expiring grant, and only the rest expired.
		grant, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", expiring[0].ID)
		require.NoError(t, err)
		require.EqualValues(t, 450, parseCredits(t, grant.SpentAmount))
		require.EqualValues(t, 550, parseCredits(t, grant.ExpiredAmount))
		require.Zero(t, parseCredits(t, grant.RemainingAmount))
		walletBalance(t, w.alpha, customer, 500, 0, 500)
		// Usage after the lapse is pending against what is left.
		spend(t, w.alpha, customer, "after-the-lapse", 100)
		walletBalance(t, w.alpha, customer, 400, 100, 500)
		ledger, err := invoke[*billing.ListPage[billing.CreditTransaction]](t.Context(), w.alpha, "ListCreditTransactions", customer, billing.CreditTransactionListParams{Currency: walletUnit})
		require.NoError(t, err)
		expiredEntries := 0
		for _, entry := range ledger.Items {
			if entry.Type == billing.CreditTransactionExpire {
				expiredEntries++
				require.EqualValues(t, -550, parseCredits(t, entry.Amount))
			}
		}
		require.Equal(t, 1, expiredEntries)
	})
	t.Run("OR-J22-S50/a-lapsed-grant-counts-until-expiry-posts", func(t *testing.T) {
		w := newWorld(t)
		meterForCapture(t, w)
		customer := billing.CustomerID(uuid.New())
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(500), Source: "critical", SourceID: "lasting"}})
		require.NoError(t, err)
		endsAt := w.clock.Now().Add(time.Hour)
		_, err = w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "lapsing", ExpiresAt: &endsAt}})
		require.NoError(t, err)
		// The lapsed grant is in the balance, and a view offers it, until
		// its expiry posts.
		w.clock.Advance(time.Hour + time.Second)
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Views: []billing.ViewParams{walletView(customer)}})
		require.EqualValues(t, 1500, parseCredits(t, lineOf(t, viewOf(t, out, customer), catalog.BalanceAllowance).Remaining))
		walletBalance(t, w.alpha, customer, 1500, 0, 1500)
		runRegistered(t, startFleet(t, w), "openrails.billing_pass", 1)
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Views: []billing.ViewParams{walletView(customer)}})
		require.EqualValues(t, 500, parseCredits(t, lineOf(t, viewOf(t, out, customer), catalog.BalanceAllowance).Remaining))
		walletBalance(t, w.alpha, customer, 500, 0, 500)
	})
	t.Run("OR-J22-S06/the-expiry-pass-posts-a-lapsed-arrears-wallet-grant", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		// Credit expiry applies to an arrears customer too.
		_, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{Reason: "credit line", CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: decUSD(5000)}}})
		require.NoError(t, err)
		_, err = w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(500), Source: "critical", SourceID: "lasting"}})
		require.NoError(t, err)
		endsAt := w.clock.Now().Add(time.Hour)
		lapsing, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "lapsing", ExpiresAt: &endsAt}})
		require.NoError(t, err)
		walletBalance(t, w.alpha, customer, 1500, 0, 1500)
		fleet := quietFleet(t, w)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		w.clock.advanceTo(endsAt.Add(-time.Second))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		walletBalance(t, w.alpha, customer, 1500, 0, 1500)
		// At the lapse the grant is still in the balance until expiry posts.
		w.clock.Advance(time.Second)
		walletBalance(t, w.alpha, customer, 1500, 0, 1500)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		grant, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", lapsing[0].ID)
		require.NoError(t, err)
		require.EqualValues(t, 1000, parseCredits(t, grant.ExpiredAmount))
		require.Zero(t, parseCredits(t, grant.RemainingAmount))
		walletBalance(t, w.alpha, customer, 500, 0, 500)
	})
}
