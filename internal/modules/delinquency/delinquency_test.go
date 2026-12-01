package delinquency

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// The default floor is one unit of the debt's currency, whatever its scale.
func TestDefaultAmountFloorIsOneUnit(t *testing.T) {
	for code, want := range map[string]int64{"USD": 1_000_000, "JPY": 10_000, "SOL": 1_000_000_000} {
		if got := DefaultAmountFloor(code); got != want {
			t.Errorf("DefaultAmountFloor(%s) = %d, want %d", code, got, want)
		}
	}
}

// Compute's state and onset: grace from the oldest due date, delinquent from
// its grace end or the due date that reached the floor, whichever is later.
func TestComputeOnsets(t *testing.T) {
	day := 24 * time.Hour
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	a, b := uuid.MustParse("00000000-0000-7000-8000-00000000000a"), uuid.MustParse("00000000-0000-7000-8000-00000000000b")
	open := []Invoice{{ID: b, DueAt: t0.Add(3 * day), Due: 30}, {ID: a, DueAt: t0, Due: 10}}
	for _, tc := range []struct {
		name   string
		policy Policy
		at     time.Time
		state  State
		since  time.Time
		cause  uuid.UUID
	}{
		{"not yet due", Policy{GraceDays: 0, AmountFloor: 0}, t0, StateCurrent, time.Time{}, uuid.Nil},
		{"due, in grace", Policy{GraceDays: 2, AmountFloor: 0}, t0.Add(day), StateGrace, t0, a},
		{"at the grace end, still grace", Policy{GraceDays: 2, AmountFloor: 0}, t0.Add(2 * day), StateGrace, t0, a},
		{"past the grace end", Policy{GraceDays: 2, AmountFloor: 0}, t0.Add(2*day + time.Second), StateDelinquent, t0.Add(2 * day), a},
		{"below the floor past grace", Policy{GraceDays: 0, AmountFloor: 20}, t0.Add(2 * day), StateGrace, t0, a},
		{"the second due date reaches the floor", Policy{GraceDays: 0, AmountFloor: 20}, t0.Add(4 * day), StateDelinquent, t0.Add(3 * day), b},
		{"grace ends after the floor is reached", Policy{GraceDays: 5, AmountFloor: 20}, t0.Add(6 * day), StateDelinquent, t0.Add(5 * day), a},
	} {
		st := Compute(tc.policy, open, tc.at)
		if st.State != tc.state || !st.Since.Equal(tc.since) || st.Cause != tc.cause {
			t.Errorf("%s: got %s since %s by %s, want %s since %s by %s", tc.name, st.State, st.Since, st.Cause, tc.state, tc.since, tc.cause)
		}
	}
}

// unreadable is a merchant configuration that cannot be read.
type unreadable struct{}

func (unreadable) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "", billing.MerchantSettings{}, errors.New("vault sealed")
}
func (unreadable) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, errors.New("vault sealed")
}
func (unreadable) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.MerchantCurrency, error) {
	return nil, errors.New("vault sealed")
}

// A policy that cannot be read never fails a usage invoice's change: the
// payment or void commits, its announcement is skipped, and no database
// work is attempted for it.
func TestInvoiceChangeCommitsWithAnUnreadablePolicy(t *testing.T) {
	mid := uuid.Must(uuid.NewV7())
	d := &db.DB{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	d.SetMerchantConfig(unreadable{})
	ctx := merchant.WithID(t.Context(), billing.MerchantID(mid))
	paid := int64(0)
	before := gen.BillingInvoice{MerchantID: mid, ID: uuid.Must(uuid.NewV7()), CustomerID: uuid.Must(uuid.NewV7()), Currency: "USD", Origin: "usage", Status: "open", Total: 10, AmountPaid: &paid}
	after := before
	after.Status = "void"
	if err := changed(ctx, d, before, after, time.Now()); err != nil {
		t.Fatalf("an unreadable policy failed the invoice change: %v", err)
	}
}
