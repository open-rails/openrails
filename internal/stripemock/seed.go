package stripemock

import (
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// monthHours is a provider-owned subscription's period.
const monthHours = 720

// CompleteSetup is the browser confirming a SetupIntent with a new card: the
// card becomes a payment method of the SetupIntent's customer.
func (m *Mock) CompleteSetup(setupIntent string, c Card) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.setups[setupIntent]
	pm := m.id("pm")
	m.methods[pm] = Object{"object": "payment_method", "id": pm, "type": "card", "customer": s["customer"], "livemode": false,
		"card": Object{"brand": c.Brand, "last4": c.Last4, "exp_month": 12, "exp_year": 2035}}
	m.declines[pm] = c.Decline
	s["status"], s["payment_method"] = "succeeded", pm
	return pm
}

// NewPaymentMethod is Stripe Elements creating a payment method from a card
// the browser entered: it belongs to no customer until a PaymentIntent that
// saves it (setup_future_usage) succeeds.
func (m *Mock) NewPaymentMethod(c Card) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	pm := m.id("pm")
	month, year := 12, 2035
	if c.ExpMonth != 0 {
		month, year = c.ExpMonth, c.ExpYear
	}
	m.methods[pm] = Object{"object": "payment_method", "id": pm, "type": "card", "customer": nil, "livemode": false,
		"card": Object{"brand": c.Brand, "last4": c.Last4, "exp_month": month, "exp_year": year, "fingerprint": "fp_" + c.Brand + c.Last4}}
	m.declines[pm] = c.Decline
	return pm
}

// Authenticate completes the issuer challenge on a PaymentIntent awaiting
// it, as the customer's browser does with its client secret.
func (m *Mock) Authenticate(paymentIntent string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	pi, ok := m.intents[paymentIntent]
	if !ok || pi["status"] != "requires_action" {
		return false
	}
	m.chargeLocked(pi)
	return true
}

// AuthenticateSetup completes the bank's challenge on a SetupIntent awaiting
// it: the card is saved to the intent's customer.
func (m *Mock) AuthenticateSetup(setupIntent string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.setups[setupIntent]
	if !ok || s["status"] != "requires_action" {
		return false
	}
	s["status"] = "succeeded"
	if method, ok := m.methods[fmt.Sprint(s["payment_method"])]; ok && method["customer"] == nil {
		method["customer"] = s["customer"]
	}
	return true
}

// ReissueCard is Stripe's card updater giving payment method pm a new card.
func (m *Mock) ReissueCard(pm, brand, last4 string, month int, fingerprint string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.methods[pm]["card"] = Object{"brand": brand, "last4": last4, "exp_month": month, "exp_year": 2036, "fingerprint": fingerprint}
}

// Refund refunds amount (minor units; 0 is the rest) of a charge outside
// OpenRails, as a dashboard refund does, and returns the refund.
func (m *Mock) Refund(charge string, amount int64) (Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	form := url.Values{"charge": {charge}}
	if amount > 0 {
		form.Set("amount", fmt.Sprint(amount))
	}
	status, out := m.createRefund(form)
	if status != http.StatusOK {
		return nil, fmt.Errorf("stripemock: refund of %s answered %d", charge, status)
	}
	return clone(out.(Object)), nil
}

// ReturnRefund is Stripe failing a refund it had settled, as a bank
// returns it: the money goes back to the account, and the charge is
// refundable again. Stripe moves only a succeeded refund to failed. It
// returns the refund, as refund.updated carries it.
func (m *Mock) ReturnRefund(id string) (Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	re, ok := m.refunds[id]
	if !ok || re["status"] != "succeeded" {
		return nil, fmt.Errorf("stripemock: refund %s is not succeeded", id)
	}
	ch := m.charges[fmt.Sprint(re["charge"])]
	ch["amount_refunded"] = ch["amount_refunded"].(int64) - re["amount"].(int64)
	ch["refunded"] = false
	re["status"] = "failed"
	re["failure_reason"] = "expired_or_canceled_card"
	return clone(re), nil
}

// AddCustomer seeds a customer an account already has and returns its id.
func (m *Mock) AddCustomer(email, name string, metadata map[string]string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if metadata == nil {
		metadata = map[string]string{}
	}
	id := m.id("cus")
	m.customers[id] = Object{"object": "customer", "id": id, "email": email, "name": name, "metadata": metadata, "livemode": false, "created": m.now().Unix(),
		"invoice_settings": Object{"default_payment_method": nil}}
	return id
}

// AddSubscription seeds a provider-owned subscription paid for its current
// period, in the pinned API version's shape (period on the item, charge under
// invoice.payments). It returns the subscription id.
func (m *Mock) AddSubscription(customer, method, price string, amount int64, start, end time.Time) string {
	return m.addSubscription(customer, method, price, amount, start, end, true)
}

// AddIncompleteSubscription seeds a subscription whose first invoice is open
// and unpaid (Stripe's incomplete): it moved no money. It returns the
// subscription id.
func (m *Mock) AddIncompleteSubscription(customer, method, price string, amount int64, start, end time.Time) string {
	return m.addSubscription(customer, method, price, amount, start, end, false)
}

func (m *Mock) addSubscription(customer, method, price string, amount int64, start, end time.Time, paid bool) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.customers[customer]; !ok {
		m.customers[customer] = Object{"object": "customer", "id": customer, "metadata": map[string]string{}, "livemode": false, "invoice_settings": Object{"default_payment_method": method}}
	}
	m.methods[method] = Object{"object": "payment_method", "id": method, "type": "card", "customer": customer, "livemode": false, "card": Object{"brand": "visa", "last4": "4242", "exp_month": 12, "exp_year": 2035}}
	id := m.id("sub")
	item := Object{"id": price, "unit_amount": amount, "currency": "usd"}
	if stored, ok := m.prices[price]; ok {
		item["object"], item["product"], item["recurring"] = "price", stored["product"], stored["recurring"]
	}
	m.subs[id] = Object{"object": "subscription", "id": id, "customer": customer, "status": "active", "cancel_at_period_end": false, "canceled_at": nil, "livemode": false,
		"created": start.Unix(), "start_date": start.Unix(),
		"default_payment_method": method, "metadata": map[string]string{}, "currency": "usd",
		"items": Object{"object": "list", "data": []Object{{"id": m.id("si"), "price": item, "current_period_start": start.Unix(), "current_period_end": end.Unix()}}}}
	m.invoiceLocked(id, amount, paid)["billing_reason"] = "subscription_create"
	if !paid {
		m.subs[id]["status"] = "incomplete"
	}
	return id
}

// AddSubscriptionItem adds an item billing price to a subscription, over its
// current period: it then bills several prices.
func (m *Mock) AddSubscriptionItem(sub, price string, amount int64) {
	_ = m.AddSubscriptionItemWithQuantity(sub, price, amount, 1)
}

// AddSubscriptionItemWithQuantity adds an item billing price and quantity to a
// subscription over its current period and returns the new si_… id.
func (m *Mock) AddSubscriptionItemWithQuantity(sub, price string, amount, quantity int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.subs[sub]["items"].(Object)
	data := items["data"].([]Object)
	item := Object{"id": price, "unit_amount": amount, "currency": "usd"}
	if stored, ok := m.prices[price]; ok {
		item["object"], item["product"], item["recurring"] = "price", stored["product"], stored["recurring"]
		if cur, ok := stored["currency"]; ok && cur != "" {
			item["currency"] = cur
		}
	}
	itemID := m.id("si")
	row := Object{
		"id":                   itemID,
		"price":                item,
		"current_period_start": data[0]["current_period_start"],
		"current_period_end":   data[0]["current_period_end"],
	}
	if quantity > 1 {
		row["quantity"] = quantity
	}
	items["data"] = append(data, row)
	return itemID
}

// RemoveSubscriptionItem drops the named si_… item from sub.
func (m *Mock) RemoveSubscriptionItem(sub, itemID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.subs[sub]["items"].(Object)
	data := items["data"].([]Object)
	out := make([]Object, 0, len(data))
	for _, it := range data {
		if id, _ := it["id"].(string); id != itemID {
			out = append(out, it)
		}
	}
	items["data"] = out
}

// SetQuantity sets a subscription's seats: its item's quantity.
func (m *Mock) SetQuantity(sub string, quantity int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.subs[sub]["items"].(Object)["data"].([]Object)[0]["quantity"] = quantity
}

// RecutInitialInvoice replaces sub's latest subscription_create invoice with a
// fresh multi-line invoice reflecting all current items on sub.
func (m *Mock) RecutInitialInvoice(sub string, paid bool) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.subs[sub]; ok {
		if prev, ok := s["latest_invoice"].(Object); ok {
			if prevID, _ := prev["id"].(string); prevID != "" {
				delete(m.invoices, prevID)
			}
		}
	}
	inv := m.invoiceLocked(sub, m.subscriptionTotalLocked(sub), paid)
	inv["billing_reason"] = "subscription_create"
	return clone(inv)
}

func (m *Mock) subscriptionTotalLocked(sub string) int64 {
	s := m.subs[sub]
	data := s["items"].(Object)["data"].([]Object)
	var total int64
	for _, it := range data {
		unit, _ := it["price"].(Object)["unit_amount"].(int64)
		qty := int64(1)
		if q, ok := it["quantity"].(int64); ok && q > 0 {
			qty = q
		}
		total += unit * qty
	}
	return total
}

// invoiceLocked cuts the subscription's latest invoice; paid moves money.
func (m *Mock) invoiceLocked(sub string, amount int64, paid bool) Object {
	inv := m.newInvoiceLocked(sub, amount)
	inv["status"], inv["attempt_count"] = "open", int64(1)
	inv["status_transitions"].(Object)["finalized_at"] = m.now().Unix()
	if paid {
		m.payInvoiceLocked(inv)
	} else {
		inv["next_payment_attempt"] = m.now().Add(72 * time.Hour).Unix()
	}
	return inv
}

func (m *Mock) newInvoiceLocked(sub string, amount int64) Object {
	s := m.subs[sub]
	data := s["items"].(Object)["data"].([]Object)
	id := m.id("in")
	var lines []Object
	total := amount
	if len(data) <= 1 {
		item := data[0]
		price := item["price"].(Object)["id"]
		lines = []Object{{
			"object":            "line_item",
			"id":                m.id("il"),
			"invoice":           id,
			"description":       "Subscription " + fmt.Sprint(price),
			"currency":          "usd",
			"amount":            amount,
			"quantity":          int64(1),
			"subscription_item": item["id"],
			"parent":            Object{"type": "subscription_item_details", "subscription_item_details": Object{"subscription_item": item["id"]}},
			"period":            Object{"start": item["current_period_start"], "end": item["current_period_end"]},
			"pricing":           Object{"type": "price_details", "price_details": Object{"price": price}},
		}}
	} else {
		total = 0
		lines = make([]Object, 0, len(data))
		for _, item := range data {
			priceObj := item["price"].(Object)
			price := priceObj["id"]
			unit, _ := priceObj["unit_amount"].(int64)
			qty := int64(1)
			if q, ok := item["quantity"].(int64); ok && q > 0 {
				qty = q
			}
			lineAmt := unit * qty
			total += lineAmt
			lines = append(lines, Object{
				"object":            "line_item",
				"id":                m.id("il"),
				"invoice":           id,
				"description":       "Subscription " + fmt.Sprint(price),
				"currency":          "usd",
				"amount":            lineAmt,
				"quantity":          qty,
				"subscription_item": item["id"],
				"parent":            Object{"type": "subscription_item_details", "subscription_item_details": Object{"subscription_item": item["id"]}},
				"period":            Object{"start": item["current_period_start"], "end": item["current_period_end"]},
				"pricing":           Object{"type": "price_details", "price_details": Object{"price": price}},
			})
		}
	}
	inv := Object{"object": "invoice", "id": id, "customer": s["customer"], "currency": "usd", "total": total, "amount_due": total,
		"amount_paid": int64(0), "amount_remaining": total, "amount_paid_off_stripe": int64(0), "starting_balance": int64(0),
		"pre_payment_credit_notes_amount": int64(0), "post_payment_credit_notes_amount": int64(0), "created": m.now().Unix(),
		"billing_reason": "subscription_cycle", "status": "draft", "attempt_count": int64(0), "metadata": map[string]string{}, "livemode": false,
		"status_transitions": Object{"finalized_at": nil, "paid_at": nil},
		"parent":             Object{"type": "subscription_details", "subscription_details": Object{"subscription": sub}},
		"lines":              Object{"object": "list", "has_more": false, "url": "/v1/invoices/" + id + "/lines", "data": lines},
		"payments":           Object{"object": "list", "data": []Object{}, "has_more": false, "url": "/v1/invoice_payments"}}
	m.invoices[id] = inv
	s["latest_invoice"] = inv
	return inv
}

func (m *Mock) payInvoiceLocked(inv Object) {
	sub := inv["parent"].(Object)["subscription_details"].(Object)["subscription"].(string)
	s := m.subs[sub]
	amount := inv["amount_remaining"].(int64)
	if amount > 0 {
		pi := Object{"object": "payment_intent", "id": m.id("pi"), "amount": amount, "currency": inv["currency"], "customer": s["customer"], "payment_method": s["default_payment_method"], "livemode": false, "metadata": map[string]string{}, "created": m.now().Unix()}
		m.intents[pi["id"].(string)] = pi
		m.order = append(m.order, pi["id"].(string))
		m.chargeLocked(pi)["created"] = m.now().Unix()
		inv["payments"] = Object{"object": "list", "has_more": false, "url": "/v1/invoice_payments", "data": []Object{{"object": "invoice_payment", "id": m.id("inpay"),
			"invoice": inv["id"], "status": "paid", "currency": inv["currency"], "amount_paid": amount, "amount_requested": amount, "created": m.now().Unix(), "is_default": true, "livemode": false,
			"status_transitions": Object{"paid_at": m.now().Unix(), "canceled_at": nil}, "payment": Object{"type": "payment_intent", "payment_intent": pi["id"]}}}}
	}
	inv["status"], inv["amount_paid"], inv["amount_remaining"], inv["next_payment_attempt"] = "paid", inv["amount_due"], int64(0), nil
	inv["status_transitions"].(Object)["paid_at"] = m.now().Unix()
}

func (m *Mock) changePrice(sub, price string, amount, proration int64, paid bool) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subs[sub]
	s["items"].(Object)["data"].([]Object)[0]["price"] = Object{"id": price, "unit_amount": amount, "currency": "usd"}
	inv := m.invoiceLocked(sub, proration, paid)
	inv["billing_reason"] = "subscription_update"
	period := inv["lines"].(Object)["data"].([]Object)[0]["period"].(Object)
	if now := m.now().Unix(); now > period["start"].(int64) && now < period["end"].(int64) {
		period["start"] = now
	}
	return clone(s)
}

// PortalPriceChange is the customer switching price in Stripe's portal: the
// item moves at once and Stripe invoices the proration, left open.
func (m *Mock) PortalPriceChange(sub, price string, amount, proration int64) Object {
	return m.changePrice(sub, price, amount, proration, false)
}

// PortalPriceChangePaid is a portal price switch whose proration invoice
// Stripe charged at once.
func (m *Mock) PortalPriceChangePaid(sub, price string, amount, proration int64) Object {
	return m.changePrice(sub, price, amount, proration, true)
}

// PortalCancelAtPeriodEnd is the customer, in Stripe's portal, canceling at
// the end of the period (cancel true) or undoing that (false); it returns the
// subscription.
func (m *Mock) PortalCancelAtPeriodEnd(sub string, cancel bool) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subs[sub]
	s["cancel_at_period_end"] = cancel
	return clone(s)
}

// RenewSubscription is Stripe billing its subscription for the next period;
// it returns the invoice.
func (m *Mock) RenewSubscription(sub string, paid bool) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subs[sub]
	data := s["items"].(Object)["data"].([]Object)
	item := data[0]
	start, end := item["current_period_end"].(int64), item["current_period_end"].(int64)+monthHours*3600
	for _, it := range data {
		it["current_period_start"], it["current_period_end"] = start, end
	}
	if price, ok := m.schedulePriceLocked(s, start); ok {
		amount, _ := m.priceAmountLocked(price)
		item["price"] = Object{"id": price, "unit_amount": amount, "currency": "usd"}
	}
	amount := item["price"].(Object)["unit_amount"].(int64)
	if len(data) > 1 {
		amount = m.subscriptionTotalLocked(sub)
	}
	s["status"] = "active"
	if !paid {
		s["status"] = "past_due"
	}
	return clone(m.invoiceLocked(sub, amount, paid))
}

// CollectRetry is Stripe's retry collecting the subscription's latest
// invoice: paid, the subscription active again. It returns the invoice.
func (m *Mock) CollectRetry(sub string) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subs[sub]
	inv := s["latest_invoice"].(Object)
	if inv["status"] != "paid" {
		m.payInvoiceLocked(inv)
	}
	s["status"] = "active"
	return clone(inv)
}

// ChargeInvoiceItem is Stripe invoicing a one-off item on price to the
// subscription's customer, paid at once; it returns the invoice.
func (m *Mock) ChargeInvoiceItem(sub, price string, amount int64) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv := m.newInvoiceLocked(sub, amount)
	line := inv["lines"].(Object)["data"].([]Object)[0]
	line["description"], line["pricing"] = "Invoice item "+price, Object{"type": "price_details", "price_details": Object{"price": price}}
	inv["billing_reason"], inv["status"], inv["attempt_count"] = "manual", "open", int64(1)
	inv["status_transitions"].(Object)["finalized_at"] = m.now().Unix()
	m.payInvoiceLocked(inv)
	return clone(inv)
}

// DraftRenewal is Stripe rolling the subscription into its next period with
// a draft invoice it has not finalized or tried to collect; it returns the
// subscription.
func (m *Mock) DraftRenewal(sub string) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subs[sub]
	item := s["items"].(Object)["data"].([]Object)[0]
	start := item["current_period_end"].(int64)
	item["current_period_start"], item["current_period_end"] = start, start+monthHours*3600
	m.newInvoiceLocked(sub, item["price"].(Object)["unit_amount"].(int64))
	return clone(s)
}

// CollectDraft finalizes and pays the draft invoice; it returns the invoice.
func (m *Mock) CollectDraft(sub string) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv := m.subs[sub]["latest_invoice"].(Object)
	if inv["status"] == "draft" {
		inv["status_transitions"].(Object)["finalized_at"] = m.now().Unix()
		inv["attempt_count"] = int64(1)
		m.payInvoiceLocked(inv)
	}
	return clone(inv)
}

// CancelSubscription is the subscription ended at Stripe at someone's
// request (the customer's portal or the dashboard); it returns the
// subscription.
func (m *Mock) CancelSubscription(sub string) Object {
	return m.EndSubscription(sub, "cancellation_requested")
}

// EndSubscription is the subscription ended at Stripe for reason
// (cancellation_details.reason: cancellation_requested, payment_failed or
// payment_disputed); it returns the subscription.
func (m *Mock) EndSubscription(sub, reason string) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subs[sub]
	m.endLocked(s, reason)
	return clone(s)
}

// endLocked ends s now, for reason (Stripe's cancellation_details.reason).
func (m *Mock) endLocked(s Object, reason string) {
	s["status"], s["canceled_at"], s["ended_at"] = "canceled", m.now().Unix(), m.now().Unix()
	s["cancellation_details"] = Object{"reason": reason, "comment": nil, "feedback": nil}
}

// SetSubscriptionStatus moves a subscription to status; retrying says
// whether Stripe still has a payment attempt scheduled on its open invoice.
// It returns the subscription.
func (m *Mock) SetSubscriptionStatus(sub, status string, retrying bool) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subs[sub]
	s["status"] = status
	if inv, ok := s["latest_invoice"].(Object); ok && inv["status"] == "open" {
		inv["next_payment_attempt"] = nil
		if retrying {
			inv["next_payment_attempt"] = m.now().Add(72 * time.Hour).Unix()
		}
	}
	return clone(s)
}

// EditCard is a change to payment method pm's card through Stripe's API or
// portal (an expiry edit).
func (m *Mock) EditCard(pm string, edit func(card Object)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	edit(m.methods[pm]["card"].(Object))
}

// Detach detaches payment method pm from its customer at Stripe.
func (m *Mock) Detach(pm string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.methods[pm]["customer"] = nil
}

// TagSubscription sets a subscription's metadata key and creation time, as an
// object another system made carries them.
func (m *Mock) TagSubscription(id, key, value string, created time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subs[id]
	s["metadata"] = map[string]string{key: value}
	s["created"] = created.Unix()
}

// Dispute opens or updates the dispute id on the latest charge of sub's latest
// invoice: status and card case_type as Stripe reports them. It answers the
// dispute; created is set once.
func (m *Mock) Dispute(id, sub, status, caseType, reason string) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.disputes[id]
	if !ok {
		inv := m.subs[sub]["latest_invoice"].(Object)
		pi := inv["payments"].(Object)["data"].([]Object)[0]["payment"].(Object)["payment_intent"]
		intent := m.intents[fmt.Sprint(pi)]
		ch := m.charges[fmt.Sprint(intent["latest_charge"])]
		d = Object{"object": "dispute", "id": id, "charge": ch["id"], "payment_intent": pi, "amount": ch["amount"], "currency": ch["currency"],
			"created": m.now().Unix(), "livemode": false, "metadata": map[string]string{},
			"balance_transactions": []Object{m.disputeBalanceLocked(id, ch)}}
		m.disputes[id] = d
	}
	if status == "won" && d["status"] != "won" {
		d["balance_transactions"] = append(d["balance_transactions"].([]Object),
			m.balanceLocked("adjustment", "dispute_reversal", id, d["amount"].(int64), fmt.Sprint(d["currency"]), func(int64) int64 { return -DisputeFee }))
	}
	d["status"], d["reason"] = status, reason
	d["payment_method_details"] = Object{"type": "card", "card": Object{"brand": "visa", "case_type": caseType, "network_reason_code": "10.4"}}
	out := Object{}
	for k, v := range d {
		out[k] = v
	}
	return out
}

// ChargeDispute opens or updates the dispute id on a charge, as Dispute does
// for a subscription's: status and reason as Stripe reports them, a
// chargeback. Opening it withdraws the charge and DisputeFee in one balance
// transaction. It answers the dispute.
func (m *Mock) ChargeDispute(id, charge, status, reason string) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.disputes[id]
	if !ok {
		ch := m.charges[charge]
		ch["disputed"] = true
		d = Object{"object": "dispute", "id": id, "charge": charge, "payment_intent": ch["payment_intent"], "amount": ch["amount"], "currency": ch["currency"],
			"created": m.now().Unix(), "livemode": false, "metadata": map[string]string{},
			"payment_method_details": Object{"type": "card", "card": Object{"brand": "visa", "case_type": "chargeback", "network_reason_code": "10.4"}},
			"balance_transactions":   []Object{m.disputeBalanceLocked(id, ch)}}
		m.disputes[id] = d
	}
	if status == "won" && d["status"] != "won" {
		// A won dispute returns the charge and the dispute fee.
		ch := m.charges[charge]
		d["balance_transactions"] = append(d["balance_transactions"].([]Object),
			m.balanceLocked("adjustment", "dispute_reversal", id, ch["amount"].(int64), fmt.Sprint(ch["currency"]), func(int64) int64 { return -DisputeFee }))
	}
	d["status"], d["reason"] = status, reason
	return clone(d)
}

// disputeBalanceLocked is a dispute's withdrawal of its charge and its fee.
func (m *Mock) disputeBalanceLocked(id string, ch Object) Object {
	return m.balanceLocked("adjustment", "dispute", id, -ch["amount"].(int64), fmt.Sprint(ch["currency"]), func(int64) int64 { return DisputeFee })
}

// AddPaidProrationAdjustmentInvoice cuts and pays a subscription_update invoice
// carrying a negative proration credit line (with creditQty) and a positive
// charge line (with chargeQty), returning the finalized paid invoice object.
func (m *Mock) AddPaidProrationAdjustmentInvoice(sub, creditItemID, creditPriceID string, creditAmount, creditQty int64, chargeItemID, chargePriceID string, chargeAmount, chargeQty int64) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.subs[sub]
	data := s["items"].(Object)["data"].([]Object)
	start := data[0]["current_period_start"]
	end := data[0]["current_period_end"]
	id := m.id("in")
	total := creditAmount + chargeAmount
	lines := []Object{
		{
			"object":            "line_item",
			"id":                m.id("il"),
			"invoice":           id,
			"description":       "Unused time on " + creditPriceID,
			"currency":          "usd",
			"amount":            creditAmount,
			"quantity":          creditQty,
			"subscription_item": creditItemID,
			"parent":            Object{"type": "subscription_item_details", "subscription_item_details": Object{"subscription_item": creditItemID}},
			"period":            Object{"start": start, "end": end},
			"pricing":           Object{"type": "price_details", "price_details": Object{"price": creditPriceID}},
		},
		{
			"object":            "line_item",
			"id":                m.id("il"),
			"invoice":           id,
			"description":       "Remaining time on " + chargePriceID,
			"currency":          "usd",
			"amount":            chargeAmount,
			"quantity":          chargeQty,
			"subscription_item": chargeItemID,
			"parent":            Object{"type": "subscription_item_details", "subscription_item_details": Object{"subscription_item": chargeItemID}},
			"period":            Object{"start": start, "end": end},
			"pricing":           Object{"type": "price_details", "price_details": Object{"price": chargePriceID}},
		},
	}
	inv := Object{
		"object": "invoice", "id": id, "customer": s["customer"], "currency": "usd",
		"total": total, "amount_due": total, "amount_paid": int64(0), "amount_remaining": total,
		"amount_paid_off_stripe": int64(0), "starting_balance": int64(0),
		"pre_payment_credit_notes_amount": int64(0), "post_payment_credit_notes_amount": int64(0),
		"created": m.now().Unix(), "billing_reason": "subscription_update", "status": "open",
		"attempt_count": int64(1), "metadata": map[string]string{}, "livemode": false,
		"status_transitions": Object{"finalized_at": m.now().Unix(), "paid_at": nil},
		"parent":             Object{"type": "subscription_details", "subscription_details": Object{"subscription": sub}},
		"lines":              Object{"object": "list", "has_more": false, "url": "/v1/invoices/" + id + "/lines", "data": lines},
		"payments":           Object{"object": "list", "data": []Object{}, "has_more": false, "url": "/v1/invoice_payments"},
	}
	m.invoices[id] = inv
	s["latest_invoice"] = inv
	m.payInvoiceLocked(inv)
	return clone(inv)
}
