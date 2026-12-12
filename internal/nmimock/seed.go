package nmimock

import (
	"sort"
	"time"
)

// Tokenize is Collect.js: a payment token for c.
func (m *Mock) Tokenize(c Card) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.next("tok-")
	m.tokens[t] = c
	return t
}

// Issue sets how the issuer answers for a card stored by its number (the
// Customer Vault's ccnumber): c's Decline, AVS and CVV. Its Last4 and Exp
// come from the request.
func (m *Mock) Issue(number string, c Card) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.issued[number] = c
}

// AddVault stores c in a new vault, as a legacy system did, and returns its id.
func (m *Mock) AddVault(c Card) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := &Vault{ID: m.next("vault"), BillingID: m.next("bill"), Card: c, Created: m.now()}
	m.vaults[v.ID] = v
	return v.ID
}

// PutVault stores v as given, replacing any vault with its id.
func (m *Mock) PutVault(v Vault) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := v.clone()
	if c.Created.IsZero() {
		c.Created = m.now()
	}
	m.vaults[v.ID] = &c
}

// AddCard adds a billing entry to a vault and returns its billing id.
func (m *Mock) AddCard(vault string, c Card) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.mustVault(vault)
	b := Billing{ID: m.next("bill"), Card: c}
	v.Extra = append(v.Extra, b)
	return b.ID
}

// RemoveVault deletes a vault outside OpenRails.
func (m *Mock) RemoveVault(vault string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.vaults, vault)
}

// EditVault changes a vault outside OpenRails.
func (m *Mock) EditVault(vault string, edit func(*Vault)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	edit(m.mustVault(vault))
}

// AddPlan stores a Recurring Plan the account already has.
func (m *Mock) AddPlan(p Plan) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.plans[p.ID] = &p
}

// RemovePlan deletes a Recurring Plan at the gateway: lists omit it and a
// read of it answers 404. Schedules keep their copy of it.
func (m *Mock) RemovePlan(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.plans, id)
}

// AddSchedule stores a recurring subscription NMI bills, and returns its
// id (s.ID when set).
func (m *Mock) AddSchedule(s Schedule) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.ID == "" {
		s.ID = m.next("rsub")
	}
	if s.Created.IsZero() {
		s.Created = m.now()
	}
	m.schedules[s.ID] = &s
	return s.ID
}

// EditSchedule changes a schedule outside OpenRails.
func (m *Mock) EditSchedule(id string, edit func(*Schedule)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	edit(m.mustSchedule(id))
}

// NameSchedules makes the transaction report name each sale's schedule, as
// NMI does on some accounts.
func (m *Mock) NameSchedules() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.namesSchedules = true
}

// DeleteSchedule cancels a schedule outside OpenRails.
func (m *Mock) DeleteSchedule(id string) {
	m.EditSchedule(id, func(s *Schedule) { s.Deleted = true })
}

// ForgetSchedule makes the key hold no schedule id: its v5 read answers
// E_NOT_FOUND, and no report lists it or its sales (another gateway's id).
func (m *Mock) ForgetSchedule(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.schedules, id)
	kept := m.sales[:0]
	for _, s := range m.sales {
		if s.ScheduleID != id {
			kept = append(kept, s)
		}
	}
	m.sales = kept
}

// AddSale records a sale made outside OpenRails (history, or a dashboard
// charge): approved, or declined with its Declined code, DeclineText and
// IssuerCode. Empty fields default to: a new transaction id, USD, the vault's
// primary card and billing id, and now.
func (m *Mock) AddSale(s Sale) Sale {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addSale(s)
}

// EditSale changes an existing transaction as its processor outcome becomes known.
func (m *Mock) EditSale(id string, edit func(*Sale)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sale := m.saleByID(id)
	if sale == nil {
		panic("nmimock: unknown sale " + id)
	}
	edit(sale)
}

func (m *Mock) addSale(s Sale) Sale {
	v := m.mustVault(s.Vault)
	if s.TransactionID == "" {
		s.TransactionID = m.txnID()
	}
	if s.Currency == "" {
		s.Currency = "USD"
	}
	if s.BillingID == "" {
		s.BillingID = v.BillingID
	}
	if s.Card == (Card{}) {
		c, _ := v.cardFor(s.BillingID)
		s.Card = *c
	}
	if s.At.IsZero() {
		s.At = m.now()
	}
	stored := s
	m.sales = append(m.sales, &stored)
	return stored.clone()
}

// AddScheduleSale records an approved charge NMI's recurring engine made
// for a schedule at a time, without advancing it (backdated history).
func (m *Mock) AddScheduleSale(id string, at time.Time) Sale {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.mustSchedule(id)
	return m.addSale(Sale{Book: s.Book, Vault: s.Vault, Amount: s.Amount, OrderID: s.Order, ScheduleID: id, At: at})
}

// AddRecentCharge is a charge of amount on c just processed for another
// merchant customer, for the duplicate window.
func (m *Mock) AddRecentCharge(c Card, amount string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recent = append(m.recent, recentCharge{card: c, amount: amount, at: m.now()})
}

// Refund refunds cents of an approved sale outside OpenRails (a dashboard
// refund) and returns the refund's transaction id.
func (m *Mock) Refund(txID string, cents int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.saleByID(txID)
	if s == nil {
		panic("nmimock: refund of unknown sale " + txID)
	}
	return m.recordRefund(s, cents)
}

// Settle settles an approved sale now, as NMI's batch does: the Query API
// reports it complete, and its last change moves to now.
func (m *Mock) Settle(txID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.saleByID(txID)
	if s == nil || !s.Approved() || s.Voided {
		panic("nmimock: settle of " + txID + ": not an unvoided approved sale")
	}
	at := m.after(s)
	s.Condition, s.Changed, s.SettledAt = "complete", at, at
}

// after is now, or the sale's own time when it is backdated history in the
// future: a later action never precedes the sale it follows.
func (m *Mock) after(s *Sale) time.Time {
	if now := m.now(); now.After(s.At) {
		return now
	}
	return s.At
}

// Void voids an approved, unsettled sale outside OpenRails (a dashboard
// void): the Query API reports its condition as canceled.
func (m *Mock) Void(txID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if bad := m.void(txID); bad != "" {
		panic("nmimock: void of " + txID + ": " + bad)
	}
}

// RenewSchedule is NMI's recurring engine billing a schedule, dated its next
// billing time whatever the clock: approve false declines it with the vault
// card's decline code (202 when the card has none), and the text and issuer
// code SetDeclineText and SetIssuerCode set. Either way the schedule
// advances to its next regular date; NMI never retries a failed period.
func (m *Mock) RenewSchedule(id string, approve bool) Sale {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.renew(m.mustSchedule(id), approve)
}

func (m *Mock) shouldAdvanceOnDecline(s *Schedule) bool {
	if s.AdvanceNextBillingOnDecline != nil {
		return *s.AdvanceNextBillingOnDecline
	}
	return m.advanceOnDecline
}

func (m *Mock) shouldRollWhenPaused(s *Schedule) bool {
	return m.rollWhenPaused || s.RollNextBillingWhenPaused
}

func (m *Mock) declineFor(v *Vault, c Card, at time.Time, checkExpiry bool) (code, text, issuer string) {
	if c.Decline != "" && c.Decline != "vault" {
		return c.Decline, m.texts[c.Last4], m.issuers[c.Last4]
	}
	if checkExpiry && (v == nil || !v.AccountUpdater) && cardExpired(c.Exp, at) {
		text = m.texts[c.Last4]
		if text == "" {
			text = "Expired Card"
		}
		return "223", text, m.issuers[c.Last4]
	}
	return "", "", ""
}

func (m *Mock) recordScheduledApproval(s *Schedule) Sale {
	out := m.addSale(Sale{Book: s.Book, Vault: s.Vault, Amount: s.Amount, OrderID: s.Order, ScheduleID: s.ID, At: s.NextBilling, Scheduled: true})
	s.NextBilling = s.advance(s.NextBilling)
	return out
}

func (m *Mock) recordScheduledDecline(s *Schedule, v *Vault, code, text, issuer string) Sale {
	sale := Sale{
		Book: s.Book, TransactionID: m.txnID(), Vault: s.Vault, Amount: s.Amount, OrderID: s.Order, ScheduleID: s.ID,
		Currency: "USD", Declined: code, DeclineText: text, IssuerCode: issuer, At: s.NextBilling, Scheduled: true,
	}
	if v != nil {
		sale.BillingID, sale.Card = v.BillingID, v.Card
	}
	m.sales = append(m.sales, &sale)
	if m.shouldAdvanceOnDecline(s) {
		s.NextBilling = s.advance(s.NextBilling)
	}
	return sale.clone()
}

func (m *Mock) renew(s *Schedule, approve bool) Sale {
	if !approve {
		v := m.mustVault(s.Vault)
		code := v.Card.Decline // the issuer's answer for this card, else a soft decline
		if code == "" || code == "vault" {
			code = "202"
		}
		return m.recordScheduledDecline(s, v, code, m.texts[v.Card.Last4], m.issuers[v.Card.Last4])
	}
	return m.recordScheduledApproval(s)
}

func (m *Mock) billScheduleLocked(s *Schedule, now time.Time, checkExpiry bool) (Sale, bool) {
	if s.Deleted || s.NextBilling.IsZero() || s.NextBilling.After(now) {
		return Sale{}, false
	}
	if s.Paused {
		if m.shouldRollWhenPaused(s) {
			s.NextBilling = s.advance(s.NextBilling)
		}
		return Sale{}, false
	}
	v := m.vaults[s.Vault]
	if v == nil {
		return m.recordScheduledDecline(s, nil, "200", "Invalid Customer Vault Id", ""), true
	}
	if code, text, issuer := m.declineFor(v, v.Card, s.NextBilling, checkExpiry); code != "" {
		return m.recordScheduledDecline(s, v, code, text, issuer), true
	}
	return m.recordScheduledApproval(s), true
}

// SkipSchedule is NMI's recurring engine passing a schedule's billing date
// without charging it: the date advances and no sale is made.
func (m *Mock) SkipSchedule(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.mustSchedule(id)
	s.NextBilling = s.advance(s.NextBilling)
}

// BillSchedule executes a single due billing cycle for schedule id as of now
// (or the mock clock when now is zero). Deleted and future schedules return
// (Sale{}, false). Paused schedules never charge the card, and roll
// NextBilling by one cycle when RollNextBillingWhenPaused is enabled. Active
// due schedules evaluate card state including card expiry vs Vault.AccountUpdater.
func (m *Mock) BillSchedule(id string, now time.Time) (Sale, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now.IsZero() {
		now = m.now()
	} else {
		now = now.UTC()
	}
	return m.billScheduleLocked(m.mustSchedule(id), now, true)
}

// RunDue plays NMI's recurring engine up to now: every live, unpaused
// schedule bills each date due, approved or declined by its vault's card.
// When RollNextBillingWhenPaused or EnforceCardExpiry are enabled on the mock,
// those rules apply here as well.
func (m *Mock) RunDue() []Sale {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runDueLocked(m.now(), m.enforceCardExpiry)
}

// RunDueSchedules steps NMI's recurring engine forward through virtual time up
// to now (or the mock clock when now is zero). It skips Deleted schedules,
// rolls due Paused schedules without charging when RollNextBillingWhenPaused
// is enabled, and bills active due schedules while evaluating Card.Decline and
// card expiry against Vault.AccountUpdater.
func (m *Mock) RunDueSchedules(now time.Time) []Sale {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runDueLocked(now, true)
}

func (m *Mock) runDueLocked(now time.Time, checkExpiry bool) []Sale {
	if now.IsZero() {
		now = m.now()
	} else {
		now = now.UTC()
	}
	var out []Sale
	stalled := map[string]bool{}
	for {
		var due []*Schedule
		for _, s := range m.schedules {
			if s.Deleted || stalled[s.ID] || s.NextBilling.IsZero() || s.NextBilling.After(now) {
				continue
			}
			if s.Paused && !m.shouldRollWhenPaused(s) {
				continue
			}
			due = append(due, s)
		}
		if len(due) == 0 {
			return out
		}
		sort.Slice(due, func(i, j int) bool {
			if !due[i].NextBilling.Equal(due[j].NextBilling) {
				return due[i].NextBilling.Before(due[j].NextBilling)
			}
			return due[i].ID < due[j].ID
		})
		for _, s := range due {
			before := s.NextBilling
			if sale, billed := m.billScheduleLocked(s, now, checkExpiry); billed {
				out = append(out, sale)
			}
			if !s.NextBilling.After(before) {
				stalled[s.ID] = true
			}
		}
	}
}

func (m *Mock) mustVault(id string) *Vault {
	v := m.vaults[id]
	if v == nil {
		panic("nmimock: unknown vault " + id)
	}
	return v
}

func (m *Mock) mustSchedule(id string) *Schedule {
	s := m.schedules[id]
	if s == nil {
		panic("nmimock: unknown schedule " + id)
	}
	return s
}

// AddNumber accepts a card number a custodian proxy sends straight to the
// gateway, beside the fixture's 4242424242424242.
func (m *Mock) AddNumber(pan string, card Card) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.numbers[pan] = &card
}
