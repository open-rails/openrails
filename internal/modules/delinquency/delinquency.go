// Package delinquency computes arrears delinquency (current, grace or
// delinquent per merchant, customer and currency) from the customer's
// overdue usage invoices and its policy at an instant, refuses delinquent
// customers new spend, and tells the host and the customer of each
// transition once. No state is stored: every reader computes it.
//
// Delinquency is how long a debt has gone unpaid, independent of why any
// charge failed (the decline bucket); neither is inferred from the other. It
// never revokes entitlements: the host shuts things off, because only the host
// knows what it is running.
package delinquency

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/currency"
)

// State is the delinquency level for one (merchant, customer, currency).
type State string

const (
	// StateCurrent — nothing overdue. The absence of a debt, not a judgement.
	StateCurrent State = "current"

	// StateGrace — overdue, but within the grace window or below the
	// merchant's floor. Visible, never enforced.
	StateGrace State = "grace"

	// StateDelinquent — the debt has outlived grace and is large enough to
	// matter. New spend is refused; the host is told, and decides the rest.
	StateDelinquent State = "delinquent"
)

func (s State) String() string { return string(s) }

// DefaultGraceDays is the grace window of a merchant that declared none:
// generous, since calling someone delinquent early cuts off a customer who
// was going to pay.
const DefaultGraceDays = 14

// MaxGraceDays bounds a delinquency grace window: ten years, matching the
// database check and merchant settings, far inside what time.Duration holds.
const MaxGraceDays = 3650

// DefaultAmountFloor is the smallest overdue balance that can make a customer
// delinquent in a currency whose floor the merchant did not declare: one unit
// of it, in its native units.
func DefaultAmountFloor(code string) int64 {
	units, ok := currency.Lookup(code)
	if !ok {
		units.Decimals = 6
	}
	floor := int64(1)
	for range units.Decimals {
		floor *= 10
	}
	return floor
}

// Policy is the delinquency policy a customer's debt in one currency is held to.
type Policy struct {
	// GraceDays is how long past a usage invoice's due_at the customer keeps grace.
	// Zero is a valid explicit choice: delinquent the moment it is overdue.
	GraceDays int
	// AmountFloor (native units of the debt's currency) is the smallest
	// overdue balance that can escalate to delinquent; below it the customer
	// stays in grace.
	AmountFloor int64
}

// Grace is the policy's grace window as a duration.
func (p Policy) Grace() time.Duration { return time.Duration(p.GraceDays) * 24 * time.Hour }

// Validate rejects a policy that cannot be honoured. Out-of-range values are
// config errors, not something to silently clamp.
func (p Policy) Validate() error {
	if p.GraceDays < 0 || p.GraceDays > MaxGraceDays {
		return fmt.Errorf("delinquency: delinquency_grace_days must be 0 to %d, got %d", MaxGraceDays, p.GraceDays)
	}
	if p.AmountFloor < 0 {
		return fmt.Errorf("delinquency: delinquency_floor must be >= 0, got %d", p.AmountFloor)
	}
	return nil
}

// Invoice is an open usage invoice as delinquency reads it.
type Invoice struct {
	ID    uuid.UUID
	DueAt time.Time
	// Due is what is still owed on it.
	Due int64
	// Open is status open: one with a collection in flight is processing.
	Open      bool
	CreatedAt time.Time
}

// Status is a customer's delinquency in one currency at an instant, as its
// invoices now stand.
type Status struct {
	State           State
	OverdueAmount   int64
	OverdueInvoices int
	// OverdueStartedAt is the oldest overdue due date, from which grace
	// counts; zero when current.
	OverdueStartedAt time.Time
	// Since is the onset of State: it holds just after Since. Zero when current.
	Since time.Time
	// Cause is the invoice whose falling due or grace end began State.
	Cause uuid.UUID
}

// Compute is the decision, a pure function of the open invoices, the policy
// and the instant. An invoice is overdue once at is past its due date; a debt
// is delinquent once at is past the oldest one's grace end and the overdue sum
// reaches the floor. A debt below the floor is grace however old, so a
// rounding remnant never cuts anyone off.
func Compute(p Policy, open []Invoice, at time.Time) Status {
	var overdue []Invoice
	for _, o := range open {
		if o.Due > 0 && o.DueAt.Before(at) {
			overdue = append(overdue, o)
		}
	}
	if len(overdue) == 0 {
		return Status{State: StateCurrent}
	}
	slices.SortFunc(overdue, func(a, b Invoice) int {
		return cmp.Or(a.DueAt.Compare(b.DueAt), slices.Compare(a.ID[:], b.ID[:]))
	})
	anchor := overdue[0]
	st := Status{OverdueStartedAt: anchor.DueAt, OverdueInvoices: len(overdue)}
	for _, o := range overdue {
		st.OverdueAmount += o.Due
	}
	graceEnd := anchor.DueAt.Add(p.Grace())
	if st.OverdueAmount < p.AmountFloor || !at.After(graceEnd) {
		st.State, st.Since, st.Cause = StateGrace, anchor.DueAt, anchor.ID
		return st
	}
	// The invoice whose falling due brought the debt to the floor.
	reached, sum := anchor, int64(0)
	for _, o := range overdue {
		if sum += o.Due; sum >= p.AmountFloor {
			reached = o
			break
		}
	}
	st.State, st.Since, st.Cause = StateDelinquent, graceEnd, anchor.ID
	if reached.DueAt.After(graceEnd) {
		st.Since, st.Cause = reached.DueAt, reached.ID
	}
	return st
}

// timely reports whether time, not a change, began st: every invoice
// counted at its onset existed then. One that did not was created or reopened
// already overdue, and that change was the transition.
func timely(st Status, open []Invoice) bool {
	for _, o := range open {
		if !o.DueAt.After(st.Since) && o.CreatedAt.After(st.Since) {
			return false
		}
	}
	return true
}
