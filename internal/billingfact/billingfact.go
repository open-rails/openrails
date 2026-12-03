// Package billingfact records a billing fact about a customer on its
// merchant's event log, with what the fact sends in the caller's transaction:
// the customer's email message and its send job, and, when the fact changes an
// account-inbox notice (package notice) and the merchant has a channel, that
// notice's delivery job. Each job exists exactly when the fact commits. It
// sits below the modules that write facts and the packages that deliver them.
package billingfact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	delivery "github.com/open-rails/user-intelligence/delivery/postgres"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/notice"
)

const (
	// SendKind settles one customer message.
	SendKind = "openrails.customer_message"
	// SendAttempts bounds a message's tries; the last failed one is failed.
	SendAttempts = 10
)

// SendArgs is one message's send job.
type SendArgs struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	MessageID  uuid.UUID `json:"message_id"`
}

func (SendArgs) Kind() string { return SendKind }

// InsertOpts makes one job per message, completed ones included.
func (SendArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: SendAttempts, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStateCompleted, rivertype.JobStatePending,
		rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
}

// Fact is one billing fact about a customer.
type Fact struct {
	ID, MerchantID, CustomerID uuid.UUID
	EventType                  string
	// Data is the fact's JSON object; nil is {}.
	Data []byte
	// CreatedAt is when it happened; zero is the transaction's start.
	CreatedAt time.Time
}

// Record writes f once by its id in q's transaction: its email message
// (queued), that message's send job, the fact on its merchant's event log and,
// when it changes a notice the merchant's channel takes, the notice's job. A
// notice's update or resolution (notice.IsNoticeFact) has no email. It returns
// when f happened; zero, writing nothing, when f was recorded before: its
// message is logged, or the log holds it (erased or not). While the merchant's
// provider writes are readonly the message ends readonly, with no job: it is
// never sent. Without a River producer bound to q's transaction it is refused
// with db.ErrNoRiverProducer: a fact never commits without its jobs.
func Record(ctx context.Context, q *gen.Queries, f Fact) (time.Time, error) {
	eventID := "ntf_" + f.ID.String()
	exists, err := q.NotificationFactExists(ctx, gen.NotificationFactExistsParams{MerchantID: f.MerchantID, ID: eventID})
	if err != nil || exists {
		return time.Time{}, err
	}
	if notice.IsNoticeFact(f.EventType) {
		if f.CreatedAt.IsZero() {
			return time.Time{}, fmt.Errorf("a %s fact needs its time", f.EventType)
		}
		if err := appendEvent(ctx, q, f, f.CreatedAt); err != nil {
			return time.Time{}, err
		}
		return f.CreatedAt, queueNotice(ctx, q, f, eventID)
	}
	store := db.MessageReceipts(q)
	message, err := store.Enqueue(ctx, q.DBTX(), delivery.Delivery{
		ScopeID: f.MerchantID, SubjectID: f.CustomerID, SourceID: f.ID, Category: f.EventType, Channel: "email",
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	at := f.CreatedAt
	if at.IsZero() {
		at = message.CreatedAt
	}
	if err := appendEvent(ctx, q, f, at); err != nil {
		return time.Time{}, err
	}
	if err := queueNotice(ctx, q, f, eventID); err != nil {
		return time.Time{}, err
	}
	c, err := controls.Load(ctx, q, f.MerchantID)
	if err != nil {
		return time.Time{}, err
	}
	if c.Posture().ReadOnly() {
		_, err := store.Settle(ctx, q.DBTX(), message, delivery.Settlement{Status: delivery.ReadOnly, Now: message.CreatedAt})
		return at, err
	}
	if _, err := db.InsertRiverJobWith(ctx, q, SendArgs{MerchantID: f.MerchantID, MessageID: message.ID}, nil); err != nil {
		return time.Time{}, fmt.Errorf("queue the customer message of %s: %w", f.EventType, err)
	}
	return at, nil
}

// queueNotice queues the delivery of f's change to its notice when f changes
// one, unless the merchant is known to have no channel. A process that binds
// no channels (an operator command) and a channel it cannot look up now (its
// configuration unreachable) queue it for the job to resolve: billing never
// waits on it, and no change is lost.
func queueNotice(ctx context.Context, q *gen.Queries, f Fact, eventID string) error {
	var data billing.NotificationData
	if len(f.Data) > 0 {
		if err := json.Unmarshal(f.Data, &data); err != nil {
			return fmt.Errorf("the notice of %s: %w", f.EventType, err)
		}
	}
	if _, changes := notice.Of(f.EventType, data, eventID); !changes {
		return nil
	}
	if channels := db.NoticeChannelsOf(q); channels != nil {
		if has, err := channels.Has(ctx, billing.MerchantID(f.MerchantID)); err == nil && !has {
			return nil
		}
	}
	if _, err := db.InsertRiverJobWith(ctx, q, notice.Args{MerchantID: f.MerchantID, EventID: eventID}, nil); err != nil {
		return fmt.Errorf("queue the notice of %s: %w", f.EventType, err)
	}
	return nil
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
