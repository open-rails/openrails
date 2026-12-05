// Package hostevents writes host facts to the merchant's event log, in the
// transaction that makes the transition they report.
package hostevents

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Fact is one host fact. DedupeKey names its transition: the fact's log id
// derives from it, so recording the key again, while the first is retained,
// records nothing.
type Fact struct {
	MerchantID  uuid.UUID
	EventType   string
	SubjectType string
	SubjectID   uuid.UUID
	PaymentID   *uuid.UUID
	Amount      *int64
	Currency    *string
	OccurredAt  time.Time
	// Data is the fact's JSON object; nil is {}.
	Data      []byte
	DedupeKey string
}

// ID is the log id of the fact its dedupe key names.
func ID(dedupeKey string) string {
	return billing.HostEventID(uuidutil.DeterministicID(uuidutil.DeterministicNamespace, "host_event", dedupeKey)).String()
}

// Record appends f to its merchant's event log in q's transaction.
func Record(ctx context.Context, q *gen.Queries, f Fact) error {
	if err := check(f); err != nil {
		return err
	}
	e, err := event(ctx, q, f)
	if err != nil {
		return err
	}
	return eventlog.Append(ctx, q, e)
}

var currencyCode = regexp.MustCompile(`^[A-Z0-9]{3,12}$`)

// check holds f to its type's shape: what its subject is, and whether it
// names a payment, an amount and a currency.
func check(f Fact) error {
	if f.MerchantID == uuid.Nil || f.SubjectID == uuid.Nil || f.DedupeKey == "" {
		return fmt.Errorf("host event %s: needs a merchant, subject and dedupe key", f.EventType)
	}
	if f.Currency != nil && !currencyCode.MatchString(*f.Currency) {
		return fmt.Errorf("host event %s: currency %q", f.EventType, *f.Currency)
	}
	type shape struct {
		subject                   string
		payment, amount, currency bool
	}
	var want shape
	switch billing.HostEventType(f.EventType) {
	case billing.HostEventPaymentSettled:
		if f.PaymentID == nil || *f.PaymentID != f.SubjectID || (f.Amount != nil && *f.Amount <= 0) {
			return fmt.Errorf("host event %s: names its payment and a positive amount", f.EventType)
		}
		want = shape{"payment", true, true, true}
	case billing.HostEventDelinquencyGrace, billing.HostEventDelinquencyEntered, billing.HostEventDelinquencyCleared, billing.HostEventBalanceLow, billing.HostEventBalanceDepleted,
		billing.HostEventReceivableHigh:
		want = shape{subject: "customer", currency: true}
	case billing.HostEventCustomerErased:
		want = shape{subject: "customer"}
	case billing.HostEventInvoicePaid, billing.HostEventInvoiceRequiresAction, billing.HostEventInvoicePaymentFailed, billing.HostEventInvoiceVoided:
		// The invoice's total: a usage invoice's is negative when its period
		// credited more than it charged.
		want = shape{subject: "invoice", amount: true, currency: true}
	case billing.HostEventCheckoutSessionCompleted, billing.HostEventCheckoutSessionExpired:
		if f.Amount != nil && *f.Amount < 0 {
			return fmt.Errorf("host event %s: a negative amount", f.EventType)
		}
		want = shape{subject: "checkout_session", amount: true, currency: true}
	case billing.HostEventProductEntitlementsChanged:
		want = shape{subject: "product"}
	case billing.HostEventMandateRevoked:
		want = shape{subject: "mandate"}
	case billing.HostEventPSPStale, billing.HostEventPSPRecovered:
		want = shape{subject: "psp"}
	case billing.HostEventIncidentOpened, billing.HostEventIncidentUpdated, billing.HostEventIncidentResolved:
		want = shape{subject: "incident"}
	default:
		return fmt.Errorf("host event type %q is unknown", f.EventType)
	}
	if f.SubjectType != want.subject || (f.PaymentID != nil) != want.payment || (f.Amount != nil) != want.amount || (f.Currency != nil) != want.currency {
		return fmt.Errorf("host event %s: subject %s, payment %t, amount %t, currency %t; want %+v",
			f.EventType, f.SubjectType, f.PaymentID != nil, f.Amount != nil, f.Currency != nil, want)
	}
	return nil
}

// event is a host fact as the log publishes it: its payload with its
// amount, its subject's id and an account snapshot of the customer it names.
func event(ctx context.Context, q *gen.Queries, f Fact) (eventlog.Event, error) {
	payload, err := eventlog.Payload(f.Data)
	if err != nil {
		return eventlog.Event{}, err
	}
	if f.Currency != nil {
		payload["currency"] = *f.Currency
	}
	if f.Amount != nil && f.Currency != nil {
		amt, err := FormatAmount(ctx, q, f.MerchantID, *f.Amount, *f.Currency)
		if err != nil {
			return eventlog.Event{}, err
		}
		payload["amount"] = string(amt)
	}
	switch f.SubjectType {
	case "customer":
		payload["customer_id"] = f.SubjectID.String()
	case "invoice":
		payload["invoice_id"] = "in_" + f.SubjectID.String()
	case "checkout_session":
		payload["checkout_session_id"] = billing.CheckoutSessionID(f.SubjectID).String()
	case "product":
		payload["product_id"] = "prod_" + f.SubjectID.String()
	case "mandate":
		payload["mandate_id"] = "mdt_" + f.SubjectID.String()
	}
	if f.PaymentID != nil {
		payload["payment_id"] = "pay_" + f.PaymentID.String()
	}
	if customer, ok := payload["customer_id"]; ok {
		id, err := uuid.Parse(fmt.Sprint(customer))
		if err != nil {
			return eventlog.Event{}, fmt.Errorf("host event %s: customer_id %v is not an id", f.DedupeKey, customer)
		}
		payload["account_id"] = id.String()
		payload["account_issuer"], err = eventlog.AccountIssuer(ctx, q, f.MerchantID, id)
		if err != nil {
			return eventlog.Event{}, err
		}
	}
	data, err := eventlog.PublicData(payload)
	if err != nil {
		return eventlog.Event{}, err
	}
	return eventlog.Event{
		MerchantID: f.MerchantID, ID: ID(f.DedupeKey), Source: "host", Type: f.EventType, OccurredAt: f.OccurredAt,
		SubjectType: f.SubjectType, SubjectID: eventlog.SubjectID(f.SubjectType, f.SubjectID.String()), Data: data,
	}, nil
}

// FormatAmount formats a native amount in code as a major-unit decimal,
// consulting the merchant's unit registry when code is a merchant unit.
func FormatAmount(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, amount int64, code string) (catalog.Decimal, error) {
	if !currency.IsUnitCode(code) {
		return moneyutil.FormatWire(amount, code), nil
	}
	config := db.MerchantConfigOf(q)
	if config == nil {
		return moneyutil.FormatWire(amount, code), nil
	}
	declared, err := config.StoredCurrencies(ctx, billing.MerchantID(merchantID))
	if err != nil {
		return "", fmt.Errorf("read merchant units: %w", err)
	}
	units := make([]currency.Units, 0, len(declared))
	for _, c := range declared {
		u, err := currency.Unit(string(c.Code), c.Name, c.Symbol, c.Scale)
		if err != nil {
			return "", err
		}
		units = append(units, u)
	}
	reg, err := currency.NewRegistry(units)
	if err != nil {
		return "", err
	}
	return moneyutil.FormatWireIn(reg, amount, code), nil
}
