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

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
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
// lost is delivered again, whole, and taken once. One first sent longer ago
// than eventstore.ResendHorizon is parked instead: it stays, is never
// inserted, and no stream resends it.
func Deliver(ctx context.Context, database *db.DB, args Args) error {
	store := database.EventStore()
	if store == nil {
		return eventstore.Required("usage delivery")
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
		// Past the horizon its tables may have forgotten its token: a resend
		// could count again, so it is parked and reported, never inserted.
		if time.Since(row.CreatedAt) > eventstore.ResendHorizon {
			if err := q.ParkUsageDelivery(ctx, gen.ParkUsageDeliveryParams{MerchantID: args.MerchantID, ID: args.DeliveryID}); err != nil {
				return err
			}
			parked(ctx, database, row)
			return nil
		}
		var events []eventstore.UsageEvent
		if err := json.Unmarshal(row.Events, &events); err != nil {
			return fmt.Errorf("decode usage delivery %s: %w", row.ID, err)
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

// parked reports an envelope parked past the resend horizon.
func parked(ctx context.Context, database *db.DB, row gen.BillingUsageDelivery) {
	// HOOK: raise the incident usage.delivery_parked here once the incident
	// registry has that type; until then, the log line.
	if database.Log != nil {
		database.Log.ErrorContext(ctx, "usage delivery: parked past the resend horizon, not inserted", "merchant_id", row.MerchantID,
			"delivery_id", row.ID, "stream_id", row.StreamID, "created_at", row.CreatedAt)
	}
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
