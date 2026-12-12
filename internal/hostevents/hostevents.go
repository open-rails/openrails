// Package hostevents writes host facts to the merchant's event log, in the
// transaction that makes the transition they report.
package hostevents

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

func init() {
	db.OnCustomerCreated = func(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, createdAt time.Time) error {
		if createdAt.IsZero() {
			createdAt = time.Now().UTC()
		}
		return Record(ctx, q, Fact{
			MerchantID:  merchantID,
			EventType:   string(billing.HostEventCustomerCreated),
			SubjectType: "customer",
			SubjectID:   customerID,
			OccurredAt:  createdAt.UTC(),
			Data:        []byte(`{}`),
			DedupeKey:   "customer.created:" + customerID.String(),
		})
	}
}

// RecordCustomerUpdated records customer.updated with the changed field names
// (free of personal data) in q's transaction.
func RecordCustomerUpdated(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, updatedFields []string, at time.Time, dedupeKey string) error {
	payload := map[string]any{}
	if len(updatedFields) > 0 {
		payload["updated_fields"] = updatedFields
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return Record(ctx, q, Fact{
		MerchantID:  merchantID,
		EventType:   string(billing.HostEventCustomerUpdated),
		SubjectType: "customer",
		SubjectID:   customerID,
		OccurredAt:  at.UTC(),
		Data:        raw,
		DedupeKey:   dedupeKey,
	})
}

// RecordPaymentMethod records a payment_method.* lifecycle fact in q's
// transaction. Payloads contain only non-sensitive card summary metadata.
func RecordPaymentMethod(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, kind billing.HostEventType, ev billing.PaymentMethodHostEvent, at time.Time, dedupeKey string) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return Record(ctx, q, Fact{
		MerchantID:  merchantID,
		EventType:   string(kind),
		SubjectType: "payment_method",
		SubjectID:   ev.PaymentMethodID.UUID(),
		OccurredAt:  at.UTC(),
		Data:        raw,
		DedupeKey:   dedupeKey,
	})
}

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

type suppressKey struct{}

// WithSuppressed returns a context under which Record is a no-op.
// Historical backfills (book imports and Phase 2b provider history walks) use
// it to avoid flooding billing.eventlog_events with historical host facts.
func WithSuppressed(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, suppressKey{}, true)
}

// IsSuppressed reports whether host event recording is suppressed on ctx.
func IsSuppressed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(suppressKey{}).(bool)
	return v
}

// Record appends f to its merchant's event log in q's transaction.
func Record(ctx context.Context, q *gen.Queries, f Fact) error {
	if IsSuppressed(ctx) {
		return nil
	}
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
		optionalMoney             bool
	}
	var want shape
	switch billing.HostEventType(f.EventType) {
	case billing.HostEventPaymentSettled, billing.HostEventPaymentRefunded:
		if f.PaymentID == nil || *f.PaymentID != f.SubjectID || (f.Amount != nil && *f.Amount <= 0) {
			return fmt.Errorf("host event %s: names its payment and a positive amount", f.EventType)
		}
		want = shape{subject: "payment", payment: true, amount: true, currency: true}
	case billing.HostEventPaymentFailed:
		if f.Amount != nil && *f.Amount < 0 {
			return fmt.Errorf("host event %s: a negative amount", f.EventType)
		}
		want = shape{subject: "payment_attempt", optionalMoney: true}
	case billing.HostEventDelinquencyGrace, billing.HostEventDelinquencyEntered, billing.HostEventDelinquencyCleared, billing.HostEventBalanceLow, billing.HostEventBalanceDepleted,
		billing.HostEventReceivableHigh:
		want = shape{subject: "customer", currency: true}
	case billing.HostEventCustomerCreated, billing.HostEventCustomerUpdated, billing.HostEventCustomerErased:
		want = shape{subject: "customer"}
	case billing.HostEventInvoiceCreated, billing.HostEventInvoiceFinalized, billing.HostEventInvoicePaid, billing.HostEventInvoiceRequiresAction,
		billing.HostEventInvoicePaymentFailed, billing.HostEventInvoiceVoided, billing.HostEventInvoiceMarkedUncollectible:
		// The invoice's total: a usage invoice's is negative when its period
		// credited more than it charged.
		want = shape{subject: "invoice", amount: true, currency: true}
	case billing.HostEventSubscriptionCreated, billing.HostEventSubscriptionUpdated, billing.HostEventSubscriptionRenewed,
		billing.HostEventSubscriptionCanceled, billing.HostEventSubscriptionPastDue, billing.HostEventSubscriptionResumed,
		billing.HostEventSubscriptionEnded:
		want = shape{subject: "subscription"}
	case billing.HostEventDisputeCreated, billing.HostEventDisputeUpdated, billing.HostEventDisputeClosed:
		if f.Amount != nil && *f.Amount < 0 {
			return fmt.Errorf("host event %s: a negative amount", f.EventType)
		}
		want = shape{subject: "dispute", optionalMoney: true}
	case billing.HostEventPaymentMethodAttached, billing.HostEventPaymentMethodDetached, billing.HostEventPaymentMethodUpdated:
		want = shape{subject: "payment_method"}
	case billing.HostEventCreditGrantCreated, billing.HostEventCreditGrantRevoked, billing.HostEventCreditGrantExpired:
		if f.Amount != nil && *f.Amount <= 0 {
			return fmt.Errorf("host event %s: needs a positive amount", f.EventType)
		}
		want = shape{subject: "credit_grant", amount: true, currency: true}
	case billing.HostEventCreditNoteCreated:
		if f.Amount != nil && *f.Amount <= 0 {
			return fmt.Errorf("host event %s: needs a positive amount", f.EventType)
		}
		want = shape{subject: "credit_note", amount: true, currency: true}
	case billing.HostEventCheckoutSessionCreated, billing.HostEventCheckoutSessionCompleted, billing.HostEventCheckoutSessionExpired:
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
	if want.optionalMoney {
		if f.SubjectType != want.subject || (f.PaymentID != nil) != want.payment || (f.Amount != nil) != (f.Currency != nil) {
			return fmt.Errorf("host event %s: subject %s, payment %t, amount %t, currency %t; want %+v",
				f.EventType, f.SubjectType, f.PaymentID != nil, f.Amount != nil, f.Currency != nil, want)
		}
		return nil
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
	case "subscription":
		payload["subscription_id"] = "sub_" + f.SubjectID.String()
	case "dispute":
		payload["dispute_id"] = "dsp_" + f.SubjectID.String()
	case "payment_method":
		payload["payment_method_id"] = "pm_" + f.SubjectID.String()
	case "credit_grant":
		payload["credit_grant_id"] = "wgr_" + f.SubjectID.String()
	case "payment_attempt":
		payload["payment_attempt_id"] = "att_" + f.SubjectID.String()
	}
	if f.PaymentID != nil {
		payload["payment_id"] = "pay_" + f.PaymentID.String()
	}
	if customer, ok := payload["customer_id"]; ok && customer != nil && fmt.Sprint(customer) != "" {
		id, err := uuid.Parse(fmt.Sprint(customer))
		if err != nil {
			return eventlog.Event{}, fmt.Errorf("host event %s: customer_id %v is not an id", f.DedupeKey, customer)
		}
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
