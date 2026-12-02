// Package billingfact records a billing fact about a customer on its
// merchant's event log, with the customer's message and the message's send
// job in the caller's transaction: the job exists exactly when the fact
// commits. It sits below
// the modules that write facts and the messages package that sends them.
package billingfact

import (
	"context"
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
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/eventlog"
)

const (
	// SendKind settles one customer message.
	SendKind = "openrails.customer_message"
	// SendAttempts bounds a message's tries; the last failed one is failed.
	SendAttempts = 10
)

// SendArgs is one message's send job.
type SendArgs struct {
	MerchantID  uuid.UUID `json:"merchant_id" river:"unique"`
	MessageID   uuid.UUID `json:"message_id" river:"unique"`
	ActorIssuer string    `json:"actor_issuer,omitempty"`
	ActorID     string    `json:"actor_id,omitempty"`
	Credential  string    `json:"credential,omitempty"`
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
// (queued), that message's send job, and the fact on its merchant's event log.
// It returns when f happened; zero, writing nothing, when f was recorded
// before: its message is logged, or the log holds it (erased or not). While
// the merchant's provider writes are readonly the message ends readonly, with
// no job: it is never sent. Without a River producer bound to q's transaction
// it is refused with db.ErrNoRiverProducer: a fact never commits without its
// message's job.
func Record(ctx context.Context, q *gen.Queries, f Fact) (time.Time, error) {
	eventID := "ntf_" + f.ID.String()
	exists, err := q.NotificationFactExists(ctx, gen.NotificationFactExistsParams{MerchantID: f.MerchantID, ID: eventID})
	if err != nil || exists {
		return time.Time{}, err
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
	c, err := controls.Load(ctx, q, f.MerchantID)
	if err != nil {
		return time.Time{}, err
	}
	if c.Posture().ReadOnly() {
		_, err := store.Settle(ctx, q.DBTX(), delivery.Settlement{
			Receipt: message, Status: string(billing.MessageReadOnly), Now: message.CreatedAt,
		})
		return at, err
	}
	args := SendArgs{MerchantID: f.MerchantID, MessageID: message.ID}
	if actor, err := destructive.ActorFromContext(ctx); err == nil {
		args.ActorIssuer, args.ActorID, args.Credential = actor.Issuer, actor.ID, actor.Credential
	}
	if _, err := db.InsertRiverJobWith(ctx, q, args, nil); err != nil {
		return time.Time{}, fmt.Errorf("queue the customer message of %s: %w", f.EventType, err)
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
