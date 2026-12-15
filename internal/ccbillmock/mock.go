// Package ccbillmock is a stateful CCBill DataLink for tests and test
// fixtures: the ACTIVEMEMBERS roster, NEW, REBILL, CANCELLATION, EXPIRE and
// CHARGEBACK transaction exports and the subscription-management (SMS)
// status, cancel and refund actions. Point
// Deps.ProviderEndpoints.CCBillDataLinkURL at URL. Only tests and test
// fixtures may import it.
//
// Times are written as CCBill's DataLink guide writes them: a roster or NEW
// row's transaction timestamp as YYYYMMDDHHMMSS, a REBILL row's and every
// rebill, expire and cancel date as YYYY-MM-DD. CCBill names no zone for them; they are UTC,
// the zone OpenRails reads them in.
//
// As CCBill's guide says, DataLink answers a live account (no testMode=1) one
// request every 60 minutes on SetClock's clock, refusing another with "A
// request has been made within the last 60 minutes." and listing it in
// Unexpected; test mode is exempt.
//
// A status read answers SetStatus's record, with every field CCBill's API
// guide lists; otherwise 2 (rebilling) for a member with a rebill date, 1
// with its expirationDate for one with an expiry instead, or one canceled,
// and -3 (no record) for any other id; a refused login answers -1.
//
// refundTransaction does what CCBill's API guide says it does: it refunds the
// amount sent and cancels and expires the subscription (status 0, cancel and
// expiration dates today, refundsIssued counted), answering 1; a subscription
// already refunded answers 0, and an unknown one -3. AnswerNext makes the next
// call of an action answer a code instead, with or without its effect.
//
// Known differences from real CCBill: credentials are checked only after
// RequireCredentials; a roster row fills only its id, sub-account, date,
// username, email, status and dates of the guide's default fields; a NEW row
// is what AddSignup seeds, not every member; exports honor
// startTime and endTime (CCBill's MST clock), refuse a range over 24 hours as
// CCBill does, and list only signups, rebills, cancellations, expiries and
// chargebacks. A refused request does not restart the hour.
package ccbillmock

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Member is one row of the ACTIVEMEMBERS roster. Rebill is the next rebill
// date; a canceled member with access left has Expiry instead.
type Member struct {
	SubscriptionID, Subaccount, Username, Email string
	Signup                                      time.Time
	Rebill, Expiry                              *time.Time
}

// Rebill is one REBILL row: a charge CCBill made, its amount a decimal in
// major units with no currency.
type Rebill struct {
	SubscriptionID, TransactionID string
	At                            time.Time
	Amount                        string
}

// Cancellation is one CANCELLATION row: a member who stopped rebilling at
// At and keeps access until Expires.
type Cancellation struct {
	SubscriptionID string
	At, Expires    time.Time
}

// Signup is one NEW row: a member's signup at At with its initial and
// recurring terms (decimals in major units, periods in days).
type Signup struct {
	SubscriptionID, Username, Email string
	At                              time.Time
	Initial, Recurring              string
	InitialDays, RecurringDays      int
}

// Expiry is one EXPIRE row: a subscription whose paid time ended on Expires;
// Canceled is when its member canceled, nil when a rebill failed.
type Expiry struct {
	SubscriptionID string
	Expires        time.Time
	Canceled       *time.Time
}

// Chargeback is one CHARGEBACK row: a charge of the subscription reversed at
// At, its amount a decimal in major units with no currency.
type Chargeback struct {
	SubscriptionID string
	At             time.Time
	Amount         string
}

// Status is a viewSubscriptionStatus answer, as CCBill's API guide documents
// it: Status 0 inactive, 1 active with its customer's cancel, 2 active. Cancel
// and Expires are dates (YYYYMMDD), Signup an instant; zero ones are omitted.
type Status struct {
	SubscriptionID                       string
	Subaccount                           string
	Status                               int
	Recurring                            bool
	Signup, Cancel, Expires              time.Time
	Rebills, Chargebacks, Refunds, Voids int
}

// Refund is one refundTransaction CCBill carried out: its amount as sent.
type Refund struct {
	SubscriptionID, Amount string
	At                     time.Time
}

// answer is the code the next call of an action answers, and whether the
// action takes effect first.
type answer struct {
	code     string
	executed bool
}

// Call is one SMS action CCBill received.
type Call struct {
	Path string
	Form url.Values
}

// Request is one DataLink request (/data/main.cgi): its types, whether it
// was a live account's, when it came, and an export's startTime and endTime,
// both inclusive. Refused is a live request within the hour.
type Request struct {
	Types      string
	Live       bool
	At         time.Time
	Start, End time.Time
	Refused    bool
}

// Mock is a running fake DataLink. Its methods are safe for concurrent use.
type Mock struct {
	server        *httptest.Server
	mu            sync.Mutex
	seq           int
	members       []Member
	signups       []Signup
	rebills       []Rebill
	cancellations []Cancellation
	expiries      []Expiry
	chargebacks   []Chargeback
	statuses      map[string]Status
	cancels       map[string]int
	refunds       []Refund
	next          map[string]answer
	calls         []Call
	requests      []Request
	lastLive      map[string]time.Time
	clock         func() time.Time
	odd           []string
	auth          *credentials
}

// credentials are the only DataLink login answered; refused says how others
// are turned away.
type credentials struct {
	username, password string
	status             bool
}

// mst is the clock DataLink's startTime and endTime are read in.
var mst = time.FixedZone("MST", -7*60*60)

// New starts DataLink on a loopback listener; Close stops it.
func New() *Mock {
	m := &Mock{cancels: map[string]int{}, statuses: map[string]Status{}, next: map[string]answer{}, lastLive: map[string]time.Time{}, clock: time.Now}
	m.server = httptest.NewServer(m)
	return m
}

// URL is the loopback root: Deps.ProviderEndpoints.CCBillDataLinkURL.
func (m *Mock) URL() string { return m.server.URL }

// Close stops the listener.
func (m *Mock) Close() { m.server.Close() }

func (m *Mock) nextID() string {
	m.seq++
	return fmt.Sprintf("10%017d", m.seq)
}

// AddMember lists a member and returns its subscription id (SubscriptionID
// when set).
func (m *Mock) AddMember(member Member) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if member.SubscriptionID == "" {
		member.SubscriptionID = m.nextID()
	}
	m.members = append(m.members, member)
	return member.SubscriptionID
}

// AddRebill records a rebill and returns its transaction id (TransactionID
// when set).
func (m *Mock) AddRebill(r Rebill) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.TransactionID == "" {
		r.TransactionID = m.nextID()
	}
	m.rebills = append(m.rebills, r)
	return r.TransactionID
}

// AddCancellation records a member's cancellation.
func (m *Mock) AddCancellation(c Cancellation) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancellations = append(m.cancellations, c)
}

// AddSignup records a member's signup and returns its subscription id
// (SubscriptionID when set).
func (m *Mock) AddSignup(s Signup) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.SubscriptionID == "" {
		s.SubscriptionID = m.nextID()
	}
	m.signups = append(m.signups, s)
	return s.SubscriptionID
}

// AddExpiry records the end of a subscription's paid time.
func (m *Mock) AddExpiry(e Expiry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expiries = append(m.expiries, e)
}

// AddChargeback records a chargeback of a subscription's charge.
func (m *Mock) AddChargeback(c Chargeback) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chargebacks = append(m.chargebacks, c)
}

// SetStatus is the status read's answer for s.SubscriptionID from now on.
func (m *Mock) SetStatus(s Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses[s.SubscriptionID] = s
}

// RequireCredentials makes DataLink answer only username and password. Any
// other login is refused as CCBill refuses one: an export with a 401 when
// status is set, else with an "Authentication failed" answer; a
// subscription-management action with -1.
func (m *Mock) RequireCredentials(username, password string, status bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.auth = &credentials{username: username, password: password, status: status}
}

// Canceled counts the cancelSubscription calls CCBill received for id.
func (m *Mock) Canceled(id string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancels[id]
}

// AnswerNext makes the next call of action answer code (-7: an internal
// error), carrying the action out first when executed.
func (m *Mock) AnswerNext(action, code string, executed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next[action] = answer{code: code, executed: executed}
}

// Refund is a refund the merchant makes in CCBill's admin: it does what
// refundTransaction does and answers its code.
func (m *Mock) Refund(id, amount string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refund(id, amount)
}

// Refunds are the refunds CCBill carried out, in order.
func (m *Mock) Refunds() []Refund {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Refund(nil), m.refunds...)
}

// Calls are every SMS action received, in order: status reads and cancels.
func (m *Mock) Calls() []Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Call(nil), m.calls...)
}

// Mutations are the SMS actions that change a subscription (cancels, refunds).
func (m *Mock) Mutations() []Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Call
	for _, c := range m.calls {
		if c.Form.Get("action") != "viewSubscriptionStatus" {
			out = append(out, c)
		}
	}
	return out
}

// SetClock sets the clock DataLink's hour runs on.
func (m *Mock) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clock = now
}

// Requests are the DataLink requests received, in order.
func (m *Mock) Requests() []Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Request(nil), m.requests...)
}

// Unexpected lists requests the mock does not model; tests assert it empty.
func (m *Mock) Unexpected() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := append([]string(nil), m.odd...)
	sort.Strings(out)
	return out
}

func (m *Mock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	m.mu.Lock()
	defer m.mu.Unlock()
	if a := m.auth; a != nil && r.URL.Path == "/data/main.cgi" && (r.Form.Get("username") != a.username || r.Form.Get("password") != a.password) {
		if a.status {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, "Error: Authentication failed.")
		return
	}
	if r.URL.Path == "/data/main.cgi" && !m.admit(r.Form) {
		_, _ = io.WriteString(w, "Error: A request has been made within the last 60 minutes.")
		return
	}
	switch {
	case r.URL.Path == "/utils/subscriptionManagement.cgi":
		m.calls = append(m.calls, Call{Path: r.URL.Path, Form: r.Form})
		id := r.Form.Get("subscriptionId")
		if a := m.auth; a != nil && (r.Form.Get("username") != a.username || r.Form.Get("password") != a.password) {
			_, _ = io.WriteString(w, "<results>-1</results>")
			return
		}
		usingSubacc := strings.TrimSpace(r.Form.Get("usingSubacc"))
		switch r.Form.Get("action") {
		case "viewSubscriptionStatus":
			if st, ok := m.statuses[id]; ok {
				if st.Subaccount != "" && usingSubacc != "" && usingSubacc != st.Subaccount {
					_, _ = io.WriteString(w, "<results>-4</results>")
					return
				}
				_, _ = io.WriteString(w, statusDocument(st))
				return
			}
			mem := m.member(id)
			if mem == nil && m.cancels[id] == 0 {
				_, _ = io.WriteString(w, "<results>-3</results>") // no record
				return
			}
			if mem != nil && mem.Subaccount != "" && usingSubacc != "" && usingSubacc != mem.Subaccount {
				_, _ = io.WriteString(w, "<results>-4</results>")
				return
			}
			status, dates := "2", "" // rebilling
			if mem != nil && mem.Rebill == nil && mem.Expiry != nil {
				status, dates = "1", "<expirationDate>"+mem.Expiry.UTC().Format("20060102150405")+"</expirationDate>"
			}
			if m.cancels[id] > 0 {
				status = "1" // canceled, access through the paid period
			}
			if status == "2" && mem != nil && mem.Rebill != nil {
				dates = "<nextBillingDate>" + mem.Rebill.UTC().Format("20060102") + "</nextBillingDate>"
			}
			_, _ = io.WriteString(w, "<results><subscriptionStatus>"+status+"</subscriptionStatus>"+dates+"</results>")
		case "cancelSubscription":
			if st, ok := m.statuses[id]; ok && st.Subaccount != "" && usingSubacc != "" && usingSubacc != st.Subaccount {
				_, _ = io.WriteString(w, "<results>-4</results>")
				return
			}
			m.cancels[id]++
			if st, ok := m.statuses[id]; ok && st.Status == 2 {
				st.Status, st.Cancel = 1, m.clock().UTC()
				m.statuses[id] = st
			}
			_, _ = io.WriteString(w, "<results>1</results>")
		case "refundTransaction":
			if st, ok := m.statuses[id]; ok && st.Subaccount != "" && usingSubacc != "" && usingSubacc != st.Subaccount {
				_, _ = io.WriteString(w, "<results>-4</results>")
				return
			}
			next, injected := m.next["refundTransaction"]
			delete(m.next, "refundTransaction")
			code := "1"
			if !injected || next.executed {
				code = m.refund(id, r.Form.Get("amount"))
			}
			if injected {
				code = next.code
			}
			_, _ = io.WriteString(w, "<results>"+code+"</results>")
		default:
			m.odd = append(m.odd, "sms "+r.Form.Get("action"))
			w.WriteHeader(http.StatusBadRequest)
		}
	case r.URL.Path == "/data/main.cgi" && r.Form.Get("transactionTypes") == "ACTIVEMEMBERS":
		var rows []string
		for _, mem := range m.members {
			subacc := mem.Subaccount
			if subacc == "" {
				subacc = "0000"
			}
			// The guide's 26 default fields, after the type and account.
			rows = append(rows, fmt.Sprintf(`"ACTIVEMEMBERS","%s","%s","%s","%s","","","%s","","","","","","","%s","","Y","","","","","","%s","","","","%s",""`,
				r.Form.Get("clientAccnum"), subacc, mem.SubscriptionID, mem.Signup.UTC().Format("20060102150405"), mem.Username, mem.Email, date(mem.Rebill), date(mem.Expiry)))
		}
		_, _ = io.WriteString(w, strings.Join(rows, "\n"))
	case r.URL.Path == "/data/main.cgi" && r.Form.Get("transactionTypes") != "":
		start, err1 := time.ParseInLocation("20060102150405", r.Form.Get("startTime"), mst)
		end, err2 := time.ParseInLocation("20060102150405", r.Form.Get("endTime"), mst)
		if err1 != nil || err2 != nil {
			m.odd = append(m.odd, "export without a window")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch {
		case end.Before(start):
			m.odd = append(m.odd, "export ending before it starts")
			_, _ = io.WriteString(w, "Error: Start date is greater than end date.")
			return
		case end.Sub(start) > 24*time.Hour:
			m.odd = append(m.odd, "export over 24 hours")
			_, _ = io.WriteString(w, "Error: Selected period is greater than 24 hours.")
			return
		}
		req := &m.requests[len(m.requests)-1]
		req.Start, req.End = start, end
		var rows []string
		if strings.Contains(r.Form.Get("transactionTypes"), "NEW") {
			for _, su := range m.signups {
				if at := su.At.Truncate(time.Second); at.Before(start) || at.After(end) {
					continue
				}
				// The guide's default NEW fields after the type and account.
				rows = append(rows, fmt.Sprintf(`"NEW","999999","0000","%s","%s","","","%s","","","","","","","%s","","ACTIVE","%s","%d","%s","%d","Y","VISA","",""`,
					su.SubscriptionID, su.At.UTC().Format("20060102150405"), su.Username, su.Email, su.Initial, su.InitialDays, su.Recurring, su.RecurringDays))
			}
		}
		if strings.Contains(r.Form.Get("transactionTypes"), "REBILL") {
			for _, rb := range m.rebills {
				if at := rb.At.Truncate(time.Second); at.Before(start) || at.After(end) {
					continue
				}
				rows = append(rows, fmt.Sprintf(`"REBILL","999999","0000","%s","%s","%s","%s"`, rb.SubscriptionID, date(&rb.At), rb.TransactionID, rb.Amount))
			}
		}
		if strings.Contains(r.Form.Get("transactionTypes"), "CANCELLATION") {
			for _, c := range m.cancellations {
				if at := c.At.Truncate(time.Second); at.Before(start) || at.After(end) {
					continue
				}
				// The guide's default CANCELLATION fields after the type and
				// account: subscription id, expire date, cancel date, batched.
				rows = append(rows, fmt.Sprintf(`"CANCELLATION","999999","0000","%s","%s","%s","N"`, c.SubscriptionID, date(&c.Expires), date(&c.At)))
			}
		}
		if strings.Contains(r.Form.Get("transactionTypes"), "EXPIRE") {
			for _, e := range m.expiries {
				// An expiry is listed on its day: DataLink dates it, it states no time.
				if day := e.Expires.UTC().Truncate(24 * time.Hour); day.Before(start.UTC().Truncate(24*time.Hour)) || day.After(end) {
					continue
				}
				rows = append(rows, fmt.Sprintf(`"EXPIRE","999999","0000","%s","%s","%s","N"`, e.SubscriptionID, date(&e.Expires), date(e.Canceled)))
			}
		}
		if strings.Contains(r.Form.Get("transactionTypes"), "CHARGEBACK") {
			for _, c := range m.chargebacks {
				if at := c.At.Truncate(time.Second); at.Before(start) || at.After(end) {
					continue
				}
				// The guide's default CHARGEBACK fields after the type and
				// account: subscription id, timestamp, accounting amount.
				rows = append(rows, fmt.Sprintf(`"CHARGEBACK","%s","0000","%s","%s","%s"`, r.Form.Get("clientAccnum"), c.SubscriptionID, c.At.UTC().Format("20060102150405"), c.Amount))
			}
		}
		_, _ = io.WriteString(w, strings.Join(rows, "\n"))
	default:
		m.odd = append(m.odd, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// refund carries out a refundTransaction of id and answers its code: the
// subscription is canceled and expired today, its refund counted.
func (m *Mock) refund(id, amount string) string {
	st, ok := m.statuses[id]
	if !ok {
		mem := m.member(id)
		if mem == nil {
			return "-3"
		}
		st = Status{SubscriptionID: id, Status: 2, Recurring: true, Signup: mem.Signup}
	}
	if st.Refunds > 0 {
		return "0"
	}
	now := m.clock().UTC()
	st.Status, st.Refunds, st.Cancel, st.Expires = 0, st.Refunds+1, now, now
	m.statuses[id] = st
	m.refunds = append(m.refunds, Refund{SubscriptionID: id, Amount: amount, At: now})
	return "1"
}

// member is the roster's member id, or nil.
func (m *Mock) member(id string) *Member {
	for i := range m.members {
		if m.members[i].SubscriptionID == id {
			return &m.members[i]
		}
	}
	return nil
}

// admit records a DataLink request; false refuses a live account's within an
// hour of its last answered one.
func (m *Mock) admit(form url.Values) bool {
	now, account := m.clock(), form.Get("clientAccnum")
	req := Request{Types: form.Get("transactionTypes"), Live: form.Get("testMode") != "1", At: now}
	if last, ok := m.lastLive[account]; req.Live && ok && now.Sub(last) < time.Hour {
		req.Refused = true
		m.requests = append(m.requests, req)
		m.odd = append(m.odd, "live DataLink request within 60 minutes of the last")
		return false
	}
	if req.Live {
		m.lastLive[account] = now
	}
	m.requests = append(m.requests, req)
	return true
}

// statusDocument is a status read's XML answer: CCBill's nine fields.
func statusDocument(s Status) string {
	day := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format("20060102")
	}
	signup := ""
	if !s.Signup.IsZero() {
		signup = s.Signup.UTC().Format("20060102150405")
	}
	recurring := 0
	if s.Recurring {
		recurring = 1
	}
	return fmt.Sprintf("<?xml version='1.0'?><results><cancelDate>%s</cancelDate><chargebacksIssued>%d</chargebacksIssued><expirationDate>%s</expirationDate>"+
		"<recurringSubscription>%d</recurringSubscription><refundsIssued>%d</refundsIssued><signupDate>%s</signupDate><subscriptionStatus>%d</subscriptionStatus>"+
		"<timesRebilled>%d</timesRebilled><voidsIssued>%d</voidsIssued></results>",
		day(s.Cancel), s.Chargebacks, day(s.Expires), recurring, s.Refunds, signup, s.Status, s.Rebills, s.Voids)
}

func date(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.DateOnly)
}
