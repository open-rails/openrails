// Package hostevents writes host facts: the idempotent host_outbox journal
// and, for each fact it records new, the merchant's event log in the same
// transaction.
package hostevents

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
)

// Record writes one host fact, a no-op when its dedupe key was recorded
// before, and reports whether it was new.
func Record(ctx context.Context, q *gen.Queries, p gen.RecordHostOutboxParams) (bool, error) {
	n, err := With(ctx, q, func(q *gen.Queries) ([]gen.BillingHostOutbox, error) { return q.RecordHostOutbox(ctx, p) })
	return n > 0, err
}

// With runs write, a statement inserting host facts that returns the rows it
// inserted, and appends each to its merchant's event log in the same
// transaction. It answers how many were new.
func With(ctx context.Context, q *gen.Queries, write func(q *gen.Queries) ([]gen.BillingHostOutbox, error)) (n int, err error) {
	err = db.Atomic(ctx, q, func(q *gen.Queries) error {
		rows, err := write(q)
		if err != nil {
			return err
		}
		for _, h := range rows {
			e, err := event(ctx, q, h)
			if err != nil {
				return err
			}
			if err := eventlog.Append(ctx, q, e); err != nil {
				return err
			}
		}
		n = len(rows)
		return nil
	})
	return n, err
}

// event is a host fact as the log publishes it: its payload with its
// amount, its subject's id, a payment's customer, subscription and invoice,
// and an account snapshot of the customer it names.
func event(ctx context.Context, q *gen.Queries, h gen.BillingHostOutbox) (eventlog.Event, error) {
	payload, err := eventlog.Payload(h.Data)
	if err != nil {
		return eventlog.Event{}, err
	}
	if h.Currency != nil && *h.Currency != "" {
		payload["currency"] = *h.Currency
	}
	if h.Amount != nil {
		payload["amount"] = strconv.FormatInt(*h.Amount, 10)
	}
	switch h.SubjectType {
	case "customer":
		payload["customer_id"] = h.SubjectID.String()
	case "invoice":
		payload["invoice_id"] = "in_" + h.SubjectID.String()
	case "product":
		payload["product_id"] = "prod_" + h.SubjectID.String()
	case "mandate":
		payload["mandate_id"] = "mdt_" + h.SubjectID.String()
	}
	if h.PaymentID != nil {
		payload["payment_id"] = "pay_" + h.PaymentID.String()
		refs, err := q.GetEventPaymentRefs(ctx, gen.GetEventPaymentRefsParams{MerchantID: h.MerchantID, PaymentID: *h.PaymentID})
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
		}
	}
	// A fact naming another account (a network account linked to this
	// merchant's customer) keeps it; only a missing snapshot is filled.
	if customer, ok := payload["customer_id"]; ok {
		if _, named := payload["account_id"]; !named {
			id, err := uuid.Parse(fmt.Sprint(customer))
			if err != nil {
				return eventlog.Event{}, fmt.Errorf("host event %s: customer_id %v is not an id", h.ID, customer)
			}
			payload["account_id"] = id.String()
			payload["account_issuer"], err = eventlog.AccountIssuer(ctx, q, h.MerchantID, id)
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
		MerchantID: h.MerchantID, ID: "hev_" + h.ID.String(), Source: "host", Type: h.EventType, OccurredAt: h.OccurredAt,
		SubjectType: h.SubjectType, SubjectID: eventlog.SubjectID(h.SubjectType, h.SubjectID.String()), Data: data,
	}, nil
}
