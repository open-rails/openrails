// Package usagedelivery hands committed stream usage to ClickHouse.
package usagedelivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/incidents"
)

const Kind = "openrails.usage_delivery"

// Args identifies a committed envelope. Its priced events stay in PostgreSQL
// until ClickHouse acknowledges delivery.
type Args struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	DeliveryID uuid.UUID `json:"delivery_id"`
}

func (Args) Kind() string { return Kind }

// Token is the envelope's ClickHouse insert deduplication token: every
// delivery of it, by any worker and after any failure, inserts it under the
// same token, so each table takes it once.
func (a Args) Token() string { return a.MerchantID.String() + "/delivery/" + a.DeliveryID.String() }

func (Args) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 25}
}

// ErrPending means a quota read could undercount accepted usage.
var ErrPending = fmt.Errorf("%w: accepted usage is awaiting delivery", eventstore.ErrUnavailable)

// Enqueue commits the event payload and its wake with the stream's settlement.
func Enqueue(ctx context.Context, q *gen.Queries, merchantID, streamID uuid.UUID, events []eventstore.UsageEvent) error {
	if len(events) == 0 {
		return nil
	}
	customers := make([]uuid.UUID, 0, len(events))
	for _, event := range events {
		customers = append(customers, event.CustomerID.UUID())
	}
	slices.SortFunc(customers, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	payload, err := json.Marshal(events)
	if err != nil {
		return err
	}
	customers = slices.Compact(customers)
	if err := q.ShareUsageDeliveryCustomers(ctx, gen.ShareUsageDeliveryCustomersParams{
		MerchantID: merchantID, CustomerIds: customers,
	}); err != nil {
		return err
	}
	id, err := q.CreateUsageDelivery(ctx, gen.CreateUsageDeliveryParams{
		MerchantID: merchantID, StreamID: streamID, CustomerIds: customers, Events: payload,
	})
	if err != nil {
		return err
	}
	_, err = db.InsertRiverJobWith(ctx, q, Args{MerchantID: merchantID, DeliveryID: id}, nil)
	return err
}

// Deliver writes a committed envelope under its token and removes it only
// after acknowledgment, in the transaction that queues its usage's posting
// (db.UsageLedger.StoreUsage). The row lock orders delivery with another
// attempt or an erasure of its data; an attempt whose acknowledgment was
// lost is delivered again, whole, and taken once. Only an attempt that may
// have reached the store can make a resend unsafe: one whose store does not
// answer its ping sends nothing and marks nothing, so an outage of any length
// parks nothing.
func Deliver(ctx context.Context, database *db.DB, args Args) error {
	store := database.EventStore()
	if store == nil {
		return eventstore.Required("usage delivery")
	}
	if err := store.Ping(ctx); err != nil {
		return err
	}
	if send, err := prepare(ctx, database, args); err != nil || !send {
		return err
	}
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		row, err := q.LockUsageDelivery(ctx, gen.LockUsageDeliveryParams{MerchantID: args.MerchantID, ID: args.DeliveryID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.ParkedAt != nil {
			return nil
		}
		events, err := decode(row)
		if err != nil {
			return err
		}
		ledger := db.UsageLedgerOf(q)
		if ledger == nil {
			return errors.New("usage delivery: no usage ledger is bound")
		}
		// The whole envelope, under its token, every time: each table skips
		// what it already took, so one that failed part way gets the rest.
		insert := func() error { return store.InsertUsage(ctx, args.Token(), events) }
		if err := ledger.StoreUsage(ctx, q, args.MerchantID, events, insert); err != nil {
			return err
		}
		return q.DeleteUsageDelivery(ctx, gen.DeleteUsageDeliveryParams{MerchantID: args.MerchantID, ID: args.DeliveryID})
	})
}

// prepare readies an attempt in a transaction of its own, before anything
// is sent: the first marks the envelope ambiguous_since, so a crash or a
// lost acknowledgment mid-insert leaves the mark. An envelope marked longer
// ago than eventstore.ResendHorizon is parked instead: its tables may have
// forgotten its token, so a resend could count again. send is false for an
// envelope gone or parked.
func prepare(ctx context.Context, database *db.DB, args Args) (send bool, err error) {
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		row, err := q.LockUsageDelivery(ctx, gen.LockUsageDeliveryParams{MerchantID: args.MerchantID, ID: args.DeliveryID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		switch {
		case row.ParkedAt != nil:
			return nil
		case row.AmbiguousSince == nil:
			if err := q.MarkUsageDeliveryAmbiguous(ctx, gen.MarkUsageDeliveryAmbiguousParams{MerchantID: args.MerchantID, ID: args.DeliveryID}); err != nil {
				return err
			}
		case time.Since(*row.AmbiguousSince) > eventstore.ResendHorizon:
			if err := q.ParkUsageDelivery(ctx, gen.ParkUsageDeliveryParams{MerchantID: args.MerchantID, ID: args.DeliveryID}); err != nil {
				return err
			}
			return parked(ctx, q, row)
		}
		send = true
		return nil
	})
	return send, err
}

func decode(row gen.BillingUsageDelivery) ([]eventstore.UsageEvent, error) {
	var events []eventstore.UsageEvent
	if err := json.Unmarshal(row.Events, &events); err != nil {
		return nil, fmt.Errorf("decode usage delivery %s: %w", row.ID, err)
	}
	return events, nil
}

// parked raises usage.delivery_parked for a parked envelope, about its
// stream's items: <stream>:<first>-<last>.
func parked(ctx context.Context, q *gen.Queries, row gen.BillingUsageDelivery) error {
	events, err := decode(row)
	if err != nil {
		return err
	}
	var first, last uint64
	for i, e := range events {
		if i == 0 || e.N < first {
			first = e.N
		}
		last = max(last, e.N)
	}
	stream := billing.UsageStreamID(row.StreamID).String()
	raw, err := json.Marshal(map[string]any{"delivery_id": row.ID.String(), "stream_id": stream, "first_n": first, "last_n": last,
		"events": len(events), "customers": len(row.CustomerIds), "created_at": row.CreatedAt.UTC().Format(time.RFC3339Nano),
		"ambiguous_since": row.AmbiguousSince.UTC().Format(time.RFC3339Nano)})
	if err != nil {
		return err
	}
	action := fmt.Sprintf("Usage envelope %s (stream %s, items %d-%d, %d events) may have reached the event store at %s unacknowledged, "+
		"and the store no longer keeps its insert token, so it is parked: not resent, its usage not billed. "+
		"Check whether the store holds the stream's items %d-%d, then deliver or discard the envelope.",
		row.ID, stream, first, last, len(events), row.AmbiguousSince.UTC().Format(time.RFC3339), first, last)
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: row.MerchantID, Type: incidents.UsageDeliveryParked,
		Subject: fmt.Sprintf("%s:%d-%d", stream, first, last), Action: action, Evidence: raw})
	return err
}

// RequireVisible checks PostgreSQL before the corresponding ClickHouse quota
// read. An acknowledged delivery is already visible in ClickHouse.
func RequireVisible(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID) error {
	if len(customers) == 0 {
		return nil
	}
	pending, err := q.PendingUsageDeliveryCustomers(ctx, gen.PendingUsageDeliveryCustomersParams{
		MerchantID: merchantID, CustomerIds: customers,
	})
	if err == nil && len(pending) > 0 {
		return ErrPending
	}
	return err
}

// Erase clears the selected customer's personal fields from its pending events.
// Quantities, charges and limit contributions are retained as in ClickHouse.
func Erase(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID) error {
	if err := q.LockUsageDeliveryCustomer(ctx, gen.LockUsageDeliveryCustomerParams{
		MerchantID: merchantID, CustomerID: customerID,
	}); err != nil {
		return err
	}
	rows, err := q.LockCustomerUsageDeliveries(ctx, gen.LockCustomerUsageDeliveriesParams{
		MerchantID: merchantID, CustomerID: customerID,
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		var events []eventstore.UsageEvent
		if err := json.Unmarshal(row.Events, &events); err != nil {
			return fmt.Errorf("decode usage delivery %s: %w", row.ID, err)
		}
		for i := range events {
			if events[i].CustomerID.UUID() == customerID {
				events[i].Invoker, events[i].Metadata = "", ""
			}
		}
		payload, err := json.Marshal(events)
		if err != nil {
			return err
		}
		if err := q.UpdateUsageDeliveryEvents(ctx, gen.UpdateUsageDeliveryEventsParams{
			MerchantID: merchantID, ID: row.ID, Events: payload,
		}); err != nil {
			return err
		}
	}
	return nil
}
