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
	"github.com/open-rails/openrails/internal/modules/catalog/providercatalog"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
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
	fetcher := reconcile.NewStripeFetcher(key)
	fetcher.HTTPClient = r.deps.StripeClients.ReadOnlyClient(30 * time.Second)
	return &importSource{fetcher: fetcher}, nil
}

// RequiresPlausibleRoster reports false for Stripe.
func (r *Rail) RequiresPlausibleRoster() bool { return false }

// IsCredentialsRejected reports whether err is a Stripe 401/403 API error.
func (r *Rail) IsCredentialsRejected(err error) bool {
	var stripeErr *reconcile.StripeAPIError
	return errors.As(err, &stripeErr) && (stripeErr.Status == 401 || stripeErr.Status == 403)
}

// importSource reads a Stripe account: customers with their cards,
// subscriptions in every status, charges and refunds with the invoices they
// paid. Every request goes through the write-blocked stripeapi client.
type importSource struct {
	fetcher *reconcile.StripeFetcher
	// billOf is each paid charge's invoice, read once per job run.
	billOf map[string]subscriptions.StripeBill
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
	var out []rails.ImportRecord
	customers, err := s.fetcher.StripeList(ctx, "/v1/customers", time.Time{}, time.Time{}, "", nil)
	if err != nil {
		return nil, fmt.Errorf("stripe customers: %w", err)
	}
	for _, raw := range customers {
		var c stripeCustomerJSON
		if err := json.Unmarshal(raw, &c); err != nil || c.ID == "" {
			return nil, fmt.Errorf("stripe customer is unreadable")
		}
		cards, err := s.fetcher.StripeList(ctx, "/v1/payment_methods", time.Time{}, time.Time{}, c.ID, url.Values{"type": {"card"}})
		if err != nil {
			return nil, fmt.Errorf("stripe cards of %s: %w", c.ID, err)
		}
		out = append(out, stripeCustomer(c, cards))
	}
	subs, raws, err := s.fetcher.StripeRoster(ctx)
	if err != nil {
		return nil, fmt.Errorf("stripe subscriptions: %w", err)
	}
	for i, sub := range subs {
		rec, err := stripeSubscription(sub, raws[i])
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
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
	var data pspimport.CustomerData
	for _, raw := range cards {
		var pm stripeCardJSON
		if json.Unmarshal(raw, &pm) != nil || pm.ID == "" {
			continue
		}
		data.Cards = append(data.Cards, pspimport.CardData{
			MethodRef: pm.ID,
			Primary:   pm.ID == primary || primary == "" && len(cards) == 1,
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
	if s.billOf == nil {
		if err := s.readBills(ctx); err != nil {
			return nil, err
		}
	}
	charges, err := s.fetcher.StripeList(ctx, "/v1/charges", since, until, "", nil)
	if err != nil {
		return nil, fmt.Errorf("stripe charges: %w", err)
	}
	refunds, err := s.fetcher.StripeList(ctx, "/v1/refunds", since, until, "", nil)
	if err != nil {
		return nil, fmt.Errorf("stripe refunds: %w", err)
	}
	customerOf := map[string]string{}
	for _, raw := range charges {
		var c struct{ ID, Customer string }
		_ = json.Unmarshal(raw, &c)
		customerOf[c.ID] = c.Customer
	}
	var out []rails.ImportRecord
	for i, t := range reconcile.StripeCharges(charges, refunds) {
		var typ string
		charge := t.TransactionID
		switch t.Type {
		case reconcile.TransactionTypeSale:
			typ = "sale"
		case reconcile.TransactionTypeDecline:
			typ = "decline"
		case reconcile.TransactionTypeRefund:
			typ = "refund"
			var r struct{ Charge string }
			_ = json.Unmarshal(refunds[i-len(charges)], &r)
			charge = r.Charge
		default:
			continue
		}
		if t.OccurredAt.Before(since) || !t.OccurredAt.Before(until) {
			continue // created[lte] is inclusive; windows are half-open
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
				remote.StripeBill, remote.SubscriptionID = &paid, bill.SubscriptionID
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
	cases, err := s.fetcher.StripeList(ctx, "/v1/disputes", since, until, "", nil)
	if err != nil {
		return nil, fmt.Errorf("stripe disputes: %w", err)
	}
	return cases, nil
}

// readBills reads every subscription's invoices and indexes them by the
// charges that paid them.
func (s *importSource) readBills(ctx context.Context) error {
	s.billOf = map[string]subscriptions.StripeBill{}
	subs, _, err := s.fetcher.StripeRoster(ctx)
	if err != nil {
		return fmt.Errorf("stripe subscriptions: %w", err)
	}
	bills := s.fetcher.Bills()
	for _, sub := range subs {
		if err := bills.VisitSubscriptionBills(ctx, sub.RailSubscriptionID, func(bill subscriptions.StripeBill) error {
			for _, p := range bill.Payments {
				if p.ChargeID != "" {
					s.billOf[p.ChargeID] = bill
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("stripe invoices of %s: %w", sub.RailSubscriptionID, err)
		}
	}
	return nil
}

var _ rails.DisputeImportSource = (*importSource)(nil)
