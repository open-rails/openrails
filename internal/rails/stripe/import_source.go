package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// NewImportSource builds a write-blocked Stripe PSP import source for target.
func (r *Rail) NewImportSource(ctx context.Context, target rails.PSPTarget, _ rails.ImportSourceOptions) (rails.ImportSource, error) {
	key, err := r.pspSecret(ctx, target, "secret_key")
	if err != nil {
		return nil, fmt.Errorf("secret secret_key: %w", err)
	}
	fetcher := NewFetcher(key)
	fetcher.HTTPClient = r.stripeClients().ReadOnlyClient(30 * time.Second)
	return &importSource{fetcher: fetcher}, nil
}

// RequiresPlausibleRoster reports false for Stripe.
func (r *Rail) RequiresPlausibleRoster() bool { return false }

// IsCredentialsRejected reports whether err is a Stripe 401/403 API error.
func (r *Rail) IsCredentialsRejected(err error) bool {
	var stripeErr *APIError
	return errors.As(err, &stripeErr) && (stripeErr.Status == 401 || stripeErr.Status == 403)
}

// importSource reads a Stripe account: customers with their cards,
// subscriptions in every status, charges and refunds with the invoices they
// paid. Every request goes through the write-blocked stripeapi client.
type importSource struct {
	fetcher *Fetcher
	// billOf is each paid charge's invoice, accumulated across windows.
	billOf map[string]StripeBill
	// seenInvoices deduplicates invoices across overlapping window lookbacks.
	seenInvoices map[string]bool
}

type stripeCustomerJSON struct {
	ID              string            `json:"id"`
	Email           string            `json:"email"`
	Name            string            `json:"name"`
	Created         int64             `json:"created"`
	Metadata        map[string]string `json:"metadata"`
	InvoiceSettings struct {
		DefaultPaymentMethod json.RawMessage `json:"default_payment_method"`
	} `json:"invoice_settings"`
}

type stripeCardJSON struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Card struct {
		Brand    string `json:"brand"`
		Last4    string `json:"last4"`
		ExpMonth int    `json:"exp_month"`
		ExpYear  int    `json:"exp_year"`
	} `json:"card"`
}

type stripeSubscriptionExtra struct {
	Status              string `json:"status"`
	StartDate           int64  `json:"start_date"`
	CanceledAt          int64  `json:"canceled_at"`
	EndedAt             int64  `json:"ended_at"`
	CancellationDetails struct {
		Reason string `json:"reason"`
	} `json:"cancellation_details"`
	Metadata             map[string]string `json:"metadata"`
	DefaultPaymentMethod json.RawMessage   `json:"default_payment_method"`
	Items                struct {
		Data []struct {
			Price json.RawMessage `json:"price"`
		} `json:"data"`
	} `json:"items"`
}

// stripeRef reads an expandable field: an id, or an object with one.
func stripeRef(raw json.RawMessage) string {
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return id
	}
	var obj struct{ ID string }
	_ = json.Unmarshal(raw, &obj)
	return obj.ID
}

func stripeTime(unix int64) *time.Time {
	if unix <= 0 {
		return nil
	}
	t := time.Unix(unix, 0).UTC()
	return &t
}

func (s *importSource) Roster(ctx context.Context) ([]rails.ImportRecord, error) {
	ctx = stripeapi.Bulk(ctx)
	customers, err := s.fetcher.StripeList(ctx, "/v1/customers", time.Time{}, time.Time{}, "", url.Values{
		"expand[]": {"data.invoice_settings.default_payment_method"},
	})
	if err != nil {
		return nil, fmt.Errorf("stripe customers: %w", err)
	}
	subs, raws, err := s.fetcher.StripeRoster(ctx)
	if err != nil {
		return nil, fmt.Errorf("stripe subscriptions: %w", err)
	}
	pmCache := map[string]json.RawMessage{}
	loadPM := func(pmID string) (json.RawMessage, error) {
		pmID = strings.TrimSpace(pmID)
		if pmID == "" {
			return nil, nil
		}
		if cached, ok := pmCache[pmID]; ok {
			return cached, nil
		}
		raw, found, err := s.fetcher.StripeGet(ctx, "/v1/payment_methods/"+url.PathEscape(pmID))
		if err != nil {
			return nil, err
		}
		if !found {
			pmCache[pmID] = nil
			return nil, nil
		}
		pmCache[pmID] = raw
		return raw, nil
	}
	resolvePM := func(raw json.RawMessage) (json.RawMessage, error) {
		if isJSONObject(raw) {
			return raw, nil
		}
		if id := stripeRef(raw); id != "" {
			return loadPM(id)
		}
		return nil, nil
	}

	subCardsByCustomer := make(map[string][]json.RawMessage, len(subs))
	subRecords := make([]rails.ImportRecord, 0, len(subs))
	for i, sub := range subs {
		rec, err := stripeSubscription(sub, raws[i])
		if err != nil {
			return nil, err
		}
		subRecords = append(subRecords, rec)
		var subPM struct {
			DefaultPaymentMethod json.RawMessage `json:"default_payment_method"`
		}
		if json.Unmarshal(raws[i], &subPM) == nil && sub.CustomerID != "" {
			pmRaw, err := resolvePM(subPM.DefaultPaymentMethod)
			if err != nil {
				return nil, fmt.Errorf("stripe payment method of %s: %w", sub.RailSubscriptionID, err)
			}
			if len(pmRaw) > 0 {
				subCardsByCustomer[sub.CustomerID] = append(subCardsByCustomer[sub.CustomerID], pmRaw)
			}
		}
	}
	out := make([]rails.ImportRecord, 0, len(customers)+len(subRecords))
	for _, raw := range customers {
		var c stripeCustomerJSON
		if err := json.Unmarshal(raw, &c); err != nil || c.ID == "" {
			return nil, fmt.Errorf("stripe customer is unreadable")
		}
		var cards []json.RawMessage
		if pmRaw, err := resolvePM(c.InvoiceSettings.DefaultPaymentMethod); err != nil {
			return nil, fmt.Errorf("stripe payment method of %s: %w", c.ID, err)
		} else if len(pmRaw) > 0 {
			cards = append(cards, pmRaw)
		}
		cards = append(cards, subCardsByCustomer[c.ID]...)
		// Fall back to /v1/payment_methods only when neither the customer nor
		// any of their subscriptions named a card (e.g. SetupIntent-attached
		// cards without a default_payment_method).
		if len(parseStripeCards(cards)) == 0 {
			fallback, err := s.fetcher.StripeList(ctx, "/v1/payment_methods", time.Time{}, time.Time{}, c.ID, url.Values{"type": {"card"}})
			if err != nil {
				return nil, fmt.Errorf("stripe cards of %s: %w", c.ID, err)
			}
			cards = append(cards, fallback...)
		}
		out = append(out, stripeCustomer(c, cards))
	}
	out = append(out, subRecords...)
	return out, nil
}

func parseStripeCards(cards []json.RawMessage) []stripeCardJSON {
	seen := make(map[string]bool, len(cards))
	var parsed []stripeCardJSON
	for _, raw := range cards {
		var pm stripeCardJSON
		if json.Unmarshal(raw, &pm) != nil || pm.ID == "" || seen[pm.ID] {
			continue
		}
		if pm.Type != "" && pm.Type != "card" && pm.Card.Last4 == "" {
			continue
		}
		seen[pm.ID] = true
		parsed = append(parsed, pm)
	}
	return parsed
}

func stripeCustomer(c stripeCustomerJSON, cards []json.RawMessage) rails.ImportRecord {
	f := rails.ImportFacts{}
	f.Add(pspimport.FactCustomerRef, c.ID)
	f.Add(pspimport.FactEmail, c.Email)
	f.Add(pspimport.FactName, c.Name)
	for k, v := range c.Metadata {
		if name := "metadata." + strings.TrimSpace(k); pspimport.ValidFactName(name) {
			f.Add(name, v)
		}
	}
	primary := stripeRef(c.InvoiceSettings.DefaultPaymentMethod)
	parsed := parseStripeCards(cards)
	var data pspimport.CustomerData
	for _, pm := range parsed {
		data.Cards = append(data.Cards, pspimport.CardData{
			MethodRef: pm.ID,
			Primary:   pm.ID == primary || primary == "" && len(parsed) == 1,
			Brand:     strings.ToLower(pm.Card.Brand),
			Last4:     pm.Card.Last4,
			ExpMonth:  pm.Card.ExpMonth,
			ExpYear:   pm.Card.ExpYear,
		})
		remote := reconcile.RemotePaymentMethod{RailCustomerRef: c.ID, RailMethodRef: pm.ID, CardLast4: pm.Card.Last4, Email: c.Email}
		if pm.Card.ExpMonth > 0 && pm.Card.ExpYear > 0 {
			remote.CardExpiry = fmt.Sprintf("%02d%02d", pm.Card.ExpMonth, pm.Card.ExpYear%100)
		}
		data.Remote = append(data.Remote, remote)
	}
	rec := rails.ImportRecord{Kind: billing.PSPImportCustomer, Ref: c.ID, Facts: f, Data: data}
	if t := stripeTime(c.Created); t != nil {
		rec.OccurredAt = *t
	}
	return rec
}

func stripeSubscription(sub reconcile.RemoteSubscription, raw json.RawMessage) (rails.ImportRecord, error) {
	var x stripeSubscriptionExtra
	if err := json.Unmarshal(raw, &x); err != nil {
		return rails.ImportRecord{}, fmt.Errorf("stripe subscription %s is unreadable", sub.RailSubscriptionID)
	}
	f := rails.ImportFacts{}
	f.Add(pspimport.FactSubscriptionRef, sub.RailSubscriptionID)
	f.Add(pspimport.FactCustomerRef, sub.CustomerID)
	f.Add(pspimport.FactPlan, sub.PlanID)
	for k, v := range x.Metadata {
		if name := "metadata." + strings.TrimSpace(k); pspimport.ValidFactName(name) {
			f.Add(name, v)
		}
	}
	remote := sub
	remote.Raw = nil
	data := pspimport.SubscriptionData{
		Plan:          sub.PlanID,
		Items:         sub.Items,
		Currency:      sub.Currency,
		NextBillingAt: sub.NextBillingAt,
		MethodRef:     stripeRef(x.DefaultPaymentMethod),
		Evidence:      raw,
		Remote:        &remote,
	}
	if t := stripeTime(x.StartDate); t != nil {
		data.StartedAt = *t
	} else {
		data.StartedAt = sub.CreatedAt
	}
	remote.CreatedAt = data.StartedAt
	native, err := moneyutil.RailMinorToNative(sub.Currency, moneyutil.Cents(sub.AmountCents))
	if err != nil {
		return rails.ImportRecord{}, fmt.Errorf("stripe subscription %s amount: %w", sub.RailSubscriptionID, err)
	}
	data.Amount = native
	if len(x.Items.Data) > 0 {
		if price, err := providercatalog.StripePrice(x.Items.Data[0].Price); err == nil {
			data.IntervalHours, data.IntervalMonths = price.IntervalHours, price.IntervalMonths
			if stated := price.Stated(); stated.Ref == sub.PlanID {
				data.PlanTerms = &stated
			}
		}
	}
	switch x.Status {
	case "canceled":
		// Service ended at ended_at; canceled_at is when the cancel was made.
		data.Ended, data.EndedAt, data.CanceledAt = true, stripeTime(x.EndedAt), stripeTime(x.CanceledAt)
		if data.EndedAt == nil {
			data.EndedAt = data.CanceledAt
		}
		data.EndKind = stripeEndKind(x.Status, x.CancellationDetails.Reason)
	case "incomplete_expired":
		// Its first payment never completed: it served nothing.
		data.Ended, data.CanceledAt, data.EndKind = true, stripeTime(x.CanceledAt), stripeEndKind(x.Status, x.CancellationDetails.Reason)
	case "unpaid":
		// Stripe states no end: its last paid invoice does (the lander's).
		data.Ended, data.EndKind = true, "payment_failed"
	}
	// A paused subscription is not ended: a payment method resumes it. It
	// lands live until Stripe says otherwise.
	return rails.ImportRecord{
		Kind:        billing.PSPImportSubscription,
		Ref:         sub.RailSubscriptionID,
		CustomerRef: sub.CustomerID,
		OccurredAt:  data.StartedAt,
		Facts:       f,
		Data:        data,
	}, nil
}

// stripeEndKind is why an ended subscription ended, as Stripe states it: its
// first payment never completed or a payment failed, a payment was disputed,
// or someone asked; "" when it states no reason (an old subscription).
func stripeEndKind(status, reason string) string {
	switch {
	case status == "incomplete_expired" || reason == "payment_failed":
		return "payment_failed"
	case reason == "payment_disputed":
		return "chargeback"
	case reason == "cancellation_requested":
		return "user_canceled"
	}
	return ""
}

func (s *importSource) History(ctx context.Context, since, until time.Time, _ bool) ([]rails.ImportRecord, error) {
	ctx = stripeapi.Bulk(ctx)
	charges, err := s.fetcher.StripeList(ctx, "/v1/charges", since, until, "", nil)
	if err != nil {
		return nil, fmt.Errorf("stripe charges: %w", err)
	}
	refunds, err := s.fetcher.StripeList(ctx, "/v1/refunds", since, until, "", nil)
	if err != nil {
		return nil, fmt.Errorf("stripe refunds: %w", err)
	}
	chargeIdx := newStripeChargeIndex(charges)
	bills := s.fetcher.Bills()
	if err := s.readBillsWindow(ctx, bills, since, until, chargeIdx); err != nil {
		return nil, err
	}
	customerOf := map[string]string{}
	for _, raw := range charges {
		var c struct{ ID, Customer string }
		_ = json.Unmarshal(raw, &c)
		customerOf[c.ID] = c.Customer
	}
	var out []rails.ImportRecord
	for i, t := range Charges(charges, refunds) {
		var typ string
		charge := t.TransactionID
		var refundPI string
		switch t.Type {
		case reconcile.TransactionTypeSale:
			typ = "sale"
		case reconcile.TransactionTypeDecline:
			typ = "decline"
		case reconcile.TransactionTypeRefund:
			typ = "refund"
			var r struct {
				Charge        string          `json:"charge"`
				PaymentIntent json.RawMessage `json:"payment_intent"`
			}
			_ = json.Unmarshal(refunds[i-len(charges)], &r)
			charge = r.Charge
			refundPI = stripeRef(r.PaymentIntent)
		default:
			continue
		}
		if t.OccurredAt.Before(since) || !t.OccurredAt.Before(until) {
			continue // created[lte] is inclusive; windows are half-open
		}
		if typ == "sale" && t.Success {
			if _, ok := s.billOf[charge]; !ok {
				if vc, hasCharge := chargeIdx.byChargeID[charge]; hasCharge {
					if err := s.resolveBillForPayment(ctx, bills, vc.ID, vc.PaymentIntentID, chargeIdx); err != nil {
						return nil, err
					}
				}
			}
		} else if typ == "refund" && charge != "" {
			if _, hasBill := s.billOf[charge]; !hasBill && customerOf[charge] == "" {
				if err := s.resolveCrossWindowRefundCharge(ctx, bills, charge, refundPI, customerOf); err != nil {
					return nil, err
				}
			}
		}
		native, err := moneyutil.RailMinorToNative(t.Currency, moneyutil.Cents(t.AmountCents))
		if err != nil {
			return nil, fmt.Errorf("stripe transaction %s: %w", t.TransactionID, err)
		}
		remote := t
		data := pspimport.TransactionData{
			TransactionID: t.TransactionID,
			Type:          typ,
			Success:       t.Success,
			Amount:        native,
			Currency:      t.Currency,
			OccurredAt:    t.OccurredAt,
			Remote:        &remote,
		}
		rec := rails.ImportRecord{Kind: billing.PSPImportTransaction, Ref: t.TransactionID, CustomerRef: customerOf[charge], OccurredAt: t.OccurredAt}
		if bill, ok := s.billOf[charge]; ok {
			if typ == "sale" {
				paid := bill
				remote.ProviderBill, remote.SubscriptionID = &paid, bill.SubscriptionID
			}
			rec.SubscriptionRef, rec.CustomerRef = bill.SubscriptionID, bill.CustomerID
		}
		rec.Facts = rails.ImportFacts{}
		rec.Facts.Add(pspimport.FactCustomerRef, rec.CustomerRef)
		rec.Facts.Add(pspimport.FactSubscriptionRef, rec.SubscriptionRef)
		rec.Data = data
		out = append(out, rec)
	}
	return out, nil
}

func (s *importSource) Disputes(ctx context.Context, since, until time.Time) ([]json.RawMessage, error) {
	ctx = stripeapi.Bulk(ctx)
	cases, err := s.fetcher.StripeList(ctx, "/v1/disputes", since, until, "", nil)
	if err != nil {
		return nil, fmt.Errorf("stripe disputes: %w", err)
	}
	return cases, nil
}

func (s *importSource) ReadDisputeByID(ctx context.Context, kind billing.DisputeKind, providerRef string) (json.RawMessage, bool, error) {
	return s.fetcher.ReadDisputeByID(ctx, kind, providerRef)
}

// readBillsWindow pages finalized subscription invoices created in
// [since - invoiceDraftLookback, until] in bulk and indexes them by the
// charges that paid them, resolving payments in O(1) from chargeIdx without
// re-fetching the subscription roster.
func (s *importSource) readBillsWindow(ctx context.Context, bills *HTTPStripeLivenessProber, since, until time.Time, chargeIdx *stripeChargeIndex) error {
	if s.billOf == nil {
		s.billOf = map[string]StripeBill{}
	}
	if s.seenInvoices == nil {
		s.seenInvoices = map[string]bool{}
	}
	invoiceSince := since
	if !invoiceSince.IsZero() {
		invoiceSince = invoiceSince.Add(-invoiceDraftLookback)
	}
	invoices, err := s.fetcher.StripeList(ctx, "/v1/invoices", invoiceSince, until, "", url.Values{
		"expand[]": {"data.payments", "data.amount_paid_off_stripe"},
	})
	if err != nil {
		return fmt.Errorf("stripe invoices: %w", err)
	}
	for _, raw := range invoices {
		invID, subID, status, err := stripeInvoiceHeader(raw)
		if err != nil {
			return fmt.Errorf("stripe invoices: %w", err)
		}
		if status == "draft" || subID == "" {
			continue
		}
		if invID != "" {
			if s.seenInvoices[invID] {
				continue
			}
			s.seenInvoices[invID] = true
		}
		bill, err := bills.hydrateBill(ctx, raw, chargeIdx)
		if err != nil {
			return fmt.Errorf("stripe invoices of %s: %w", subID, err)
		}
		for _, p := range bill.Payments {
			if p.ChargeID != "" {
				s.billOf[p.ChargeID] = bill
			}
		}
	}
	return nil
}

func (s *importSource) resolveBillForPayment(ctx context.Context, bills *HTTPStripeLivenessProber, chargeID, paymentIntentID string, chargeIdx *stripeChargeIndex) error {
	invID, err := bills.findInvoiceIDForPayment(ctx, chargeID, paymentIntentID)
	if err != nil {
		return fmt.Errorf("stripe invoice lookup for %s: %w", chargeID, err)
	}
	if invID == "" || s.seenInvoices[invID] {
		return nil
	}
	s.seenInvoices[invID] = true
	bill, err := bills.readBillWithCharges(ctx, invID, chargeIdx)
	if err != nil {
		return fmt.Errorf("stripe invoice %s: %w", invID, err)
	}
	if bill.SubscriptionID == "" {
		return nil
	}
	for _, p := range bill.Payments {
		if p.ChargeID != "" {
			s.billOf[p.ChargeID] = bill
		}
	}
	return nil
}

func (s *importSource) resolveCrossWindowRefundCharge(ctx context.Context, bills *HTTPStripeLivenessProber, chargeID, refundPI string, customerOf map[string]string) error {
	raw, found, err := s.fetcher.StripeGet(ctx, "/v1/charges/"+url.PathEscape(chargeID))
	if err != nil {
		return fmt.Errorf("stripe charge %s: %w", chargeID, err)
	}
	piID := refundPI
	var singleIdx *stripeChargeIndex
	if found && len(raw) > 0 {
		singleIdx = newStripeChargeIndex([]json.RawMessage{raw})
		if vc, ok := singleIdx.byChargeID[chargeID]; ok {
			if vc.Customer != "" {
				customerOf[chargeID] = vc.Customer
			}
			if piID == "" {
				piID = vc.PaymentIntentID
			}
		}
	}
	return s.resolveBillForPayment(ctx, bills, chargeID, piID, singleIdx)
}

var _ rails.DisputeImportSource = (*importSource)(nil)
var _ reconcile.DisputeByIDReader = (*importSource)(nil)
