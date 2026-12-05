// Package billingfact records a billing fact about a customer on its
// merchant's event log, with its notice job in the caller's transaction: at
// most one openrails.customer_notice job per fact, which tells the customer
// through the merchant's notice destination, so the job exists exactly when
// the fact commits; and erases a customer's facts with the job that withdraws
// their notices (EraseCustomer). It sits below the modules that write facts
// and the packages that deliver them.
package billingfact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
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
// merchant's event log and its notice job (notice.Args), with whether the
// merchant's writes are readonly now, which the job honours, and whether the
// fact is on a PSP that moves real money now (livemode), which its notice
// carries whenever it is told. A fact that can
// tell nothing queues none: a one-time fact while the writes are readonly (a
// readonly merchant tells nothing new, then or later), and one only a
// publishing destination takes (a notice's update or resolution, or an
// ongoing notice's fact while readonly) for a customer known to have none.
// It returns when f happened; zero, writing nothing, when the log holds f
// already (erased or not). Without a River producer bound to q's transaction
// it is refused with db.ErrNoRiverProducer: a fact never commits without its
// job.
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
	args, queue, err := job(ctx, q, f, eventID)
	if err != nil || !queue {
		return at, err
	}
	if _, err := db.InsertRiverJobWith(ctx, q, args, nil); err != nil {
		return time.Time{}, fmt.Errorf("queue the notice of %s: %w", f.EventType, err)
	}
	return at, nil
}

// job is f's notice job, and whether it can tell anything. A destination it
// cannot look up now (an operator command's process binds none, or its
// configuration is unreachable) queues it for the job to resolve.
func job(ctx context.Context, q *gen.Queries, f Fact, eventID string) (notice.Args, bool, error) {
	var data models.NotificationData
	if len(f.Data) > 0 {
		if err := json.Unmarshal(f.Data, &data); err != nil {
			return notice.Args{}, false, fmt.Errorf("the notice of %s: %w", f.EventType, err)
		}
	}
	c, err := controls.Load(ctx, q, f.MerchantID)
	if err != nil {
		return notice.Args{}, false, err
	}
	test, err := q.CustomerMessageOnTestPSP(ctx, gen.CustomerMessageOnTestPSPParams{
		MerchantID: f.MerchantID, PaymentID: optional(data.PaymentID.UUID()),
		InvoiceID: optional(data.InvoiceID.UUID()), SubscriptionID: optional(data.SubscriptionID.UUID()), PspID: optional(data.PSPID.UUID()),
	})
	if err != nil {
		return notice.Args{}, false, err
	}
	args := notice.Args{MerchantID: f.MerchantID, EventID: eventID, ReadOnly: c.Posture().ReadOnly(), Livemode: !test}
	_, changesNotice := notice.Of(f.EventType, data, eventID)
	if notice.OneTimeFact(f.EventType, changesNotice) {
		return args, !args.ReadOnly, nil
	}
	if !notice.IsNoticeFact(f.EventType) && !args.ReadOnly {
		return args, true, nil
	}
	ok, err := publishes(ctx, q, f.MerchantID, f.CustomerID)
	return args, ok, err
}

// publishes reports whether customer's notices may go to a publishing
// destination: they do, or none is bound to ask (an operator command's
// process) or its configuration is unreachable now, which the job resolves.
func publishes(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID) (bool, error) {
	destinations := db.NoticeDestinationsOf(q)
	if destinations == nil {
		return true, nil
	}
	issuer := ""
	customer, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: merchantID, ID: customerID})
	switch {
	case err == nil && customer.Issuer != nil:
		issuer = *customer.Issuer
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return false, err
	}
	ok, err := destinations.Publishes(ctx, billing.MerchantID(merchantID), issuer)
	return err != nil || ok, nil
}

// EraseCustomer clears customer's notification facts from its merchant's log
// in q's transaction (eventlog.EraseCustomer) and queues the notice job of
// its erasure, the fact erasedID (customer.erased): it withdraws at the
// customer's publishing destination every notice those facts made, shown or
// withdrawn, since a withdrawal whose fact the erasure cleared is never told.
// A customer whose facts made no notice, or whom no publishing destination
// takes, queues none: the built-in notifier keeps no notice. Without a River
// producer bound to q's transaction it is refused with db.ErrNoRiverProducer.
func EraseCustomer(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, erasedID string) error {
	// Looked up before the stream's lock, which the erasure holds to commit.
	told, err := publishes(ctx, q, merchantID, customerID)
	if err != nil {
		return err
	}
	facts, err := eventlog.EraseCustomer(ctx, q, merchantID, customerID)
	if err != nil || !told {
		return err
	}
	var keys []string
	seen := map[string]bool{}
	for _, f := range facts {
		var data models.NotificationData
		// A fact that does not parse still names its one-time notice.
		_ = json.Unmarshal(f.Data, &data)
		if c, ok := notice.Told(f.Type, data, f.ID); ok && !seen[c.Key] {
			seen[c.Key] = true
			keys = append(keys, c.Key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	if _, err := db.InsertRiverJobWith(ctx, q, notice.Args{MerchantID: merchantID, EventID: erasedID, Erased: keys}, nil); err != nil {
		return fmt.Errorf("queue the withdrawal of an erased customer's notices: %w", err)
	}
	return nil
}

func optional(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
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
