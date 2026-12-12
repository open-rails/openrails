package stripe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/retry"
)

// StripeBill is one finalized provider invoice, separate from the monetary
// receipts that settle it. Amounts are Stripe minor units, never catalog money.
type StripeBill struct {
	ID, SubscriptionID, CustomerID, Currency, Status, Reason       string
	Metadata                                                       map[string]string
	Total, AmountDue, AmountPaid, AmountRemaining, AmountOffStripe int64
	StartingBalance, PrePaymentCredit, PostPaymentCredit           int64
	Created, FinalizedAt, PaidAt, DueAt                            time.Time
	Lines                                                          []StripeBillLine
	Payments                                                       []StripeBillPayment
	Raw                                                            json.RawMessage
}

// StripeBillLine retains the accepted line amount independently of quantity:
// taxes, discounts and prorations must not be repriced through today's catalog.
type StripeBillLine struct {
	ID, PriceID, SubscriptionItemID, Description string
	Quantity                                     *int
	Amount                                       int64
	PeriodStart, PeriodEnd                       time.Time
	Raw                                          json.RawMessage
}

// StripeBillPayment is an actual invoice allocation with the verified Charge
// identity and amount. Non-cash settlement never produces a synthetic Charge.
type StripeBillPayment struct {
	ID, ChargeID, PaymentIntentID, Kind, Status, Currency string
	// PaymentMethodRef is the Charge's payment method (pm_…): the card it was
	// taken from.
	PaymentMethodRef     string
	CardBrand, CardLast4 string
	Amount               int64
	PaidAt               time.Time
}

type stripeBillList struct {
	Data    []json.RawMessage `json:"data"`
	HasMore bool              `json:"has_more"`
}

type stripeBillEnvelope struct {
	ID           string          `json:"id"`
	Subscription json.RawMessage `json:"subscription"`
	Customer     json.RawMessage `json:"customer"`
	Parent       struct {
		SubscriptionDetails struct {
			Subscription json.RawMessage `json:"subscription"`
		} `json:"subscription_details"`
	} `json:"parent"`
	Metadata          map[string]string `json:"metadata"`
	Currency          string            `json:"currency"`
	Status            string            `json:"status"`
	Reason            string            `json:"billing_reason"`
	Total             int64             `json:"total"`
	AmountDue         int64             `json:"amount_due"`
	AmountPaid        int64             `json:"amount_paid"`
	AmountRemaining   int64             `json:"amount_remaining"`
	AmountOffStripe   int64             `json:"amount_paid_off_stripe"`
	StartingBalance   int64             `json:"starting_balance"`
	PrePaymentCredit  int64             `json:"pre_payment_credit_notes_amount"`
	PostPaymentCredit int64             `json:"post_payment_credit_notes_amount"`
	Created           int64             `json:"created"`
	DueAt             int64             `json:"due_date"`
	Transitions       struct {
		FinalizedAt int64 `json:"finalized_at"`
		PaidAt      int64 `json:"paid_at"`
	} `json:"status_transitions"`
	Lines    *stripeBillList `json:"lines"`
	Payments *stripeBillList `json:"payments"`
}

// stripeVerifiedCharge is the subset of a Stripe Charge needed to verify an
// invoice payment settlement in O(1) from an already-fetched /v1/charges page.
type stripeVerifiedCharge struct {
	ID              string
	Customer        string
	Status          string
	Currency        string
	Captured        bool
	Paid            bool
	Amount          int64
	AmountCaptured  int64
	PaymentIntentID string
	PaymentMethod   string
	CardBrand       string
	CardLast4       string
}

// stripeChargeIndex indexes already-fetched Stripe charges by Charge ID and
// PaymentIntent ID so bulk bill hydration resolves settlements in O(1) without
// N+1 GET /v1/payment_intents/{id} and GET /v1/charges/{id} round trips.
type stripeChargeIndex struct {
	byChargeID        map[string]stripeVerifiedCharge
	byPaymentIntentID map[string][]stripeVerifiedCharge
}

func newStripeChargeIndex(rawCharges []json.RawMessage) *stripeChargeIndex {
	idx := &stripeChargeIndex{
		byChargeID:        make(map[string]stripeVerifiedCharge, len(rawCharges)),
		byPaymentIntentID: make(map[string][]stripeVerifiedCharge, len(rawCharges)),
	}
	for _, raw := range rawCharges {
		var c struct {
			ID                   string          `json:"id"`
			Customer             json.RawMessage `json:"customer"`
			Status               string          `json:"status"`
			Currency             string          `json:"currency"`
			Captured             bool            `json:"captured"`
			Paid                 bool            `json:"paid"`
			Amount               int64           `json:"amount"`
			AmountCaptured       int64           `json:"amount_captured"`
			Intent               json.RawMessage `json:"payment_intent"`
			PaymentMethod        string          `json:"payment_method"`
			PaymentMethodDetails struct {
				Card payments.StripeCardDetails `json:"card"`
			} `json:"payment_method_details"`
		}
		if json.Unmarshal(raw, &c) != nil || strings.TrimSpace(c.ID) == "" {
			continue
		}
		vc := stripeVerifiedCharge{
			ID:              strings.TrimSpace(c.ID),
			Customer:        stripeObjectID(c.Customer),
			Status:          strings.TrimSpace(c.Status),
			Currency:        strings.TrimSpace(c.Currency),
			Captured:        c.Captured,
			Paid:            c.Paid,
			Amount:          c.Amount,
			AmountCaptured:  c.AmountCaptured,
			PaymentIntentID: stripeObjectID(c.Intent),
			PaymentMethod:   strings.TrimSpace(c.PaymentMethod),
		}
		if card := payments.NormalizeStripeCard(c.PaymentMethodDetails.Card); card != nil {
			vc.CardBrand, vc.CardLast4 = card.Brand, card.Last4
		}
		idx.byChargeID[vc.ID] = vc
		if vc.PaymentIntentID != "" {
			idx.byPaymentIntentID[vc.PaymentIntentID] = append(idx.byPaymentIntentID[vc.PaymentIntentID], vc)
		}
	}
	return idx
}

func (c stripeVerifiedCharge) matchesPayment(chargeID, intentID, currency string, amount int64) bool {
	if chargeID != "" && c.ID != chargeID {
		return false
	}
	if c.Status != "succeeded" || !c.Paid || !c.Captured || !strings.EqualFold(c.Currency, currency) || c.AmountCaptured != amount {
		return false
	}
	if intentID != "" && c.PaymentIntentID != intentID {
		return false
	}
	return true
}

func (idx *stripeChargeIndex) lookupCharge(chargeID, intentID, currency string, amount int64) (stripeVerifiedCharge, bool) {
	if idx == nil || chargeID == "" {
		return stripeVerifiedCharge{}, false
	}
	c, ok := idx.byChargeID[chargeID]
	if !ok || !c.matchesPayment(chargeID, intentID, currency, amount) {
		return stripeVerifiedCharge{}, false
	}
	return c, true
}

// lookupPaymentIntentCharge resolves a PaymentIntent-backed invoice payment
// when the charge window contains exactly one succeeded, captured charge for
// intentID matching currency and amount. Any ambiguity or absence falls back
// to targeted GETs.
func (idx *stripeChargeIndex) lookupPaymentIntentCharge(intentID, currency string, amount int64) (stripeVerifiedCharge, bool) {
	if idx == nil || intentID == "" {
		return stripeVerifiedCharge{}, false
	}
	candidates := idx.byPaymentIntentID[intentID]
	var (
		matched stripeVerifiedCharge
		found   int
	)
	for _, c := range candidates {
		if c.Status == "succeeded" || c.Paid || c.Captured {
			if !c.matchesPayment("", intentID, currency, amount) {
				return stripeVerifiedCharge{}, false
			}
			matched = c
			found++
		}
	}
	if found != 1 {
		return stripeVerifiedCharge{}, false
	}
	return matched, true
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

func stripeBillTime(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

func parseStripeBill(raw json.RawMessage) (StripeBill, stripeBillEnvelope, error) {
	var env stripeBillEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return StripeBill{}, env, fmt.Errorf("decode Stripe invoice: %w", err)
	}
	subID := stripeObjectID(env.Parent.SubscriptionDetails.Subscription)
	if subID == "" {
		subID = stripeObjectID(env.Subscription)
	}
	b := StripeBill{ID: env.ID, SubscriptionID: subID, CustomerID: stripeObjectID(env.Customer), Currency: strings.ToUpper(env.Currency),
		Status: env.Status, Reason: env.Reason, Metadata: env.Metadata, Total: env.Total, AmountDue: env.AmountDue,
		AmountPaid: env.AmountPaid, AmountRemaining: env.AmountRemaining, AmountOffStripe: env.AmountOffStripe,
		StartingBalance: env.StartingBalance, PrePaymentCredit: env.PrePaymentCredit, PostPaymentCredit: env.PostPaymentCredit,
		Created: stripeBillTime(env.Created), FinalizedAt: stripeBillTime(env.Transitions.FinalizedAt), PaidAt: stripeBillTime(env.Transitions.PaidAt), DueAt: stripeBillTime(env.DueAt), Raw: raw}
	if b.ID == "" || b.Currency == "" {
		return b, env, fmt.Errorf("Stripe invoice lacks identity or currency")
	}
	return b, env, nil
}

// VisitSubscriptionBills pages the subscription's invoice history. Reading only
// latest_invoice loses earlier invoices when webhooks arrive late or unordered.
func (p *HTTPStripeLivenessProber) VisitSubscriptionBills(ctx context.Context, subscriptionID string, visit func(StripeBill) error) error {
	if strings.TrimSpace(subscriptionID) == "" || visit == nil {
		return fmt.Errorf("Stripe invoice subscription and visitor are required")
	}
	query := url.Values{
		"subscription": {subscriptionID},
		"expand[]":     {"data.payments", "data.amount_paid_off_stripe"},
	}
	return p.visitBillList(ctx, "/v1/invoices", query, func(raw json.RawMessage) error {
		var head struct{ ID, Status string }
		if err := json.Unmarshal(raw, &head); err != nil {
			return fmt.Errorf("decode Stripe invoice list entry: %w", err)
		}
		if head.Status == "draft" {
			return nil
		}
		bill, err := p.hydrateBill(ctx, raw, nil)
		if err != nil {
			return err
		}
		if bill.SubscriptionID != subscriptionID {
			return fmt.Errorf("Stripe invoice %s belongs to a different subscription", bill.ID)
		}
		return visit(bill)
	})
}

// ReadBill retrieves the named invoice and exhausts both nested lists. Its
// transaction identities come from actual provider payment objects, not the
// invoice id, paid flag or retry counter.
func (p *HTTPStripeLivenessProber) ReadBill(ctx context.Context, invoiceID string) (StripeBill, error) {
	return p.readBillWithCharges(ctx, invoiceID, nil)
}

func (p *HTTPStripeLivenessProber) readBillWithCharges(ctx context.Context, invoiceID string, charges *stripeChargeIndex) (StripeBill, error) {
	if strings.TrimSpace(invoiceID) == "" {
		return StripeBill{}, fmt.Errorf("Stripe invoice ID is required")
	}
	expand := url.Values{
		"expand[]": {
			"amount_paid_off_stripe",
			"payments",
			"payments.data.payment.payment_intent",
			"payments.data.payment.charge",
		},
	}
	raw, err := p.billGet(ctx, "/v1/invoices/"+url.PathEscape(invoiceID), expand)
	if err != nil {
		return StripeBill{}, err
	}
	bill, err := p.hydrateBill(ctx, raw, charges)
	if err != nil {
		return bill, err
	}
	if bill.ID != invoiceID {
		return bill, fmt.Errorf("Stripe returned a different invoice identity")
	}
	return bill, nil
}

// findInvoiceIDForPayment looks up the Stripe invoice settled by
// paymentIntentID (preferred) or chargeID via GET /v1/invoice_payments.
// Returns "" when the payment did not settle any Stripe invoice.
func (p *HTTPStripeLivenessProber) findInvoiceIDForPayment(ctx context.Context, chargeID, paymentIntentID string) (string, error) {
	query := url.Values{"limit": {"10"}}
	switch {
	case strings.TrimSpace(paymentIntentID) != "":
		query.Set("payment[type]", "payment_intent")
		query.Set("payment[payment_intent]", strings.TrimSpace(paymentIntentID))
	case strings.TrimSpace(chargeID) != "":
		query.Set("payment[type]", "charge")
		query.Set("payment[charge]", strings.TrimSpace(chargeID))
	default:
		return "", nil
	}
	body, err := p.billGetWithLimit(ctx, "/v1/invoice_payments", query, stripeapi.MaxListResponseBytes)
	if err != nil {
		return "", err
	}
	var page stripeBillList
	if err := json.Unmarshal(body, &page); err != nil {
		return "", fmt.Errorf("decode Stripe invoice_payments lookup: %w", err)
	}
	for _, raw := range page.Data {
		var item struct {
			Status  string          `json:"status"`
			Invoice json.RawMessage `json:"invoice"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			continue
		}
		if item.Status == "paid" {
			if id := stripeObjectID(item.Invoice); id != "" {
				return id, nil
			}
		}
	}
	return "", nil
}

// hydrateBill decodes one finalized Stripe invoice object (from a list page,
// expanded subscription.latest_invoice, or direct GET), paging nested lines or
// payments only when absent or truncated, and verifying payments against
// charges in O(1) before falling back to targeted GETs.
func (p *HTTPStripeLivenessProber) hydrateBill(ctx context.Context, raw json.RawMessage, charges *stripeChargeIndex) (StripeBill, error) {
	bill, env, err := parseStripeBill(raw)
	if err != nil {
		return bill, err
	}
	if bill.Status == "draft" {
		return bill, fmt.Errorf("Stripe invoice %s is not finalized", bill.ID)
	}
	appendLine := func(raw json.RawMessage) error {
		line, err := parseStripeBillLine(raw)
		if err != nil {
			return err
		}
		bill.Lines = append(bill.Lines, line)
		return nil
	}
	if env.Lines == nil || env.Lines.HasMore {
		err = p.visitBillList(ctx, "/v1/invoices/"+url.PathEscape(bill.ID)+"/lines", nil, appendLine)
	} else {
		for _, line := range env.Lines.Data {
			if err = appendLine(line); err != nil {
				break
			}
		}
	}
	if err != nil {
		return bill, err
	}
	appendPayment := func(raw json.RawMessage) error {
		payment, err := p.hydrateBillPayment(ctx, bill.ID, raw, charges)
		if err != nil {
			return err
		}
		bill.Payments = append(bill.Payments, payment)
		return nil
	}
	if env.Payments == nil || env.Payments.HasMore {
		err = p.visitBillList(ctx, "/v1/invoice_payments", url.Values{"invoice": {bill.ID}}, appendPayment)
	} else {
		for _, payment := range env.Payments.Data {
			if err = appendPayment(payment); err != nil {
				break
			}
		}
	}
	return bill, err
}

func parseStripeBillLine(raw json.RawMessage) (StripeBillLine, error) {
	var line struct {
		ID               string          `json:"id"`
		Description      string          `json:"description"`
		Quantity         *int            `json:"quantity"`
		Amount           int64           `json:"amount"`
		Price            json.RawMessage `json:"price"`
		SubscriptionItem json.RawMessage `json:"subscription_item"`
		Parent           struct {
			SubscriptionItemDetails struct {
				SubscriptionItem json.RawMessage `json:"subscription_item"`
			} `json:"subscription_item_details"`
		} `json:"parent"`
		Pricing struct {
			PriceDetails struct {
				Price json.RawMessage `json:"price"`
			} `json:"price_details"`
		} `json:"pricing"`
		Period struct{ Start, End int64 } `json:"period"`
	}
	if err := json.Unmarshal(raw, &line); err != nil {
		return StripeBillLine{}, fmt.Errorf("decode Stripe invoice line: %w", err)
	}
	priceID := stripeObjectID(line.Pricing.PriceDetails.Price)
	if priceID == "" {
		priceID = stripeObjectID(line.Price)
	}
	subItemID := stripeObjectID(line.Parent.SubscriptionItemDetails.SubscriptionItem)
	if subItemID == "" {
		subItemID = stripeObjectID(line.SubscriptionItem)
	}
	if line.ID == "" {
		return StripeBillLine{}, fmt.Errorf("Stripe invoice line has no identity")
	}
	if line.Quantity != nil && *line.Quantity <= 0 {
		return StripeBillLine{}, fmt.Errorf("Stripe invoice line %s has invalid quantity", line.ID)
	}
	return StripeBillLine{ID: line.ID, PriceID: priceID, SubscriptionItemID: subItemID, Description: line.Description, Quantity: line.Quantity, Amount: line.Amount,
		PeriodStart: stripeBillTime(line.Period.Start), PeriodEnd: stripeBillTime(line.Period.End), Raw: raw}, nil
}

func (p *HTTPStripeLivenessProber) hydrateBillPayment(ctx context.Context, invoiceID string, raw json.RawMessage, charges *stripeChargeIndex) (StripeBillPayment, error) {
	var env struct {
		ID, Status, Currency string
		Invoice              json.RawMessage `json:"invoice"`
		AmountPaid           *int64          `json:"amount_paid"`
		Payment              struct {
			Type   string          `json:"type"`
			Charge json.RawMessage `json:"charge"`
			Intent json.RawMessage `json:"payment_intent"`
		} `json:"payment"`
		Transitions struct {
			PaidAt int64 `json:"paid_at"`
		} `json:"status_transitions"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return StripeBillPayment{}, fmt.Errorf("decode Stripe invoice payment: %w", err)
	}
	r := StripeBillPayment{ID: env.ID, Status: env.Status, Currency: strings.ToUpper(env.Currency), Kind: env.Payment.Type, PaidAt: stripeBillTime(env.Transitions.PaidAt)}
	if env.ID == "" || stripeObjectID(env.Invoice) != invoiceID {
		return r, fmt.Errorf("Stripe invoice payment identity mismatch")
	}
	if env.Status != "paid" {
		return r, nil
	}
	if env.AmountPaid == nil || *env.AmountPaid <= 0 {
		return r, fmt.Errorf("paid Stripe invoice payment %s has no positive amount", env.ID)
	}
	r.Amount = *env.AmountPaid
	r.ChargeID, r.PaymentIntentID = stripeObjectID(env.Payment.Charge), stripeObjectID(env.Payment.Intent)

	var expandedCharge json.RawMessage
	switch env.Payment.Type {
	case "payment_record":
		return r, nil // separately verified by invoice amount_paid_off_stripe
	case "payment_intent":
		if r.PaymentIntentID == "" {
			return r, fmt.Errorf("Stripe invoice payment lacks PaymentIntent")
		}
		if isJSONObject(env.Payment.Intent) {
			chargeID, latestChargeRaw, err := verifyBillPaymentIntent(env.Payment.Intent, r)
			if err != nil {
				return r, err
			}
			r.ChargeID = chargeID
			if isJSONObject(latestChargeRaw) {
				expandedCharge = latestChargeRaw
			}
		} else if c, ok := charges.lookupPaymentIntentCharge(r.PaymentIntentID, r.Currency, r.Amount); ok {
			r.ChargeID = c.ID
			r.PaymentMethodRef = c.PaymentMethod
			r.CardBrand, r.CardLast4 = c.CardBrand, c.CardLast4
			return r, nil
		} else {
			body, err := p.billGet(ctx, "/v1/payment_intents/"+url.PathEscape(r.PaymentIntentID), url.Values{"expand[]": {"latest_charge"}})
			if err != nil {
				return r, err
			}
			chargeID, latestChargeRaw, err := verifyBillPaymentIntent(body, r)
			if err != nil {
				return r, err
			}
			r.ChargeID = chargeID
			if isJSONObject(latestChargeRaw) {
				expandedCharge = latestChargeRaw
			}
		}
	case "charge":
		if isJSONObject(env.Payment.Charge) {
			expandedCharge = env.Payment.Charge
		}
	default:
		return r, fmt.Errorf("Stripe invoice payment %s has unsupported source %q", r.ID, env.Payment.Type)
	}
	if r.ChargeID == "" {
		return r, fmt.Errorf("Stripe invoice payment %s has no verified Charge", r.ID)
	}
	if len(expandedCharge) > 0 {
		verified, err := verifyBillCharge(expandedCharge, r)
		if err != nil {
			return r, err
		}
		r.PaymentMethodRef, r.CardBrand, r.CardLast4 = verified.PaymentMethodRef, verified.CardBrand, verified.CardLast4
		return r, nil
	}
	if c, ok := charges.lookupCharge(r.ChargeID, r.PaymentIntentID, r.Currency, r.Amount); ok {
		r.PaymentMethodRef = c.PaymentMethod
		r.CardBrand, r.CardLast4 = c.CardBrand, c.CardLast4
		return r, nil
	}
	body, err := p.billGet(ctx, "/v1/charges/"+url.PathEscape(r.ChargeID), nil)
	if err != nil {
		return r, err
	}
	verified, err := verifyBillCharge(body, r)
	if err != nil {
		return r, err
	}
	r.PaymentMethodRef, r.CardBrand, r.CardLast4 = verified.PaymentMethodRef, verified.CardBrand, verified.CardLast4
	return r, nil
}

func verifyBillPaymentIntent(body []byte, r StripeBillPayment) (string, json.RawMessage, error) {
	var intent struct {
		ID, Status, Currency string
		AmountReceived       int64           `json:"amount_received"`
		LatestCharge         json.RawMessage `json:"latest_charge"`
	}
	if err := json.Unmarshal(body, &intent); err != nil {
		return "", nil, fmt.Errorf("decode Stripe invoice PaymentIntent: %w", err)
	}
	if intent.ID != r.PaymentIntentID || intent.Status != "succeeded" || !strings.EqualFold(intent.Currency, r.Currency) || intent.AmountReceived != r.Amount {
		return "", nil, fmt.Errorf("Stripe invoice payment %s cannot be represented as one complete money movement", r.ID)
	}
	return stripeObjectID(intent.LatestCharge), intent.LatestCharge, nil
}

type verifiedBillCharge struct {
	PaymentMethodRef     string
	CardBrand, CardLast4 string
}

func verifyBillCharge(body []byte, r StripeBillPayment) (verifiedBillCharge, error) {
	var charge struct {
		ID, Status, Currency string
		Captured, Paid       bool
		Amount               int64           `json:"amount"`
		AmountCaptured       int64           `json:"amount_captured"`
		Intent               json.RawMessage `json:"payment_intent"`
		PaymentMethod        string          `json:"payment_method"`
		PaymentMethodDetails struct {
			Card payments.StripeCardDetails `json:"card"`
		} `json:"payment_method_details"`
	}
	if err := json.Unmarshal(body, &charge); err != nil {
		return verifiedBillCharge{}, fmt.Errorf("decode Stripe invoice Charge: %w", err)
	}
	if charge.ID != r.ChargeID || charge.Status != "succeeded" || !charge.Paid || !charge.Captured || !strings.EqualFold(charge.Currency, r.Currency) || charge.AmountCaptured != r.Amount {
		return verifiedBillCharge{}, fmt.Errorf("Stripe invoice payment %s does not match a captured Charge", r.ID)
	}
	if r.PaymentIntentID != "" && stripeObjectID(charge.Intent) != r.PaymentIntentID {
		return verifiedBillCharge{}, fmt.Errorf("Stripe invoice payment %s Charge belongs to another PaymentIntent", r.ID)
	}
	out := verifiedBillCharge{PaymentMethodRef: strings.TrimSpace(charge.PaymentMethod)}
	if card := payments.NormalizeStripeCard(charge.PaymentMethodDetails.Card); card != nil {
		out.CardBrand, out.CardLast4 = card.Brand, card.Last4
	}
	return out, nil
}

func (p *HTTPStripeLivenessProber) visitBillList(ctx context.Context, path string, query url.Values, visit func(json.RawMessage) error) error {
	if query == nil {
		query = url.Values{}
	}
	query.Set("limit", "100")
	previous := ""
	for {
		body, err := p.billGetWithLimit(ctx, path, query, stripeapi.MaxListResponseBytes)
		if err != nil {
			return err
		}
		var page stripeBillList
		if err := json.Unmarshal(body, &page); err != nil {
			return fmt.Errorf("decode Stripe invoice list: %w", err)
		}
		for _, raw := range page.Data {
			if err := visit(raw); err != nil {
				return err
			}
		}
		if !page.HasMore {
			return nil
		}
		if len(page.Data) == 0 {
			return fmt.Errorf("Stripe invoice list is incomplete")
		}
		next := stripeObjectID(page.Data[len(page.Data)-1])
		if next == "" || next == previous {
			return fmt.Errorf("Stripe invoice list cursor did not advance")
		}
		previous = next
		query.Set("starting_after", next)
	}
}

func (p *HTTPStripeLivenessProber) billGet(ctx context.Context, path string, query url.Values) ([]byte, error) {
	return p.billGetWithLimit(ctx, path, query, stripeapi.MaxResponseBytes)
}

// billTransportError marks a network or transport-level failure during an
// invoice GET (distinct from a permanent HTTP 4xx refusal or ErrResponseTooLarge)
// so bulk fetch aborts and retries instead of recording a per-invoice finding.
type billTransportError struct{ err error }

func (e *billTransportError) Error() string { return e.err.Error() }
func (e *billTransportError) Unwrap() error { return e.err }

func (p *HTTPStripeLivenessProber) billGetWithLimit(ctx context.Context, path string, query url.Values, limit int64) ([]byte, error) {
	if strings.TrimSpace(p.SecretKey) == "" {
		return nil, fmt.Errorf("Stripe secret key is required")
	}
	if len(query) != 0 {
		path += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stripeapi.APIBase+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.SecretKey)
	resp, err := p.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("read Stripe billing evidence: %w", &billTransportError{err: err})
	}
	defer resp.Body.Close()
	body, err := stripeapi.ReadBody(resp.Body, limit)
	if err != nil {
		if errors.Is(err, stripeapi.ErrResponseTooLarge) {
			return nil, fmt.Errorf("read Stripe billing response: %w", err)
		}
		return nil, fmt.Errorf("read Stripe billing response: %w", &billTransportError{err: err})
	}
	if resp.StatusCode == http.StatusRequestTimeout || retry.IsTransientStatus(resp.StatusCode) {
		return nil, fmt.Errorf("read Stripe billing evidence: HTTP %d: %w", resp.StatusCode, retry.ErrUnavailable)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("read Stripe billing evidence: HTTP %d: %w: %s", resp.StatusCode, rails.ErrKeyRefused, ParseStripeAPIError(body))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read Stripe billing evidence: HTTP %d", resp.StatusCode)
	}
	return body, nil
}
