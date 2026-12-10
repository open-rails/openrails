//go:build integration

package critical_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

// readOf is how far the PSP keyed key is read at its provider.
func readOf(t *testing.T, c *claimWorld, key string) billing.ProviderRead {
	t.Helper()
	reads, err := invoke[*billing.ListPage[billing.ProviderRead]](t.Context(), c.a.alphaRemote, "ListProviderReads")
	require.NoError(t, err)
	for _, read := range reads.Items {
		if read.PSP.Key == key {
			return read
		}
	}
	t.Fatalf("no provider read of %s", key)
	return billing.ProviderRead{}
}

// recurringReportByID is NMI's recurring report of named schedules, a
// decision read's first request.
func recurringReportByID(r *http.Request) bool {
	return !strings.Contains(r.URL.Path, "/subscriptions/") && scheduleReadByID(r)
}

func TestProviderImports(t *testing.T) {
	t.Run("OR-J61-S10/provider-imports-count-each-psps-catch-up-and-read-now-reads-what-a-person-names", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-3 * claimDay)
		one := c.schedule(t, start, c.now.Add(4*claimDay))
		two := c.schedule(t, start, c.now.Add(4*claimDay))
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: one.customer}, {Customer: two.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(one, "one", nil), c.subscription(two, "two", nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		nmi := readOf(t, c, "nmi")
		require.True(t, nmi.Readable)
		same(t, billing.ProviderCatchUp{Read: 0, Total: 2, Queued: 2, NextAt: nmi.CatchUp.NextAt}, nmi.CatchUp, "0 of 2 read, both queued")
		require.NotNil(t, nmi.CatchUp.NextAt)
		require.Nil(t, nmi.DailyRead.Through, "the daily read has not begun")

		// The catch-up after the import's reads reads both rows by NMI's
		// recurring report; it is held there so a Read now lands meanwhile.
		catchUp := c.p.core.Hold(recurringReportByID, nmimock.HoldRequest)
		t.Cleanup(catchUp.Release)
		c.readAll(t, one, two)
		nmi = readOf(t, c, "nmi")
		require.Equal(t, int64(2), nmi.CatchUp.Read)
		require.Equal(t, int64(2), nmi.CatchUp.Total)
		// Neither schedule has a charge that dates its period: each stays
		// queued for its verification alone, which the catch-up counts.
		require.EqualValues(t, 2, nmi.CatchUp.Queued)
		require.Equal(t, 2, c.count(t, "psp_reads", "reasons = '{unverified}'"))
		require.Nil(t, nmi.CatchUp.FinishesAt, "nothing is left to read")
		eventually(t, func() bool { return readOf(t, c, "nmi").DailyRead.Through != nil }, 2*time.Minute, 100*time.Millisecond,
			"the history read marks where the daily read begins")

		select {
		case <-catchUp.Arrived():
		case <-time.After(time.Minute):
			t.Fatal("the catch-up reads the imported rows")
		}

		// Read now while the catch-up reads: its decision read answers no
		// person's read, so the named customer's subscription is read again
		// after it, the other's is not.
		first, second := *c.stored(t, one).Read, *c.stored(t, two).Read
		c.a.clock.Advance(time.Minute)
		queued, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alphaRemote, "CreateProviderRead", billing.CreateProviderReadParams{PSP: nmi.PSP.ID, Customers: []billing.CustomerID{one.customer}})
		require.NoError(t, err)
		require.Equal(t, 1, queued.Subscriptions)
		catchUp.Release()
		eventually(t, func() bool {
			read := c.stored(t, one).Read
			return read != nil && read.After(first)
		}, 2*time.Minute, 100*time.Millisecond, "the named customer's subscription is read again")
		sameInstant(t, second, *c.stored(t, two).Read)

		// A window of transactions is read again; nothing named, or a window
		// too long, is refused.
		now := c.a.clock.Now()
		window, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alphaRemote, "CreateProviderRead", billing.CreateProviderReadParams{PSP: nmi.PSP.ID, From: new(now.Add(-2 * claimDay)), To: new(now)})
		require.NoError(t, err)
		require.Zero(t, window.Subscriptions)
		require.NotNil(t, window.From)
		_, err = invoke[*billing.ProviderReadRequest](t.Context(), c.a.alphaRemote, "CreateProviderRead", billing.CreateProviderReadParams{PSP: nmi.PSP.ID})
		requireCode(t, err, billing.CodeInvalidParam)
		_, err = invoke[*billing.ProviderReadRequest](t.Context(), c.a.alphaRemote, "CreateProviderRead", billing.CreateProviderReadParams{PSP: nmi.PSP.ID, From: new(now.Add(-100 * claimDay)), To: new(now)})
		requireCode(t, err, billing.CodeInvalidParam)
	})
}
