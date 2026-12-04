package ledger

import (
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/incidents"
)

// A store total past int64 refuses its account's posting, naming it, and
// raises one usage.total_overflow incident per period: the same lines on
// every pass make the same incident identities, which Raise keeps one row
// of (incidents_identity_key: merchant, type, PSP, subject).
func TestAnOverflowedTotalRefusesItsAccountAndNamesOneIncidentPerPeriod(t *testing.T) {
	merchantID, customer := uuid.New(), uuid.New()
	nov, dec := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	price := uuid.New()
	read := func() *customerUsage {
		u := &customerUsage{total: periodTotals{}, posted: periodTotals{}}
		for _, r := range []eventstore.PeriodUsage{
			{CustomerID: billing.CustomerID(customer), PeriodStartsAt: nov, Meter: "bytes", PriceID: price, Quantity: math.MaxInt64, Overflow: true},
			{CustomerID: billing.CustomerID(customer), PeriodStartsAt: nov, Meter: "tokens", PriceID: price, Quantity: 5},
			{CustomerID: billing.CustomerID(customer), PeriodStartsAt: dec, Meter: "bytes", PriceID: price, Quantity: math.MaxInt64, Overflow: true},
		} {
			u.addStored(r)
		}
		return u
	}
	a := &usageAccount{merchant: merchantID, customer: customer, currency: "USD"}
	require.NoError(t, overflowed(a, &customerUsage{total: periodTotals{}}), "no overflow, no refusal")

	err := overflowed(a, read())
	var over *UsageTotalOverflow
	require.True(t, errors.As(err, &over))
	require.Equal(t, customer, over.Customer)
	require.ErrorIs(t, fmt.Errorf("wrapped by a caller: %w", err), db.ErrUsageTotalOverflow, "code holding only a db.UsageLedger recognises it")
	require.ErrorContains(t, err, "usage.total_overflow")
	require.ErrorContains(t, err, "bytes")

	identities := func() [][3]string {
		found, err := overflowed(a, read()).(*UsageTotalOverflow).incidents()
		require.NoError(t, err)
		var out [][3]string
		for _, in := range found {
			require.Equal(t, merchantID, in.Merchant)
			out = append(out, [3]string{in.Type, in.Subject, incidents.DefaultKey(in)})
		}
		return out
	}
	subject := billing.CustomerID(customer).String() + ":USD:"
	first := identities()
	require.Equal(t, [][3]string{
		{incidents.UsageTotalOverflow, subject + "2026-11-01T00:00:00Z", subject + "2026-11-01T00:00:00Z"},
		{incidents.UsageTotalOverflow, subject + "2026-12-01T00:00:00Z", subject + "2026-12-01T00:00:00Z"},
	}, first, "one incident per period, the tokens line not overflowed")
	require.Equal(t, first, identities(), "a later pass names the same incidents")

	typ, ok := incidents.Lookup(incidents.UsageTotalOverflow)
	require.True(t, ok)
	require.Equal(t, incidents.High, typ.Severity)
	require.Equal(t, incidents.ByPerson, typ.Resolver)
}
