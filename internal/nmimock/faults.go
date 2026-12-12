package nmimock

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"time"
)

// SetDecline sets the issuer's answer (see Card.Decline) for every stored
// card and card number ending in last4.
func (m *Mock) SetDecline(last4, code string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.numbers {
		if c.Last4 == last4 {
			c.Decline = code
		}
	}
	for _, v := range m.vaults {
		if v.Card.Last4 == last4 {
			v.Card.Decline = code
		}
		for i := range v.Extra {
			if v.Extra[i].Card.Last4 == last4 {
				v.Extra[i].Card.Decline = code
			}
		}
	}
}

// SetDeclineText sets the responsetext of future declines of every card
// ending in last4; "" restores "DECLINE".
func (m *Mock) SetDeclineText(last4, text string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.texts[last4] = text
}

// SetIssuerCode sets the issuer's code the Query API reports behind future
// Direct Post declines of every card ending in last4; "" restores 05 (51
// behind 202).
func (m *Mock) SetIssuerCode(last4, code string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.issuers[last4] = code
}

// ApprovePartially makes the issuer approve at most amount ("0.30") of any
// sale on a card ending in last4; "" restores full approval.
func (m *Mock) ApprovePartially(last4, amount string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.partials[last4] = amount
}

// LoseSales makes the next n Direct Post requests (other than validate)
// fail in transit before the gateway sees them.
func (m *Mock) LoseSales(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lose = n
}

// DropSaleResponses makes the gateway process the next n Direct Post
// requests (other than validate) and lose each answer in transit.
func (m *Mock) DropSaleResponses(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drop = n
}

// DeclineValidations makes the issuer decline the next n card verifications
// (code 200), whatever the card.
func (m *Mock) DeclineValidations(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.declineValid = n
}

// TruncateRoster makes the next n subscription roster pages claim more rows
// without naming a cursor, as a gateway cutting a listing short does.
func (m *Mock) TruncateRoster(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.truncateRoster = n
}

// RosterTruncations is how many truncated roster pages remain to be served.
func (m *Mock) RosterTruncations() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.truncateRoster
}

// RefuseDuplicates makes the next n sales trip the duplicate check.
func (m *Mock) RefuseDuplicates(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.duplicate = n
}

// SetDuplicateWindow changes Options.DuplicateWindow.
func (m *Mock) SetDuplicateWindow(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opts.DuplicateWindow = d
}

// UnsupportedDuplicateChecking models a processor which does not support
// NMI's duplicate checking, including the per-request dup_seconds field.
func (m *Mock) UnsupportedDuplicateChecking(unsupported bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unsupportedDuplicateCheck = unsupported
}

// QueryUnavailable makes the Query API transaction report answer 503.
func (m *Mock) QueryUnavailable(down bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queryDown = down
}

// SetTestMode flips the account's test mode, as the dashboard toggle does; a
// new mock's account is in test mode.
func (m *Mock) SetTestMode(enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.liveMode = !enabled
}

// FailScheduleUpdates makes the next n update_subscription requests fail.
func (m *Mock) FailScheduleUpdates(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failUpdates = n
}

// HideSales keeps the next n approved sales out of the Query API until
// Reveal, as its indexing lag does.
func (m *Mock) HideSales(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hide = n
}

// Reveal shows every hidden sale.
func (m *Mock) Reveal() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sales {
		s.Hidden = false
	}
}

type failure struct {
	match func(*http.Request, int) bool
	// answer is what the caller receives; the gateway does not act.
	answer func() *httptest.ResponseRecorder
	mu     sync.Mutex
	left   int
}

func (f *failure) take() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.left == 0 {
		return false
	}
	f.left--
	return true
}

// FailRequests answers the next n matching requests with status (a 5xx)
// and an empty body, without the gateway acting.
func (m *Mock) FailRequests(match func(*http.Request) bool, status, n int) {
	m.fail(func(r *http.Request, _ int) bool { return match(r) }, n, func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		rec.WriteHeader(status)
		return rec
	})
}

// RateLimitPayments answers the next n Direct Post requests with NMI's
// Payment API rate limit (response 3, code 301), without the gateway acting.
func (m *Mock) RateLimitPayments(n int) {
	m.fail(func(_ *http.Request, kind int) bool { return kind == routeDirectPost }, n, func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		_, _ = rec.WriteString("response=3&responsetext=Rate+limit+exceeded&authcode=&transactionid=&avsresponse=&cvvresponse=&orderid=&type=&response_code=301")
		return rec
	})
}

// TooManyRequests answers the next n matching requests HTTP 429, NMI's
// system-wide rate limit, without the gateway acting; a positive retryAfter
// is named in Retry-After, in whole seconds.
func (m *Mock) TooManyRequests(match func(*http.Request) bool, n int, retryAfter time.Duration) {
	m.fail(func(r *http.Request, _ int) bool { return match(r) }, n, func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		if retryAfter > 0 {
			rec.Header().Set("Retry-After", strconv.Itoa(int((retryAfter+time.Second-1)/time.Second)))
		}
		rec.WriteHeader(http.StatusTooManyRequests)
		return rec
	})
}

func (m *Mock) fail(match func(*http.Request, int) bool, n int, answer func() *httptest.ResponseRecorder) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failures = append(m.failures, &failure{match: match, answer: answer, left: n})
}

// An Interceptor decides when, and whether, the gateway acts on a request
// (serve) and what its caller receives.
type Interceptor func(r *http.Request, serve func() *http.Response) (*http.Response, error)

type intercept struct {
	match func(*http.Request) bool
	fn    Interceptor
}

// Intercept routes matching requests through fn; the latest matching
// interceptor wins. match runs without the mock's lock held.
func (m *Mock) Intercept(match func(*http.Request) bool, fn Interceptor) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.intercepts = append(m.intercepts, &intercept{match: match, fn: fn})
}

// ClearIntercepts removes every interceptor and hold; parked requests stay
// parked until released.
func (m *Mock) ClearIntercepts() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.intercepts = nil
}

// HoldMode is what a held request has done at the gateway.
type HoldMode int

const (
	// HoldRequest parks before the gateway acts; a caller that gives up
	// leaves it never having arrived (a timeout before sending).
	HoldRequest HoldMode = iota
	// HoldCommit parks before the answer; a caller that gives up still
	// leaves the gateway having acted (commit, then a lost answer).
	HoldCommit
	// HoldResponse lets the gateway act, then parks its answer.
	HoldResponse
)

// Held is a hold on matching requests.
type Held struct {
	arrived, release chan struct{}
	arriveOnce       sync.Once
	releaseOnce      sync.Once
}

// Arrived closes when the first matching request is parked.
func (h *Held) Arrived() <-chan struct{} { return h.arrived }

// Release lets parked and later matching requests through.
func (h *Held) Release() { h.releaseOnce.Do(func() { close(h.release) }) }

// Hold parks matching requests until Release or their caller gives up; a
// never-released hold is a gateway timeout.
func (m *Mock) Hold(match func(*http.Request) bool, mode HoldMode) *Held {
	h := &Held{arrived: make(chan struct{}), release: make(chan struct{})}
	m.Intercept(match, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		var res *http.Response
		if mode == HoldResponse {
			res = serve()
		}
		h.arriveOnce.Do(func() { close(h.arrived) })
		select {
		case <-h.release:
		case <-r.Context().Done():
			if mode == HoldCommit {
				serve()
			}
			return nil, r.Context().Err()
		}
		if res == nil {
			res = serve()
		}
		return res, nil
	})
	return h
}

// DropValidationResponses processes the next n validations but loses their responses.
func (m *Mock) DropValidationResponses(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropValidations = n
}

// HideValidations simulates an empty report while validations await indexing.
func (m *Mock) HideValidations(hidden bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hideValidations = hidden
}

// SetAdvanceNextBillingOnDecline configures whether declined scheduled renewals
// advance Schedule.NextBilling by one billing cycle.
func (m *Mock) SetAdvanceNextBillingOnDecline(enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.advanceOnDecline = enabled
}

// SetRollNextBillingWhenPaused configures whether due Paused schedules advance
// NextBilling without charging the card.
func (m *Mock) SetRollNextBillingWhenPaused(enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rollWhenPaused = enabled
}

// SetEnforceCardExpiry configures whether RunDue and Direct Post sales decline
// expired cards (Exp < now) with 223 unless Vault.AccountUpdater is true.
func (m *Mock) SetEnforceCardExpiry(enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enforceCardExpiry = enabled
}

// SetVisibilityLag sets how long newly created scheduled renewal transactions
// stay hidden from query.php while /v5/subscriptions reflects updated dates.
func (m *Mock) SetVisibilityLag(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.visibilityLag = d
}

// SetOutage returns HTTP 503 on transact.php, query.php and v5 endpoints until
// the mock clock reaches until. A zero time clears the outage.
func (m *Mock) SetOutage(until time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if until.IsZero() {
		m.outageUntil = time.Time{}
		return
	}
	m.outageUntil = until.UTC()
}

// ClearOutage ends any active simulated outage window immediately.
func (m *Mock) ClearOutage() {
	m.SetOutage(time.Time{})
}

// InOutage reports whether the gateway is currently in a simulated 503 outage.
func (m *Mock) InOutage() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.outageUntil.IsZero() && m.now().Before(m.outageUntil)
}
