package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/pspimport"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const importPageSize = 100

// NewImportSource builds a read-only NMI PSP import source for target.
func (r *Rail) NewImportSource(ctx context.Context, target rails.PSPTarget, opts rails.ImportSourceOptions) (rails.ImportSource, error) {
	svc := r.merchants()
	clients := r.nmiClients()
	if clients == nil || svc == nil {
		return nil, errors.New("nmi clients are not wired")
	}
	scope, err := r.resolveScope(ctx, target)
	if err != nil {
		return nil, err
	}
	client, err := clients.Client(ctx, svc.Secrets(), target.MerchantID, scope)
	if err != nil {
		return nil, err
	}
	client.ReadOnly = true
	return &importSource{client: client, now: opts.Now}, nil
}

// RequiresPlausibleRoster reports true for NMI.
func (r *Rail) RequiresPlausibleRoster() bool { return true }

// IsCredentialsRejected reports whether err indicates NMI rejected the PSP's credentials.
func (r *Rail) IsCredentialsRejected(err error) bool {
	return errors.Is(err, nmiint.ErrCredentialsRejected)
}

// AdoptionSubscriptionID extracts the provider subscription ID from an NMI
// subscription payload passed to Importer.AdoptNMISubscription.
func (r *Rail) AdoptionSubscriptionID(sub any) (string, error) {
	switch v := sub.(type) {
	case nmiint.V5Subscription:
		return v.ID, nil
	case *nmiint.V5Subscription:
		if v == nil {
			return "", errors.New("nmi subscription is nil")
		}
		return v.ID, nil
	case string:
		return v, nil
	default:
		return "", fmt.Errorf("nmi: unsupported adoption subscription type %T", sub)
	}
}

// importSource reads an NMI gateway: v5 customers (vault ids, billing and
// shipping ids, emails, cards), v5 subscriptions joined with the recurring
// report (order ids, emails) and the transaction report.
type importSource struct {
	client *nmiint.NMIClient
	// now is when the roster is read: a schedule billing before it is past due.
	now func() time.Time
}

func (s *importSource) Roster(ctx context.Context) ([]rails.ImportRecord, error) {
	ctx = nmiint.Bulk(ctx)
	var out []rails.ImportRecord
	now := time.Now().UTC() //openrails:clock default when no clock is supplied
	if s.now != nil {
		now = s.now()
	}
	cursor, seen := "", map[string]bool{}
	for {
		page, err := s.client.ListCustomersPage(ctx, cursor, importPageSize, "")
		if err != nil {
			return nil, fmt.Errorf("nmi customers: %w", err)
		}
		for _, c := range page.Customers {
			rec, err := nmiCustomer(c)
			if err != nil {
				return nil, err
			}
			out = append(out, rec)
		}
		if !page.HasMore {
			break
		}
		next := string(page.NextCursor)
		if seen[next] {
			return nil, fmt.Errorf("nmi customers: pagination repeated cursor %s", next)
		}
		seen[next], cursor = true, next
	}
	var subs []nmiint.V5Subscription
	var subIDs []string
	cursor, seen = "", map[string]bool{}
	for {
		page, err := s.client.ListSubscriptionsPage(ctx, cursor, importPageSize)
		if err != nil {
			return nil, fmt.Errorf("nmi subscriptions: %w", err)
		}
		for _, sub := range page.Subscriptions {
			subs = append(subs, sub)
			if id := strings.TrimSpace(sub.ID); id != "" {
				subIDs = append(subIDs, id)
			}
		}
		if !page.HasMore {
			break
		}
		next := string(page.NextCursor)
		if seen[next] {
			return nil, fmt.Errorf("nmi subscriptions: pagination repeated cursor %s", next)
		}
		seen[next], cursor = true, next
	}
	// Enrich live subscriptions with orderid/ponumber/email/name from
	// report_type=recurring in bounded chunks rather than an unbounded full
	// recurring report dump.
	rows := make(map[string]nmiint.RecurringReportRow, len(subIDs))
	for i := 0; i < len(subIDs); i += nmiint.MaxQueryIDs {
		chunk := subIDs[i:min(i+nmiint.MaxQueryIDs, len(subIDs))]
		schedules, err := s.client.ReadSchedules(ctx, chunk)
		if err != nil {
			return nil, fmt.Errorf("nmi recurring report: %w", err)
		}
		for id, rec := range schedules {
			rows[id] = nmiint.RecurringReportRow{
				SubscriptionID: rec.SubscriptionID,
				OrderID:        rec.OrderID,
				PONumber:       rec.PONumber,
				Email:          rec.Email,
				FirstName:      rec.FirstName,
				LastName:       rec.LastName,
				PlanID:         rec.PlanID,
			}
		}
	}
	for _, sub := range subs {
		rec, err := s.subscription(sub, rows[strings.TrimSpace(sub.ID)], now)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func nmiCustomer(c nmiint.V5Customer) (rails.ImportRecord, error) {
	f := rails.ImportFacts{}
	ref := strings.TrimSpace(c.ID)
	f.Add(pspimport.FactCustomerRef, ref)
	var data pspimport.CustomerData
	primary := c.PrimaryBilling()
	for i := range c.Billing {
		b := &c.Billing[i]
		f.Add(pspimport.FactBillingID, b.ID)
		f.Add(pspimport.FactEmail, b.Email)
		f.Add(pspimport.FactName, fullName(b.FirstName, b.LastName))
		card := pspimport.CardData{MethodRef: strings.TrimSpace(b.ID), Primary: b == primary, Last4: last4(b.PaymentDetails.CardNumber)}
		card.Brand = strings.ToLower(strings.TrimSpace(b.PaymentDetails.CardType))
		if card.Brand == "" {
			card.Brand = nmiint.CardBrandFromMaskedPAN(b.PaymentDetails.CardNumber)
		}
		card.ExpMonth, card.ExpYear = cardExpiry(b.PaymentDetails.CardExp)
		data.Cards = append(data.Cards, card)
	}
	for _, sh := range c.Shipping {
		f.Add(pspimport.FactShippingID, sh.ID)
		f.Add(pspimport.FactEmail, sh.Email)
		f.Add(pspimport.FactName, fullName(sh.FirstName, sh.LastName))
	}
	for k, v := range c.MerchantDefinedFields {
		if name := "mdf." + strings.TrimSpace(k); pspimport.ValidFactName(name) {
			f.Add(name, v)
		}
	}
	remote, err := RemotePaymentMethods(c)
	if err != nil {
		return rails.ImportRecord{}, err
	}
	data.Remote = remote
	return rails.ImportRecord{Kind: billing.PSPImportCustomer, Ref: ref, OccurredAt: nmiTime(c.Created), Facts: f, Data: data}, nil
}

func (s *importSource) subscription(sub nmiint.V5Subscription, row nmiint.RecurringReportRow, now time.Time) (rails.ImportRecord, error) {
	ref := strings.TrimSpace(sub.ID)
	vault := strings.TrimSpace(sub.CustomerVaultID)
	f := rails.ImportFacts{}
	f.Add(pspimport.FactSubscriptionRef, ref)
	f.Add(pspimport.FactCustomerRef, vault)
	f.Add(pspimport.FactOrderID, row.OrderID, row.PONumber)
	f.Add(pspimport.FactEmail, row.Email)
	f.Add(pspimport.FactName, fullName(row.FirstName, row.LastName))
	// NMI names no currency: the subscription's price denominates its amount.
	data := pspimport.SubscriptionData{Decimal: sub.DeclaredAmount(), StartedAt: nmiTime(sub.StartDate)}
	if data.Decimal == "" {
		return rails.ImportRecord{}, fmt.Errorf("nmi subscription %s states no amount", ref)
	}
	if sub.Plan != nil {
		if plan := NMIPlan(*sub.Plan); plan.Ref != "" {
			data.PlanTerms = &plan
		}
		data.Plan = strings.TrimSpace(sub.Plan.ID)
		days, _ := strconv.Atoi(strings.TrimSpace(sub.Plan.DayFrequency))
		data.IntervalHours = days * 24
		data.IntervalMonths, _ = strconv.Atoi(strings.TrimSpace(sub.Plan.MonthFrequency))
	}
	f.Add(pspimport.FactPlan, data.Plan)
	// A paused schedule is not ended: NMI may resume it. It lands live,
	// paid through its next billing date, and a read of NMI decides it.
	if next := nmiTime(sub.NextBillingDate); !next.IsZero() {
		data.NextBillingAt = &next
	}
	data.Evidence, _ = json.Marshal(map[string]any{"source": "nmi_psp_import", "subscription": sub, "recurring": row})
	remote, err := RemoteSubscription(sub, now)
	if err != nil {
		return rails.ImportRecord{}, err
	}
	remote.Email, remote.Raw = strings.TrimSpace(row.Email), nil
	data.Remote = &remote
	return rails.ImportRecord{Kind: billing.PSPImportSubscription, Ref: ref, CustomerRef: vault, OccurredAt: data.StartedAt, Facts: f, Data: data}, nil
}

// History reads the transactions NMI last changed in the window, as NMI
// selects them: one settled, refunded or voided later is read in a later
// window, and the last reads through now, keeping what predates the pull.
func (s *importSource) History(ctx context.Context, since, until time.Time, last bool) ([]rails.ImportRecord, error) {
	ctx = nmiint.Bulk(ctx)
	through := until
	if last {
		through = time.Time{}
	}
	txns, err := ChangedTransactions(ctx, s.client, since, through, until)
	if err != nil {
		return nil, fmt.Errorf("nmi transactions: %w", err)
	}
	var out []rails.ImportRecord
	for _, t := range txns {
		if t.OccurredAt.After(until) {
			continue
		}
		var typ string
		switch t.Type {
		case reconcile.TransactionTypeSale:
			typ = "sale"
		case reconcile.TransactionTypeDecline:
			typ = "decline"
		case reconcile.TransactionTypeRefund:
			typ = "refund"
		default:
			continue // authorizations and voids moved no money
		}
		native, err := moneyutil.RailMinorToNative(t.Currency, moneyutil.Cents(t.AmountCents))
		if err != nil {
			return nil, fmt.Errorf("nmi transaction %s: %w", t.TransactionID, err)
		}
		f := rails.ImportFacts{}
		f.Add(pspimport.FactOrderID, t.OrderID)
		f.Add(pspimport.FactCustomerRef, t.CustomerRef)
		f.Add(pspimport.FactEmail, t.Email)
		f.Add(pspimport.FactSubscriptionRef, t.SubscriptionID)
		// Keep staged refs stable for both separate and combined refund reports.
		ref := t.TransactionID
		if typ == "refund" {
			ref = t.TransactionID + ":refund:" + t.OccurredAt.UTC().Format(time.RFC3339)
		}
		remote := t
		out = append(out, rails.ImportRecord{
			Kind:            billing.PSPImportTransaction,
			Ref:             ref,
			CustomerRef:     t.CustomerRef,
			SubscriptionRef: t.SubscriptionID,
			OccurredAt:      t.OccurredAt,
			Facts:           f,
			Data: pspimport.TransactionData{
				TransactionID:         t.TransactionID,
				OriginalTransactionID: t.OriginalTransactionID,
				Type:                  typ,
				Success:               t.Success,
				Amount:                native,
				Currency:              strings.ToUpper(t.Currency),
				OccurredAt:            t.OccurredAt.UTC(),
				Recurring:             nmiRecurring(t.Raw),
				Remote:                &remote,
			},
		})
	}
	return out, nil
}

func fullName(first, last string) string {
	return strings.TrimSpace(strings.TrimSpace(first) + " " + strings.TrimSpace(last))
}

func last4(masked string) string {
	masked = strings.TrimSpace(masked)
	if len(masked) < 4 {
		return ""
	}
	tail := masked[len(masked)-4:]
	if _, err := strconv.Atoi(tail); err != nil {
		return ""
	}
	return tail
}

// cardExpiry reads NMI's MMYY.
func cardExpiry(mmyy string) (int, int) {
	mmyy = strings.TrimSpace(mmyy)
	if len(mmyy) != 4 {
		return 0, 0
	}
	month, err1 := strconv.Atoi(mmyy[:2])
	year, err2 := strconv.Atoi(mmyy[2:])
	if err1 != nil || err2 != nil || month < 1 || month > 12 {
		return 0, 0
	}
	return month, 2000 + year
}

func nmiTime(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// nmiRecurring reports a charge NMI's recurring engine made: its action's
// source.
func nmiRecurring(raw json.RawMessage) bool {
	var r struct {
		Action struct{ Source string } `json:"action"`
	}
	return json.Unmarshal(raw, &r) == nil && strings.EqualFold(strings.TrimSpace(r.Action.Source), "recurring")
}
