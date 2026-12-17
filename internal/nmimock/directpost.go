package nmimock

import (
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Direct Post answers are urlencoded: response 1 approved, 2 declined,
// 3 error; response_code 100 approved, 300 gateway rejection.
func rejected(text string) string {
	return "response=3&responsetext=" + url.QueryEscape(text) + "&authcode=&transactionid=&avsresponse=&cvvresponse=&orderid=&type=&response_code=300"
}

func answer(fields ...string) string {
	v := make([]string, 0, len(fields)/2)
	for i := 0; i+1 < len(fields); i += 2 {
		v = append(v, fields[i]+"="+url.QueryEscape(fields[i+1]))
	}
	return strings.Join(v, "&")
}

func (m *Mock) directPost(form url.Values) string {
	switch {
	case form.Get("type") == "validate":
		return m.validate(form)
	case form.Get("type") == "sale" || form.Get("recurring") == "rebill_subscription":
		return m.sale(form)
	case form.Get("type") == "refund":
		return m.directRefund(form)
	case form.Get("type") == "void":
		return m.directVoid(form)
	case form.Get("recurring") == "update_subscription":
		return m.updateSubscription(form)
	case form.Get("recurring") == "delete_subscription":
		return m.deleteSubscription(form)
	case form.Get("recurring") == "add_subscription":
		id, err := m.addSubscription(form)
		if err != "" {
			return rejected(err)
		}
		return answer("response", "1", "responsetext", "Subscription added", "subscription_id", id, "orderid", form.Get("orderid"), "response_code", "100")
	case form.Get("customer_vault") == "add_customer":
		return m.vaultCard(form)
	}
	m.odd = append(m.odd, "POST transact.php type="+form.Get("type")+" recurring="+form.Get("recurring"))
	return rejected("Invalid Transaction Type")
}

// resolveCard is the vault and card a request names.
func (m *Mock) resolveCard(form url.Values) (*Vault, *Card, string) {
	// A custodian proxy or direct-card sale sends a PAN straight to the gateway.
	// Keep the fixture's gateway receipt independent of OpenRails' saved-method
	// rows; a vault is created only when customer_vault=add_customer is requested.
	if pan := form.Get("ccnumber"); pan != "" {
		number := strings.NewReplacer(" ", "", "-", "").Replace(pan)
		if known := m.numbers[number]; known != nil {
			card := *known
			card.Exp = form.Get("ccexp")
			return &Vault{Card: card}, &card, ""
		}
		if issued, ok := m.issued[number]; ok {
			card := issued
			card.Last4 = number[len(number)-4:]
			card.Exp = form.Get("ccexp")
			return &Vault{Card: card}, &card, ""
		}
		if !luhn(number) {
			return nil, nil, "Invalid Credit Card Number REFID:3187654324"
		}
		card := Card{Brand: brandOf(number), Last4: number[len(number)-4:], Exp: form.Get("ccexp")}
		return &Vault{Card: card}, &card, ""
	}
	v := m.vaults[form.Get("customer_vault_id")]
	if v == nil {
		return nil, nil, "Invalid Customer Vault Id"
	}
	c, ok := v.cardFor(form.Get("billing_id"))
	if !ok {
		return nil, nil, "Invalid Billing Id"
	}
	return v, c, ""
}

func (m *Mock) sale(form url.Values) string {
	m.attempts = append(m.attempts, form)
	if form.Get("payment_token") != "" {
		return m.tokenSale(form)
	}
	v, charged, bad := m.resolveCard(form)
	if bad != "" {
		return rejected(bad)
	}
	order := form.Get("orderid")
	amount, currency, scheduleID := form.Get("amount"), strings.ToUpper(form.Get("currency")), ""
	if form.Get("recurring") == "rebill_subscription" {
		s := m.schedules[form.Get("subscription_id")]
		if s == nil || s.Deleted || s.Vault != v.ID {
			return rejected("Invalid subscription")
		}
		// The schedule supplies the attempted amount on declines as well as
		// approvals; the request does not repeat those saved terms.
		amount, currency, scheduleID = s.Amount, "USD", s.ID
	}
	billingID := form.Get("billing_id")
	if billingID == "" {
		billingID = v.BillingID
	}
	if code, text, issuer := m.declineFor(v, *charged, m.now(), m.enforceCardExpiry); code != "" {
		d := &Sale{Book: book(form), TransactionID: m.txnID(), OrderID: order, OrderDescription: form.Get("order_description"), Vault: v.ID, BillingID: billingID, Amount: amount, ScheduleID: scheduleID,
			Currency: currency, Card: *charged, Declined: code, IssuerCode: issuer, DeclineText: text, At: m.now()}
		m.sales = append(m.sales, d)
		vaultID := v.ID
		if form.Get("ccnumber") != "" && form.Get("customer_vault") == "add_customer" && charged.VaultsDeclined {
			created := &Vault{Book: book(form), ID: m.next("vault"), BillingID: m.next("bill"), Card: *charged, Created: m.now()}
			m.vaults[created.ID] = created
			vaultID = created.ID
		}
		return answer("response", "2", "responsetext", d.declineText(), "authcode", "", "transactionid", d.TransactionID, "avsresponse", charged.AVS, "cvvresponse", charged.CVV,
			"orderid", order, "type", "sale", "response_code", code, "customer_vault_id", vaultID)
	}
	if m.duplicate > 0 {
		m.duplicate--
		return rejected("Duplicate transaction REFID:3187654321")
	}
	if !m.unsupportedDuplicateCheck && (m.duplicateOf(*charged, amount) || m.withinDupSeconds(*charged, form, amount)) {
		return rejected("Duplicate transaction REFID:3187654322")
	}
	if form.Get("ccnumber") != "" && form.Get("customer_vault") == "add_customer" {
		if charged.Decline == "vault" {
			m.refusedSaves++
			return rejected("Card refused REFID:3187654326")
		}
		created := &Vault{Book: book(form), ID: m.next("vault"), BillingID: m.next("bill"), Card: *charged, Created: m.now()}
		m.vaults[created.ID] = created
		v = created
		billingID = v.BillingID
	}
	s := &Sale{Book: book(form), TransactionID: m.txnID(), OrderID: order, OrderDescription: form.Get("order_description"), Vault: v.ID, BillingID: billingID, Amount: amount, ScheduleID: scheduleID,
		Currency: currency, InitiatedBy: form.Get("initiated_by"), Indicator: form.Get("stored_credential_indicator"),
		Initial: form.Get("initial_transaction_id"), Card: *charged, At: m.now()}
	if m.hide > 0 {
		m.hide--
		s.Hidden = true
	}
	m.sales = append(m.sales, s)
	m.remember(*charged, amount)
	fields := []string{"response", "1", "responsetext", "SUCCESS", "authcode", "123456", "transactionid", s.TransactionID, "network_transaction_id", "ntid_" + s.TransactionID, "avsresponse", charged.AVS, "cvvresponse", charged.CVV,
		"orderid", order, "type", "sale", "response_code", "100", "customer_vault_id", v.ID}
	fields = append(fields, m.partial(s, *charged, form)...)
	if form.Get("recurring") == "add_subscription" {
		id, bad := m.addSubscription(form)
		if bad != "" {
			return rejected(bad)
		}
		s.ScheduleID = id
		fields = append(fields, "subscription_id", id)
	}
	return answer(fields...)
}

// tokenSale charges a Collect.js token; customer_vault=add_customer stores
// the card in a new vault when the sale is approved.
func (m *Mock) tokenSale(form url.Values) string {
	c, ok := m.cardOf(form.Get("payment_token"))
	if !ok {
		return rejected("Invalid Payment Token")
	}
	order, amount, currency := form.Get("orderid"), form.Get("amount"), strings.ToUpper(form.Get("currency"))
	s := &Sale{Book: book(form), TransactionID: m.txnID(), OrderID: order, OrderDescription: form.Get("order_description"), Amount: amount, Currency: currency,
		InitiatedBy: form.Get("initiated_by"), Indicator: form.Get("stored_credential_indicator"), Initial: form.Get("initial_transaction_id"), Card: c, At: m.now()}
	if code, text, issuer := m.declineFor(nil, c, m.now(), m.enforceCardExpiry); code != "" {
		s.Declined, s.IssuerCode, s.DeclineText = code, issuer, text
		m.sales = append(m.sales, s)
		fields := []string{"response", "2", "responsetext", s.declineText(), "authcode", "", "transactionid", s.TransactionID, "avsresponse", c.AVS, "cvvresponse", c.CVV,
			"orderid", order, "type", "sale", "response_code", code}
		if form.Get("customer_vault") == "add_customer" && c.VaultsDeclined {
			v := &Vault{Book: book(form), ID: m.next("vault"), BillingID: m.next("bill"), Card: c, Created: m.now()}
			m.vaults[v.ID] = v
			fields = append(fields, "customer_vault_id", v.ID)
		}
		return answer(fields...)
	}
	if m.duplicate > 0 {
		m.duplicate--
		return rejected("Duplicate transaction REFID:3187654321")
	}
	if !m.unsupportedDuplicateCheck && m.duplicateOf(c, amount) {
		return rejected("Duplicate transaction REFID:3187654322")
	}
	fields := []string{"response", "1", "responsetext", "SUCCESS", "authcode", "123456", "transactionid", s.TransactionID, "network_transaction_id", "ntid_" + s.TransactionID, "avsresponse", c.AVS, "cvvresponse", c.CVV,
		"orderid", order, "type", "sale", "response_code", "100"}
	if form.Get("customer_vault") == "add_customer" {
		if c.Decline == "vault" {
			m.refusedSaves++
			return rejected("Card refused REFID:3187654326")
		}
		v := &Vault{Book: book(form), ID: m.next("vault"), BillingID: m.next("bill"), Card: c, Created: m.now()}
		m.vaults[v.ID] = v
		s.Vault, s.BillingID = v.ID, v.BillingID
		fields = append(fields, "customer_vault_id", v.ID)
	}
	fields = append(fields, m.partial(s, c, form)...)
	if m.hide > 0 {
		m.hide--
		s.Hidden = true
	}
	m.sales = append(m.sales, s)
	m.remember(c, amount)
	return answer(fields...)
}

// partial applies the issuer's partial approval of c to an approved sale:
// the answer names the amount approved and the rest unpaid
// (amount_authorized, partial_payment_balance); the reports keep the
// requested Amount.
func (m *Mock) partial(s *Sale, c Card, form url.Values) []string {
	limit := m.partials[c.Last4]
	if limit == "" || centsOf(limit) >= centsOf(s.Amount) {
		return nil
	}
	s.PartialBalance = decimalCents(centsOf(s.Amount) - centsOf(limit))
	s.HeldInFull = form.Get("partial_payments") == "payment_in_full"
	return []string{"amount_authorized", limit, "partial_payment_id", m.txnID(), "partial_payment_balance", s.PartialBalance}
}

// addSubscription enrolls a vault on a stored plan; start_date (YYYYMMDD)
// is the first charge, else one cadence from now.
func (m *Mock) addSubscription(form url.Values) (string, string) {
	plan, ok := m.plan(form.Get("plan_id"))
	v := m.vaults[form.Get("customer_vault_id")]
	if !ok || v == nil {
		return "", "Invalid plan or vault"
	}
	s := &Schedule{Book: book(form), ID: m.next("rsub"), Vault: v.ID, Plan: plan.ID, Amount: plan.Amount, Order: form.Get("orderid"), Days: plan.Days, Months: plan.Months}
	if next, err := time.Parse("20060102", form.Get("start_date")); err == nil {
		s.NextBilling = next
	} else {
		s.NextBilling = s.advance(m.now().Truncate(24 * time.Hour))
	}
	s.Created = m.now()
	m.schedules[s.ID] = s
	return s.ID, ""
}

// updateSubscription moves a schedule to a vault, a named plan, or (custom
// schedules only) a new amount or cadence. The next billing date never moves.
func (m *Mock) updateSubscription(form url.Values) string {
	s := m.schedules[form.Get("subscription_id")]
	if s == nil || s.Deleted {
		return rejected("Invalid subscription")
	}
	if m.failUpdates > 0 {
		m.failUpdates--
		return rejected("Subscription update unavailable")
	}
	if vault := form.Get("customer_vault_id"); vault != "" {
		if m.vaults[vault] == nil {
			return rejected("Invalid Customer Vault Id")
		}
		s.Vault = vault
	}
	if paused := form.Get("paused_subscription"); paused != "" {
		was := s.Paused
		s.Paused = paused == "true" || paused == "1" // the v5 field is "0"/"1"; Direct Post takes either
		// Resumed, it bills from its next date to come: paused cycles are skipped.
		for was && !s.Paused && !s.NextBilling.IsZero() && !s.NextBilling.After(m.now()) {
			s.NextBilling = s.advance(s.NextBilling)
		}
	}
	if planID := form.Get("plan_id"); planID != "" {
		plan, ok := m.plan(planID)
		if !ok {
			return rejected("Invalid plan")
		}
		s.Plan, s.Amount, s.Custom, s.Days, s.Months = planID, plan.Amount, false, plan.Days, plan.Months
	} else if s.Custom {
		if amount := form.Get("plan_amount"); amount != "" {
			s.Amount = amount
		}
		if days, err := strconv.Atoi(form.Get("day_frequency")); err == nil {
			s.Days, s.Months = days, 0
		}
		if months, err := strconv.Atoi(form.Get("month_frequency")); err == nil {
			s.Months, s.Days = months, 0
		}
	}
	return answer("response", "1", "responsetext", "Subscription updated", "subscription_id", s.ID, "response_code", "100")
}

// deleteSubscription is the merchant deleting a schedule: Inactive from then,
// readable by id, absent from the recurring report.
func (m *Mock) deleteSubscription(form url.Values) string {
	s := m.schedules[form.Get("subscription_id")]
	if s == nil || s.Deleted {
		return rejected("Invalid subscription")
	}
	s.Deleted = true
	return answer("response", "1", "responsetext", "Subscription deleted", "subscription_id", s.ID, "response_code", "100")
}

// validate is a no-funds verification: the issuer refuses a card it would
// never honor; a funds decline (202/203) still verifies.
func (m *Mock) validate(form url.Values) string {
	v, c, bad := m.resolveCard(form)
	if bad != "" {
		return rejected(bad)
	}
	if m.duplicateOf(*c, "0.00") {
		return rejected("Duplicate transaction REFID:3187654323")
	}
	id := m.txnID()
	approved := c.Decline == "" || c.Decline == "202" || c.Decline == "203"
	code := c.Decline
	if m.declineValid > 0 {
		m.declineValid--
		approved, code = false, "200"
	}
	if approved {
		m.remember(*c, "0.00")
	}
	m.validations = append(m.validations, &Validation{TransactionID: id, Vault: v.ID, BillingID: form.Get("billing_id"), Card: *c, Approved: approved, Form: form, At: m.now()})
	if !approved {
		return answer("response", "2", "responsetext", declineText(m.texts[c.Last4]), "authcode", "", "transactionid", id, "avsresponse", c.AVS, "cvvresponse", c.CVV, "orderid", form.Get("orderid"), "type", "validate", "response_code", code)
	}
	return answer("response", "1", "responsetext", "VALIDATED", "authcode", "", "transactionid", id, "network_transaction_id", "ntid_"+id, "avsresponse", c.AVS, "cvvresponse", c.CVV, "orderid", form.Get("orderid"), "type", "validate", "response_code", "100")
}

func (m *Mock) directRefund(form url.Values) string {
	id, err := m.refund(form.Get("transactionid"), form.Get("amount"))
	if err != "" {
		return rejected(err)
	}
	return answer("response", "1", "responsetext", "SUCCESS", "transactionid", id, "type", "refund", "response_code", "100")
}

func (m *Mock) directVoid(form url.Values) string {
	if bad := m.void(form.Get("transactionid")); bad != "" {
		return rejected(bad)
	}
	return answer("response", "1", "responsetext", "Transaction Void Successful", "transactionid", form.Get("transactionid"), "type", "void", "response_code", "100")
}

// void cancels an unsettled approved sale or an auth probe.
func (m *Mock) void(txID string) string {
	if m.probes[txID] {
		delete(m.probes, txID)
		return ""
	}
	s := m.saleByID(txID)
	if s == nil || !s.Approved() || s.Voided || s.RefundedCents > 0 {
		return "Transaction not found or not voidable"
	}
	at := m.after(s)
	s.Voided, s.Changed, s.VoidedAt = true, at, at
	return ""
}

// refund returns up to the unrefunded amount of an approved sale; "" is all.
func (m *Mock) refund(txID, amount string) (string, string) {
	s := m.saleByID(txID)
	if s == nil || !s.Approved() {
		return "", "Transaction not found"
	}
	left := centsOf(s.Amount) - s.RefundedCents
	cents := left
	if amount != "" {
		if _, err := strconv.ParseFloat(amount, 64); err != nil {
			return "", "Invalid amount"
		}
		cents = centsOf(amount)
	}
	if cents <= 0 || cents > left {
		return "", "Refund amount may not exceed the transaction balance"
	}
	return m.recordRefund(s, cents), ""
}

func (m *Mock) recordRefund(s *Sale, cents int64) string {
	id := m.txnID()
	s.RefundedCents += cents
	s.RefundIDs = append(s.RefundIDs, id)
	s.Changed = m.now()
	m.refunds = append(m.refunds, &refund{ID: id, Sale: s, Cents: cents, At: m.now()})
	return id
}

func (m *Mock) duplicateOf(c Card, amount string) bool {
	if m.opts.DuplicateWindow <= 0 {
		return false
	}
	now := m.now()
	for _, r := range m.recent {
		if r.card.Brand == c.Brand && r.card.Last4 == c.Last4 && r.amount == amount && now.Sub(r.at) < m.opts.DuplicateWindow {
			return true
		}
	}
	return false
}

func (m *Mock) remember(c Card, amount string) {
	if m.opts.DuplicateWindow > 0 {
		m.recent = append(m.recent, recentCharge{card: c, amount: amount, at: m.now()})
	}
}

// withinDupSeconds is the per-request dup_seconds check against approved
// sales of the vault's same card and amount, indexed or not.
func (m *Mock) withinDupSeconds(c Card, form url.Values, amount string) bool {
	window, _ := strconv.Atoi(form.Get("dup_seconds"))
	if window <= 0 {
		return false
	}
	for _, s := range m.sales {
		if s.Approved() && s.Vault == form.Get("customer_vault_id") && s.Card.Brand == c.Brand && s.Card.Last4 == c.Last4 &&
			s.Amount == amount && m.now().Sub(s.At) <= time.Duration(window)*time.Second {
			return true
		}
	}
	return false
}

func (m *Mock) saleByID(id string) *Sale {
	for _, s := range m.sales {
		if s.TransactionID == id {
			return s
		}
	}
	return nil
}

func (m *Mock) plan(id string) (Plan, bool) {
	if p := m.plans[id]; p != nil {
		return *p, true
	}
	if m.opts.PlanFallback != nil {
		return m.opts.PlanFallback(id)
	}
	return Plan{}, false
}

// vaultCard is the Customer Vault taking a card number itself (no token):
// add_customer creates the vault. The caller's customer_vault_id and
// billing_id are kept when given.
func (m *Mock) vaultCard(form url.Values) string {
	number := strings.NewReplacer(" ", "", "-", "").Replace(form.Get("ccnumber"))
	if !luhn(number) {
		return rejected("Invalid Credit Card Number REFID:3187654324")
	}
	exp := form.Get("ccexp")
	if _, err := time.Parse("0106", exp); err != nil {
		return rejected("Invalid Credit Card Expiration REFID:3187654325")
	}
	c, ok := m.issued[number]
	if !ok {
		c = Card{Brand: brandOf(number)}
	}
	c.Last4, c.Exp = number[len(number)-4:], exp
	if c.Decline == "vault" {
		m.refusedSaves++
		return rejected("Card refused REFID:3187654326")
	}
	id, billing := form.Get("customer_vault_id"), form.Get("billing_id")
	if billing == "" {
		billing = m.next("bill")
	}
	if id == "" {
		id = m.next("vault")
	}
	if m.vaults[id] != nil {
		return rejected("Duplicate Customer Vault Id REFID:3187654329")
	}
	m.vaults[id] = &Vault{Book: book(form), ID: id, BillingID: billing, Card: c, Created: m.now()}
	return answer("response", "1", "responsetext", "Customer Added", "authcode", "", "transactionid", "", "avsresponse", "", "cvvresponse", "",
		"orderid", "", "type", "", "response_code", "100", "customer_vault_id", id)
}

func luhn(number string) bool {
	if len(number) < 12 || len(number) > 19 {
		return false
	}
	sum := 0
	for i := 0; i < len(number); i++ {
		d := int(number[len(number)-1-i] - '0')
		if d < 0 || d > 9 {
			return false
		}
		if i%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

func brandOf(number string) string {
	switch {
	case strings.HasPrefix(number, "4"):
		return "visa"
	case strings.HasPrefix(number, "34"), strings.HasPrefix(number, "37"):
		return "amex"
	case strings.HasPrefix(number, "5"), strings.HasPrefix(number, "2"):
		return "mastercard"
	case strings.HasPrefix(number, "6"):
		return "discover"
	}
	return ""
}

// book is the merchant-defined field 20 of a request.
func book(form url.Values) string { return form.Get("merchant_defined_field_20") }
