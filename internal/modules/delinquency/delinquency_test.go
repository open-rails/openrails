package delinquency

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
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
func (unreadable) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, errors.New("vault sealed")
}
func (unreadable) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, errors.New("vault sealed")
}
func (unreadable) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, errors.New("vault sealed")
}
func (unreadable) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return errors.New("vault sealed")
}

// A policy that cannot be read never fails a usage invoice's change: the
// payment or void commits. A change that cannot clear its customer (one not
// yet due, a partial payment leaving it overdue) announces nothing and reads
// nothing.
func TestInvoiceChangeCommitsWithAnUnreadablePolicy(t *testing.T) {
	mid := uuid.Must(uuid.NewV7())
	d := &db.DB{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	d.SetMerchantConfig(unreadable{})
	ctx := merchant.WithID(t.Context(), billing.MerchantID(mid))
	now := time.Now().UTC()
	invoice := func(due time.Time, paid int64, status string) gen.BillingInvoice {
		return gen.BillingInvoice{MerchantID: mid, ID: uuid.MustParse("00000000-0000-7000-8000-0000000000c1"), CustomerID: uuid.MustParse("00000000-0000-7000-8000-0000000000c2"),
			Currency: "USD", Origin: "usage", Status: status, Total: 10, AmountPaid: &paid, DueAt: &due}
	}
	for name, change := range map[string][2]gen.BillingInvoice{
		"void before its due date":           {invoice(now.Add(time.Hour), 0, "open"), invoice(now.Add(time.Hour), 0, "void")},
		"partial payment still overdue":      {invoice(now.Add(-time.Hour), 0, "open"), invoice(now.Add(-time.Hour), 4, "open")},
		"an invoice created already overdue": {gen.BillingInvoice{}, invoice(now.Add(-time.Hour), 0, "open")},
	} {
		if err := changed(ctx, d, change[0], change[1], now); err != nil {
			t.Errorf("%s: an unreadable policy failed the invoice change: %v", name, err)
		}
	}
}

// A change leaving no overdue invoice where there was one clears its customer
// whatever its policy.
func TestClearsWithoutPolicy(t *testing.T) {
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	overdue := Invoice{ID: uuid.MustParse("00000000-0000-7000-8000-0000000000d1"), DueAt: now.Add(-time.Hour), Due: 10}
	other := Invoice{ID: uuid.MustParse("00000000-0000-7000-8000-0000000000d2"), DueAt: now.Add(-time.Minute), Due: 5}
	notYet := Invoice{ID: uuid.MustParse("00000000-0000-7000-8000-0000000000d3"), DueAt: now.Add(time.Hour), Due: 5}
	for _, tc := range []struct {
		name          string
		before, after []Invoice
		want          bool
	}{
		{"its last overdue invoice settled", []Invoice{overdue, notYet}, []Invoice{notYet}, true},
		{"another still overdue", []Invoice{overdue, other}, []Invoice{other}, false},
		{"nothing was overdue", []Invoice{notYet}, nil, false},
	} {
		if got := clears(tc.before, tc.after, now); got != tc.want {
			t.Errorf("%s: clears = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A clearance told without the policy tells the host it is cleared, states
// no from_state or policy, and notifies no customer: grace and delinquent
// cannot be told apart.
func TestClearanceWithoutPolicy(t *testing.T) {
	cleared := transition{Key: Key{uuid.MustParse("00000000-0000-7000-8000-0000000000e1"), "USD"}, to: Status{State: StateCurrent}, unread: true}
	raw, err := cleared.data()
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["to_state"] != "current" || eventType(cleared.to.State) != EventCleared {
		t.Errorf("not told cleared: %s", raw)
	}
	for _, field := range []string{"from_state", "grace_days", "amount_floor"} {
		if _, ok := payload[field]; ok {
			t.Errorf("%s stated without the policy: %s", field, raw)
		}
	}
	if kind, ok := cleared.notice(); ok {
		t.Errorf("the customer is told %s", kind)
	}
	read := cleared
	read.unread, read.from = false, Status{State: StateDelinquent}
	if kind, ok := read.notice(); !ok || kind != models.NotificationAccountDelinquencyClosed {
		t.Errorf("a clearance from delinquent read with its policy notifies the customer, got %q", kind)
	}
}

func TestPolicyValidateBoundsGraceDays(t *testing.T) {
	for _, days := range []int{0, DefaultGraceDays, MaxGraceDays} {
		p := Policy{GraceDays: days}
		if err := p.Validate(); err != nil {
			t.Errorf("GraceDays=%d: unexpected error %v", days, err)
		}
		if days > 0 && p.Grace() <= 0 {
			t.Errorf("GraceDays=%d: Grace() wrapped to %v", days, p.Grace())
		}
	}
	for _, days := range []int{-1, MaxGraceDays + 1, 106752} {
		if err := (Policy{GraceDays: days}).Validate(); err == nil {
			t.Errorf("GraceDays=%d: expected error", days)
		}
	}
}
