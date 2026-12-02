// Package hostevents writes host facts to the merchant's event log, in the
// transaction that makes the transition they report.
package hostevents

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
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
		if f.PaymentID == nil || *f.PaymentID != f.SubjectID || (f.Amount != nil && *f.Amount <= 0) || (len(f.Data) > 0 && !bytes.Equal(bytes.TrimSpace(f.Data), []byte("{}"))) {
			return fmt.Errorf("host event %s: names its payment, a positive amount and no data", f.EventType)
		}
		want = shape{"payment", true, true, true}
	case billing.HostEventDelinquencyGrace, billing.HostEventDelinquencyEntered, billing.HostEventDelinquencyCleared, billing.HostEventBalanceLow, billing.HostEventBalanceDepleted:
		want = shape{subject: "customer", currency: true}
	case billing.HostEventInvoicePaid, billing.HostEventInvoiceRequiresAction, billing.HostEventInvoicePaymentFailed, billing.HostEventInvoiceCanceled, billing.HostEventInvoiceExpired, billing.HostEventInvoiceVoided:
		if f.Amount != nil && *f.Amount < 0 {
			return fmt.Errorf("host event %s: a negative amount", f.EventType)
		}
		want = shape{subject: "invoice", amount: true, currency: true}
	case billing.HostEventCheckoutCompleted, billing.HostEventCheckoutExpired:
		if f.Amount != nil && *f.Amount < 0 {
			return fmt.Errorf("host event %s: a negative amount", f.EventType)
		}
		want = shape{subject: "checkout_session", amount: true, currency: true}
	case billing.HostEventProductEntitlementsChanged:
		want = shape{subject: "product"}
	case "customer.network_linked", "customer.network_unlinked":
		want = shape{subject: "customer"}
	case billing.HostEventMandateRevoked:
		want = shape{subject: "mandate"}
	case billing.HostEventDestructiveHoldOpened, billing.HostEventDestructiveHoldCleared:
		want = shape{subject: "destructive_hold"}
	case billing.HostEventPSPStale, billing.HostEventPSPRecovered:
		want = shape{subject: "psp"}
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
// amount, its subject's id, a payment's customer, subscription and invoice,
// and an account snapshot of the customer it names.
func event(ctx context.Context, q *gen.Queries, f Fact) (eventlog.Event, error) {
	payload, err := eventlog.Payload(f.Data)
	if err != nil {
		return eventlog.Event{}, err
	}
	if f.Currency != nil {
		payload["currency"] = *f.Currency
	}
	if f.Amount != nil {
		payload["amount"] = strconv.FormatInt(*f.Amount, 10)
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
		refs, err := q.GetEventPaymentRefs(ctx, gen.GetEventPaymentRefsParams{MerchantID: f.MerchantID, PaymentID: *f.PaymentID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return eventlog.Event{}, err
		default:
			payload["customer_id"] = refs.CustomerID.String()
			if refs.SubscriptionID != nil {
				payload["subscription_id"] = refs.SubscriptionID.String()
			}
			if refs.InvoiceID != nil {
				payload["invoice_id"] = refs.InvoiceID.String()
			}
			if refs.CheckoutSessionID != nil {
				payload["checkout_session_id"] = billing.CheckoutSessionID(*refs.CheckoutSessionID).String()
			}
		}
	}
	// A fact naming another account (a network account linked to this
	// merchant's customer) keeps it; only a missing snapshot is filled.
	if customer, ok := payload["customer_id"]; ok {
		if _, named := payload["account_id"]; !named {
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
