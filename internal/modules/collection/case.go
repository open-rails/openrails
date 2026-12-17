package collection

import (
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
)

// Case is the dunning case of a bill OpenRails collects on a schedule: a
// usage invoice, a merchant invoice charged automatically, or the renewal
// invoice of a subscription's due that the engine charges or that OpenRails
// duns over an NMI schedule. It is the
// invoice's dunning columns (invoices.dunning_*, next_collection_attempt_at).
// No case keeps a policy: every decision reads the merchant's current one,
// so an open case follows a policy edit from its next scheduled step.
type Case struct {
	InvoiceID uuid.UUID
	// Due is when the bill came due; a renewal's window runs from it.
	Due time.Time
	// PeriodStart and PeriodEnd are the bill's period: its cycle, and for a
	// renewal its end is the next renewal, past which no case runs.
	PeriodStart, PeriodEnd time.Time
	Renewal                bool
	// Method is how the bill is collected: charge_automatically (charged
	// when due, then retried) or send_invoice (the customer pays it by the
	// case's end; nothing is charged automatically).
	Method string
	// NextAttemptAt is the next scheduled charge, nil while none is.
	NextAttemptAt *time.Time
	// Declines counts declines charged against the retry budget; only
	// Decline charges one. TransientDeclines counts try-again answers the
	// quick ladder retried, which charge nothing.
	Declines, TransientDeclines int
	// DeclinedAt is the latest charged decline, which the next retry is
	// spaced from.
	DeclinedAt *time.Time
	// AdvisedAt is the earliest retry network advice allowed, when advice
	// set the next retry (or deferred it past the next renewal: Wait advice).
	AdvisedAt *time.Time
	// Wait says why no retry is scheduled; EndsAt is when the wait ends the
	// case.
	Wait   Wait
	EndsAt *time.Time
	// ResumedAt is a resumed case's window start: its first own attempt.
	ResumedAt *time.Time
	// RetryReason explains why NextAttemptAt was scheduled at its planned time.
	RetryReason billing.DunningRetryReason
	// ScheduledWindow is a human-readable local scheduling window (<= 128 bytes,
	// zero PII) for NextAttemptAt.
	ScheduledWindow string
}

// The collection methods (invoices.collection_method).
const (
	MethodChargeAutomatically = "charge_automatically"
	MethodSendInvoice         = "send_invoice"
)

// Wait is why a case schedules no retry.
type Wait string

const (
	WaitNone Wait = ""
	// WaitPaymentMethod: the declined card must be replaced by the customer.
	WaitPaymentMethod Wait = "payment_method"
	// WaitAdvice: network advice allows no retry before the next renewal.
	WaitAdvice Wait = "advice"
	// WaitHeld: a terminal outcome waiting for a fresh check.
	WaitHeld Wait = "held"
	// WaitProvider: NMI's own schedule charges next; OpenRails asks it then.
	WaitProvider Wait = "provider"
)

// DeriveDunningState derives a subscription's dunning_state from its status,
// collection_policy, and open renewal invoice case, matching the SQL function
// billing.derive_dunning_state exactly. Returns empty string when status is
// not past_due.
func DeriveDunningState(status models.SubscriptionStatus, policy models.CollectionPolicy, c Case, hasCase bool) models.DunningState {
	if status != models.StatusPastDue {
		return ""
	}
	switch {
	case hasCase && c.Wait == WaitPaymentMethod:
		return models.DunningStateAwaitingMethod
	case hasCase && c.Wait == WaitAdvice:
		return models.DunningStateIssuerDeferred
	case hasCase && c.Wait == WaitNone && c.ResumedAt != nil && !c.Attempted():
		return models.DunningStateResumedBacklog
	case !hasCase && policy == models.CollectionPolicyEngine:
		return models.DunningStateAwaitingMethod
	default:
		return models.DunningStateRetrying
	}
}

// DeriveDunningStatePtr is DeriveDunningState as an optional pointer (nil when
// status is not past_due).
func DeriveDunningStatePtr(status models.SubscriptionStatus, policy models.CollectionPolicy, c Case, hasCase bool) *models.DunningState {
	ds := DeriveDunningState(status, policy, c, hasCase)
	if ds == "" {
		return nil
	}
	return &ds
}

// CaseOf is the case a bill carries; false when OpenRails does not collect
// it on a schedule.
func CaseOf(inv gen.BillingInvoice) (Case, bool) {
	if inv.DunningDeclines == nil {
		return Case{}, false
	}
	c := Case{InvoiceID: inv.ID, Renewal: inv.Origin == "subscription", Method: inv.CollectionMethod, NextAttemptAt: inv.NextCollectionAttemptAt,
		Declines: int(*inv.DunningDeclines), DeclinedAt: inv.DunningDeclinedAt, AdvisedAt: inv.DunningAdvisedAt,
		EndsAt: inv.DunningEndsAt, ResumedAt: inv.DunningResumedAt}
	if inv.DunningTransientDeclines != nil {
		c.TransientDeclines = int(*inv.DunningTransientDeclines)
	}
	if inv.DunningWait != nil {
		c.Wait = Wait(*inv.DunningWait)
	}
	if inv.DunningRetryReason != nil {
		c.RetryReason = billing.DunningRetryReason(*inv.DunningRetryReason)
	}
	if inv.DunningScheduledWindow != nil {
		c.ScheduledWindow = *inv.DunningScheduledWindow
	}
	if inv.DueAt != nil {
		c.Due = inv.DueAt.UTC()
	} else if inv.FinalizedAt != nil {
		c.Due = inv.FinalizedAt.UTC()
	}
	if inv.PeriodStartsAt != nil && inv.PeriodEndsAt != nil {
		c.PeriodStart, c.PeriodEnd = inv.PeriodStartsAt.UTC(), inv.PeriodEndsAt.UTC()
	}
	return c, true
}

// Save is the write that stores c on its bill.
func (c Case) Save(merchantID uuid.UUID, now time.Time) gen.SaveDunningCaseParams {
	method := c.Method
	if method == "" {
		method = MethodChargeAutomatically
	}
	p := gen.SaveDunningCaseParams{MerchantID: merchantID, ID: c.InvoiceID, CollectionMethod: method, NextAttemptAt: c.NextAttemptAt,
		Declines: int32(min(c.Declines, 1<<30)), TransientDeclines: int32(min(c.TransientDeclines, 1<<30)), // #nosec G115 -- clamped
		DeclinedAt: c.DeclinedAt, AdvisedAt: c.AdvisedAt, EndsAt: c.EndsAt, ResumedAt: c.ResumedAt, Now: now}
	if c.Wait != WaitNone {
		w := string(c.Wait)
		p.Wait = &w
	}
	if c.RetryReason != "" {
		r := string(c.RetryReason)
		p.RetryReason = &r
	}
	if c.ScheduledWindow != "" {
		sw := c.ScheduledWindow
		p.ScheduledWindow = &sw
	}
	return p
}

// CycleHours is the bill's cycle: a renewal's period, a usage invoice's
// statement period floored at the shortest cycle with retries (a threshold
// invoice can cover minutes), and for a bill with no period (a merchant's
// invoice) a month's. 0 is unknown (ErrUnknownCycle).
func (c Case) CycleHours() int {
	if !c.Renewal && c.PeriodStart.IsZero() && c.PeriodEnd.IsZero() {
		return MonthlyCycleHours
	}
	if c.PeriodStart.IsZero() || c.PeriodEnd.IsZero() || !c.PeriodEnd.After(c.PeriodStart) {
		return 0
	}
	hours := CycleHoursBetween(c.PeriodStart, c.PeriodEnd)
	if c.Renewal {
		return hours
	}
	return max(hours, MinRetryCycleHours)
}

// Start is when the case's window runs from: a resumed case's first own
// attempt (ResumedAt), else its due.
func (c Case) Start() time.Time {
	if c.ResumedAt != nil && c.ResumedAt.After(c.Due) {
		return c.ResumedAt.UTC()
	}
	return c.Due
}

// Attempted reports a case that has charged at least once.
func (c Case) Attempted() bool { return c.Declines+c.TransientDeclines > 0 }

// End is when a renewal's case stops under policy: its wait's end when
// advice deferred it, else the policy's window from Start, or the slack
// past the last retry it will make when advice delayed one, never past the
// next renewal for a resumed case.
func (c Case) End(policy Policy) (time.Time, error) {
	if c.Wait == WaitAdvice && c.EndsAt != nil {
		return *c.EndsAt, nil
	}
	start := c.Start()
	end, err := policy.CaseEnd(c.CycleHours(), start, c.PeriodEnd, c.Declines, c.NextAttemptAt)
	if err != nil || !start.After(c.Due) || !end.After(c.PeriodEnd) {
		return end, err
	}
	return c.PeriodEnd, nil
}

// LimitAuthorizationRetry applies a network budget to the case's next slot.
// It reports exhaustion if the first allowed send falls outside the case.
func (c *Case) LimitAuthorizationRetry(policy Policy, until time.Time) (bool, error) {
	if c.NextAttemptAt != nil && !until.After(*c.NextAttemptAt) {
		return false, nil
	}
	end, err := c.End(policy)
	if err != nil {
		return false, err
	}
	if !until.Before(end) || (c.Renewal && !until.Before(c.PeriodEnd)) {
		c.Close()
		return true, nil
	}
	c.NextAttemptAt = &until
	c.RetryReason, c.ScheduledWindow = "", ""
	return false, nil
}

// Close clears what the case scheduled; its counts stay as evidence.
func (c *Case) Close() {
	c.NextAttemptAt, c.AdvisedAt, c.Wait, c.EndsAt, c.ResumedAt = nil, nil, WaitNone, nil, nil
	c.RetryReason, c.ScheduledWindow = "", ""
}

// Answer is one failed charge as the dunning decision reads it.
type Answer struct {
	Decline decline.Result
	// Action overrides Decline.Action when the caller reclassified it
	// (a Stripe canceled authentication is fix-card).
	Action decline.Action
	// At is when the charge was declined.
	At time.Time
	// RetryAfter is the network's earliest next attempt after At.
	RetryAfter time.Duration
	// AuthorizationRetryAt is the first slot allowed by the card network caps.
	AuthorizationRetryAt time.Time
	// Customer is the customer's own attempt: it charges no decline.
	Customer bool
	// Terminal is an answer its caller already decided ends the case.
	Terminal bool
	// ProviderRetries: NMI's own schedule charges the next cycle, so a cycle
	// with no retries waits for it instead of ending (WaitProvider until
	// ProviderGraceEnds).
	ProviderRetries   bool
	ProviderGraceEnds time.Time
	// Timezone is the resolved IANA timezone name for smart retry scheduling
	// (e.g. "America/New_York"). Empty falls back to UTC.
	Timezone string
	// JitterSeed seeds deterministic SHA-256 jitter under smart retry
	// scheduling. Zero defaults to Case.InvoiceID.
	JitterSeed uuid.UUID
}

// Outcome is what one decision did to the case.
type Outcome int

const (
	// Unchanged: a customer's own attempt that moved nothing.
	Unchanged Outcome = iota
	// Transient: a try-again answer, retried minutes on.
	Transient
	// Retry: a decline charged, the next retry scheduled.
	Retry
	// AwaitMethod: charging stops until the customer replaces the card.
	AwaitMethod
	// Deferred: advice allows no retry before the next renewal.
	Deferred
	// WaitsProvider: NMI's own next charge is the retry.
	WaitsProvider
	// Exhausted: the schedule is spent.
	Exhausted
	// NonRecoverable: the issuer withdrew the mandate.
	NonRecoverable
)

// Decision is the case after one failed charge, and what happened to it.
type Decision struct {
	Outcome Outcome
	// Action is the bucket the decline took.
	Action decline.Action
	Case   Case
	// IssuerDeferred: the schedule ended on a retry network advice set.
	IssuerDeferred bool
}

// Terminal reports a decision that ends the case.
func (d Decision) Terminal() bool { return d.Outcome == Exhausted || d.Outcome == NonRecoverable }

// Decline is the dunning decision on one failed charge of c under the
// merchant's current policy: classify it into the three buckets, then for a
// retryable decline take the quick transient ladder, charge it against the
// retry budget, and schedule the next retry from the decline, never before
// standing network advice and, for a renewal, never past the next renewal.
// A fix-card decline waits for a card until the window's end (a usage
// invoice waits without end). An unknown cycle fails closed
// (ErrUnknownCycle): nothing is scheduled or ended on a guessed cadence.
func Decline(policy Policy, c Case, a Answer) (Decision, error) {
	action := a.Action
	if action == "" {
		action = a.Decline.Action
	}
	d, err := decide(policy, c, a, action)
	d.Action = action
	if err != nil || d.Case.NextAttemptAt == nil || !a.AuthorizationRetryAt.After(*d.Case.NextAttemptAt) {
		return d, err
	}
	exhausted, err := d.Case.LimitAuthorizationRetry(policy, a.AuthorizationRetryAt)
	if err != nil {
		return Decision{}, err
	}
	if exhausted {
		d.Outcome = Exhausted
	} else if d.Outcome == Unchanged {
		d.Outcome = Retry
	}
	return d, nil
}

func decide(policy Policy, c Case, a Answer, action decline.Action) (Decision, error) {
	at := a.At.UTC()
	switch action {
	case decline.FixPaymentMethod:
		c.NextAttemptAt, c.AdvisedAt, c.Wait, c.EndsAt = nil, nil, WaitPaymentMethod, nil
		c.RetryReason, c.ScheduledWindow = "", ""
		if c.Renewal {
			window, err := policy.Window(c.CycleHours())
			if err != nil {
				return Decision{}, err
			}
			end := c.Start().Add(window)
			c.EndsAt = &end
		}
		return Decision{Outcome: AwaitMethod, Case: c}, nil
	case decline.NonRecoverable:
		c.Close()
		return Decision{Outcome: NonRecoverable, Case: c}, nil
	}
	cycle := c.CycleHours()
	most, err := policy.MaxFailures(cycle)
	if err != nil {
		return Decision{}, err
	}
	loc, zoneName := LoadTimezone(a.Timezone)
	seed := a.JitterSeed
	if seed == uuid.Nil {
		seed = c.InvoiceID
	}
	advice, deferred := c.AdvisedAt, c.Wait == WaitAdvice
	earliest := at.Add(a.RetryAfter)
	if advice != nil && advice.After(earliest) {
		earliest = *advice
	}
	// A try-again answer gets the automatic issuer-outage backoff ladder first;
	// it charges nothing against the retry budget.
	if !a.Terminal && !a.Customer && a.Decline.Transient {
		if next, ok := policy.NextTransientAttempt(c.TransientDeclines, at); ok {
			c.TransientDeclines++
			next = next.Add(jitterMinutes(seed, c.TransientDeclines, smartTransientJitterMinutes))
			switch {
			case !earliest.After(next):
				c.NextAttemptAt = &next
				c.RetryReason = billing.DunningRetryReasonIssuerOutageBackoff
				c.ScheduledWindow = formatScheduledWindow(next, loc, zoneName, "issuer_outage")
			case deferred || (c.Renewal && !earliest.Before(c.PeriodEnd)):
				end := c.PeriodEnd
				c.AdvisedAt, c.Wait, c.EndsAt = &earliest, WaitAdvice, &end
				c.NextAttemptAt = nil
				c.RetryReason, c.ScheduledWindow = "", ""
				return Decision{Outcome: Deferred, Case: c}, nil
			default:
				c.NextAttemptAt, c.AdvisedAt = &earliest, &earliest
				c.RetryReason = billing.DunningRetryReasonNetworkAdvice
				c.ScheduledWindow = formatScheduledWindow(earliest, loc, zoneName, "network_advice")
			}
			return Decision{Outcome: Transient, Case: c}, nil
		}
	}
	terminal := a.Terminal
	if !terminal && !a.Customer {
		c.Declines++
		c.DeclinedAt = &at
		terminal = c.Declines >= most && !(most == 1 && a.ProviderRetries)
	}
	if terminal {
		c.Close()
		return Decision{Outcome: Exhausted, Case: c, IssuerDeferred: advice != nil && !a.Terminal}, nil
	}
	var (
		next        time.Time
		reason      billing.DunningRetryReason
		windowLabel string
	)
	ok := true
	if a.Customer {
		// The customer's own decline spends nothing; only its advice can
		// move the scheduled retry later.
		if c.NextAttemptAt == nil || a.RetryAfter <= 0 {
			return Decision{Outcome: Unchanged, Case: c}, nil
		}
		next = *c.NextAttemptAt
	} else {
		var fixedNext time.Time
		fixedNext, ok, err = policy.NextAttemptAt(cycle, c.Declines, at)
		if err != nil {
			return Decision{}, err
		}
		if ok {
			next, reason, windowLabel = smartNextAttempt(policy, c, a, cycle, at, fixedNext, loc, seed)
		}
	}
	if a.Customer && !earliest.After(next) {
		return Decision{Outcome: Unchanged, Case: c}, nil
	}
	c.NextAttemptAt, c.AdvisedAt, c.Wait, c.EndsAt = nil, nil, WaitNone, nil
	c.RetryReason, c.ScheduledWindow = "", ""
	if ok && earliest.After(next) {
		next, c.AdvisedAt = earliest, &earliest
		if c.Renewal && !next.Before(c.PeriodEnd) {
			end := c.PeriodEnd
			c.Wait, c.EndsAt = WaitAdvice, &end
			return Decision{Outcome: Deferred, Case: c}, nil
		}
		reason = billing.DunningRetryReasonNetworkAdvice
		windowLabel = "network_advice"
	}
	if !ok {
		end := a.ProviderGraceEnds
		if end.IsZero() {
			end = c.PeriodEnd
		}
		c.Wait, c.EndsAt = WaitProvider, &end
		return Decision{Outcome: WaitsProvider, Case: c}, nil
	}
	c.NextAttemptAt = &next
	c.RetryReason = reason
	c.ScheduledWindow = formatScheduledWindow(next, loc, zoneName, windowLabel)
	return Decision{Outcome: Retry, Case: c}, nil
}
