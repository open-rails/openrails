// Package billingfact records a billing fact about a customer on its
// merchant's event log, with its notice job in the caller's transaction: one
// openrails.customer_notice job per fact, which tells the customer through the
// merchant's notice destination, so the job exists exactly when the fact
// commits. It sits below the modules that write facts and the packages that
// deliver them.
package billingfact

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/notice"
)

// EventID is the fact's id in the event log.
func EventID(fact uuid.UUID) string { return "ntf_" + fact.String() }

// Fact is one billing fact about a customer.
type Fact struct {
	ID, MerchantID, CustomerID uuid.UUID
	EventType                  string
	// Data is the fact's JSON object; nil is {}.
	Data []byte
	// CreatedAt is when it happened; zero is the transaction's start.
	CreatedAt time.Time
}

// Record writes f once by its id in q's transaction: the fact on its
// merchant's event log and its notice job (notice.Args), which decides what,
// if anything, the fact tells. It returns when f happened; zero, writing
// nothing, when the log holds f already (erased or not). Without a River
// producer bound to q's transaction it is refused with db.ErrNoRiverProducer:
// a fact never commits without its job.
func Record(ctx context.Context, q *gen.Queries, f Fact) (time.Time, error) {
	eventID := EventID(f.ID)
	exists, err := q.NotificationFactExists(ctx, gen.NotificationFactExistsParams{MerchantID: f.MerchantID, ID: eventID})
	if err != nil || exists {
		return time.Time{}, err
	}
	at := f.CreatedAt
	if at.IsZero() {
		if notice.IsNoticeFact(f.EventType) {
			return time.Time{}, fmt.Errorf("a %s fact needs its time", f.EventType)
		}
		if at, err = q.TransactionStartedAt(ctx); err != nil {
			return time.Time{}, err
		}
	}
	if err := appendEvent(ctx, q, f, at); err != nil {
		return time.Time{}, err
	}
	if _, err := db.InsertRiverJobWith(ctx, q, notice.Args{MerchantID: f.MerchantID, EventID: eventID}, nil); err != nil {
		return time.Time{}, fmt.Errorf("queue the notice of %s: %w", f.EventType, err)
	}
	return at, nil
}

// appendEvent publishes a new fact on its merchant's event log, with an
// account snapshot of its customer.
func appendEvent(ctx context.Context, q *gen.Queries, f Fact, at time.Time) error {
	payload, err := eventlog.Payload(f.Data)
	if err != nil {
		return err
	}
	payload["customer_id"] = f.CustomerID.String()
	payload["account_id"] = f.CustomerID.String()
	if payload["account_issuer"], err = eventlog.AccountIssuer(ctx, q, f.MerchantID, f.CustomerID); err != nil {
		return err
	}
	data, err := eventlog.PublicData(payload)
	if err != nil {
		return err
	}
	return eventlog.Append(ctx, q, eventlog.Event{
		MerchantID: f.MerchantID, ID: "ntf_" + f.ID.String(), Source: "notification", Type: f.EventType, OccurredAt: at,
		SubjectType: "customer", SubjectID: f.CustomerID.String(), Data: data,
	})
}
