// Package usagedelivery hands committed stream usage to ClickHouse.
package usagedelivery

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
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

// Deliver writes a committed envelope under its token outside any PostgreSQL
// transaction, then removes it only if its payload was not redacted while
// ClickHouse took it. If a concurrent usage erasure redacted one or more
// customers between the read and delete, those customers are erased in
// ClickHouse before the envelope is removed.
func Deliver(ctx context.Context, database *db.DB, args Args) error {
	store := database.EventStore()
	if store == nil {
		return eventstore.Required("usage delivery")
	}
	row, err := database.Gen(ctx).GetUsageDelivery(ctx, gen.GetUsageDeliveryParams{MerchantID: args.MerchantID, ID: args.DeliveryID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var events []eventstore.UsageEvent
	if err := json.Unmarshal(row.Events, &events); err != nil {
		return fmt.Errorf("decode usage delivery %s: %w", row.ID, err)
	}
	if err := store.InsertUsage(ctx, args.Token(), events); err != nil {
		return err
	}
	for {
		sum := sha256.Sum256(row.Events)
		var deleted int64
		if err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			deleted, err = gen.New(tx).DeleteUsageDeliveryIfUnchanged(ctx, gen.DeleteUsageDeliveryIfUnchangedParams{
				MerchantID: args.MerchantID, ID: args.DeliveryID, EventsSha256: sum[:],
			})
			return err
		}); err != nil {
			return err
		}
		if deleted > 0 {
			return nil
		}
		updated, err := database.Gen(ctx).GetUsageDelivery(ctx, gen.GetUsageDeliveryParams{MerchantID: args.MerchantID, ID: args.DeliveryID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var updatedEvents []eventstore.UsageEvent
		if err := json.Unmarshal(updated.Events, &updatedEvents); err != nil {
			return fmt.Errorf("decode usage delivery %s: %w", updated.ID, err)
		}
		for _, customer := range newlyRedactedCustomers(events, updatedEvents) {
			if err := store.EraseCustomer(ctx, customer); err != nil {
				return err
			}
		}
		row, events = updated, updatedEvents
	}
}

// newlyRedactedCustomers returns the customers whose invoker or metadata was
// cleared between before and after.
func newlyRedactedCustomers(before, after []eventstore.UsageEvent) []billing.CustomerID {
	seen := map[billing.CustomerID]struct{}{}
	var out []billing.CustomerID
	for i := 0; i < len(before) && i < len(after); i++ {
		hadPII := before[i].Invoker != "" || before[i].Metadata != ""
		cleared := after[i].Invoker == "" && after[i].Metadata == ""
		if hadPII && cleared {
			cid := after[i].CustomerID
			if _, ok := seen[cid]; !ok {
				seen[cid] = struct{}{}
				out = append(out, cid)
			}
		}
	}
	return out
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
