package ccbill

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DataLinkInterval is how often DataLink answers one live account: CCBill
// allows a request once every 60 minutes; test mode is exempt.
const DataLinkInterval = time.Hour

const (
	// smsMaxInFlight caps concurrent subscriptionManagement.cgi requests per
	// CCBill account in this process so queued probes/reads cannot burst.
	smsMaxInFlight = 2
	// smsMinSpacing spaces consecutive subscriptionManagement.cgi sends per
	// CCBill account so bulk reads remain polite.
	smsMinSpacing = 200 * time.Millisecond
)

// Slots keeps each CCBill account's next DataLink request slot, shared by
// every process that reads the account (abusestate.Store).
type Slots interface {
	// Claim takes key's slot when it is open at now and keeps it until
	// next; otherwise it answers when the slot opens.
	Claim(ctx context.Context, key string, now, next time.Time) (time.Time, bool)
	// Opens answers when key's slot opens; ok=false when it is open at now.
	Opens(ctx context.Context, key string, now time.Time) (time.Time, bool)
	// Reopen opens key's slot at once.
	Reopen(ctx context.Context, key string)
}

// Pacing is where a live DataLink client takes its slots and its clock. A
// zero Pacing keeps the slots in this process and reads the wall clock.
type Pacing struct {
	Slots Slots
	Now   func() time.Time
}

// ErrDataLinkPaced is a live account's DataLink request that waits for the
// account's next slot: not a failure, and nothing was read.
var ErrDataLinkPaced = errors.New("ccbill datalink answers a live account once an hour")

// PacedError is a DataLink request not made yet, or refused by CCBill for
// coming within the hour: Until is when the account's next slot opens, Wait
// how long that was from the refusal.
type PacedError struct {
	Until  time.Time
	Wait   time.Duration
	Reason string
}

func (e *PacedError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("%v: %s (next request at %s)", ErrDataLinkPaced, e.Reason, e.Until.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("%v: next request at %s", ErrDataLinkPaced, e.Until.UTC().Format(time.RFC3339))
}

func (e *PacedError) Unwrap() error { return ErrDataLinkPaced }

// BackoffUntil reports when the account's next DataLink slot opens.
func (e *PacedError) BackoffUntil() time.Time { return e.Until }

// PacedWait reports how long this pacing hold waits before the next request.
func (e *PacedError) PacedWait() time.Duration { return max(e.Wait, time.Second) }

// PacedFor reports how long err waits for a DataLink slot.
func PacedFor(err error) (time.Duration, bool) {
	var paced *PacedError
	if !errors.As(err, &paced) {
		return 0, false
	}
	return max(paced.Wait, time.Second), true
}

// Paced reports whether the client's requests take the account's hourly
// slot: a live account's. Test mode is not paced.
func (c *DataLinkClient) Paced() bool { return !c.DevMode }

// claimSlot takes the account's slot for the request about to be sent, or
// answers when it opens.
func (c *DataLinkClient) claimSlot(ctx context.Context) (time.Time, error) {
	now := c.now()
	next, ok := c.slots().Claim(ctx, c.slotKey(), now, now.Add(DataLinkInterval))
	if !ok {
		return next, &PacedError{Until: next, Wait: next.Sub(now)}
	}
	return next, nil
}

func (c *DataLinkClient) slotKey() string { return "ccbill:datalink:" + c.ClientAccNum }

// now is the pacing clock read to the millisecond, as slots keep it: a slot
// taken at now opens at exactly now+DataLinkInterval, and the wait it answers
// is that interval.
func (c *DataLinkClient) now() time.Time {
	now := time.Now
	if c.Pacing.Now != nil {
		now = c.Pacing.Now
	}
	return now().UTC().Truncate(time.Millisecond)
}

func (c *DataLinkClient) slots() Slots {
	if c.Pacing.Slots != nil {
		return c.Pacing.Slots
	}
	return processSlots
}

// processSlots keeps the slots of clients given none: one process's
// requests stay an hour apart; other processes share only through Slots.
var processSlots Slots = &memorySlots{next: map[string]time.Time{}}

type memorySlots struct {
	mu   sync.Mutex
	next map[string]time.Time
}

func (m *memorySlots) Claim(_ context.Context, key string, now, next time.Time) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if held := m.next[key]; held.After(now) {
		return held, false
	}
	m.next[key] = next
	return next, true
}

func (m *memorySlots) Opens(_ context.Context, key string, now time.Time) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if held := m.next[key]; held.After(now) {
		return held, true
	}
	return time.Time{}, false
}

func (m *memorySlots) Reopen(_ context.Context, key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.next, key)
}

// smsPacer bounds concurrent subscriptionManagement.cgi requests and spaces
// sends for one CCBill account in this process.
type smsPacer struct {
	sem  chan struct{}
	mu   sync.Mutex
	next time.Time
}

const maxSMSPacers = 1024

var (
	smsPacersMu sync.Mutex
	smsPacers   = map[string]*smsPacer{}
)

func (c *DataLinkClient) smsPacerKey() string {
	host := c.BaseURL
	if u, err := url.Parse(host); err == nil && u.Host != "" {
		host = u.Host
	}
	return "ccbill:sms:" + c.ClientAccNum + ":" + strings.ToLower(host)
}

func (c *DataLinkClient) smsPacer() *smsPacer {
	key := c.smsPacerKey()
	smsPacersMu.Lock()
	defer smsPacersMu.Unlock()
	if p, ok := smsPacers[key]; ok {
		return p
	}
	if len(smsPacers) >= maxSMSPacers {
		now := time.Now()
		for k, existing := range smsPacers {
			existing.mu.Lock()
			idle := len(existing.sem) == 0 && !existing.next.After(now)
			existing.mu.Unlock()
			if idle {
				delete(smsPacers, k)
			}
		}
	}
	p := &smsPacer{
		sem: make(chan struct{}, smsMaxInFlight),
	}
	smsPacers[key] = p
	return p
}

func (c *DataLinkClient) smsSpacing() time.Duration {
	if c.smsMinSpacing < 0 {
		return 0
	}
	if c.smsMinSpacing > 0 {
		return c.smsMinSpacing
	}
	return smsMinSpacing
}

// acquireSMS acquires one in-flight slot and waits for the account's next send
// instant on subscriptionManagement.cgi. Both waits respect ctx cancellation.
func (c *DataLinkClient) acquireSMS(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := c.smsPacer()
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := func() { <-p.sem }

	if spacing := c.smsSpacing(); spacing > 0 {
		now := time.Now()
		p.mu.Lock()
		sendAt := now
		if p.next.After(sendAt) {
			sendAt = p.next
		}
		p.next = sendAt.Add(spacing)
		p.mu.Unlock()

		if wait := time.Until(sendAt); wait > 0 {
			if err := sleepWithContext(ctx, wait); err != nil {
				release()
				return nil, err
			}
		}
	}
	return release, nil
}

// ActiveMembersDue leaves the next paced slot for history after a rejected roster.
func (c *DataLinkClient) ActiveMembersDue(ctx context.Context) bool {
	if !c.Paced() {
		return true
	}
	_, deferred := c.slots().Opens(ctx, c.slotKey()+":roster", c.now())
	return !deferred
}

// DeferActiveMembers gives history the next request without recording roster progress.
func (c *DataLinkClient) DeferActiveMembers(ctx context.Context) {
	if c.Paced() {
		now := c.now()
		c.slots().Claim(ctx, c.slotKey()+":roster", now, now.Add(2*DataLinkInterval))
	}
}
