package eventstore

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

// usageTables are the usage family's tables: raw events, decoupled raw telemetry, lookup index, rollups, and view tails.
var usageTables = []string{"usage_events", "usage_events_by_id", "raw_usage_events", "usage_periods", "usage_history", "limit_usage", "usage_periods_tail", "limit_usage_tail"}

// exec runs a statement that names the context's merchant, waiting for a
// mutation to finish.
func (s *Store) mutate(ctx context.Context, what, stmt string) error {
	return s.fail(ctx, what, s.conn.Exec(ctx, s.resolve(stmt)+" SETTINGS mutations_sync = 2"))
}

// EraseCustomer clears the invoker and properties of a customer's usage
// events; their meter cells' quantities, charges and what posted stay. The rollups name no
// invoker, so they keep the customer's usage as it is. A redacted copy of
// each event is taken first: it keeps the copy's ingested_at, so it wins over
// the original (the later of equal versions) and over any later copy, and
// the update then clears the rest. Run again, it ends the same.
func (s *Store) EraseCustomer(ctx context.Context, customer billing.CustomerID) error {
	return s.EraseCustomerWithKey(ctx, customer, "")
}

// EraseCustomerWithKey scrubs personal data from both usage_events and
// raw_usage_events (matching by customer_id, and by customerKey on
// raw_usage_events when non-empty).
func (s *Store) EraseCustomerWithKey(ctx context.Context, customer billing.CustomerID, customerKey string) error {
	if err := s.Availability(); err != nil {
		return err
	}
	mid, err := s.merchant(ctx)
	if err != nil {
		return err
	}
	who := fmt.Sprintf("merchant_id = %s AND customer_id = %s", mid, uuidLiteral(uuid.UUID(customer)))
	personal := who + " AND (invoker != '' OR properties != '')"
	stmt := "INSERT INTO {database}.usage_events SELECT * REPLACE ('' AS invoker, '' AS properties, toUInt8(1) AS erased) " +
		"FROM (SELECT * FROM {database}.usage_events FINAL WHERE " + personal + ")"
	if err := s.conn.Exec(ctx, s.resolve(stmt)); err != nil {
		return s.fail(ctx, "record usage erasure", err)
	}
	if err := s.mutate(ctx, "erase usage events", "ALTER TABLE {database}.usage_events UPDATE invoker = '', properties = '' WHERE "+personal); err != nil {
		return err
	}
	return s.EraseCustomerRawUsage(ctx, customer, customerKey)
}

// DeleteMerchant deletes every usage row of the context's merchant.
func (s *Store) DeleteMerchant(ctx context.Context) error {
	mid, err := s.merchant(ctx)
	if err != nil {
		return err
	}
	for _, table := range usageTables {
		if err := s.mutate(ctx, "delete "+table, "ALTER TABLE {database}."+table+" DELETE WHERE merchant_id = "+mid); err != nil {
			return err
		}
	}
	return nil
}

// HasUsage reports whether the context's merchant has any usage in the store.
func (s *Store) HasUsage(ctx context.Context) (bool, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return false, err
	}
	var found bool
	parts := make([]string, 0, len(usageTables))
	for _, table := range usageTables {
		parts = append(parts, "SELECT 1 FROM {database}."+table+" WHERE merchant_id = "+mid+" LIMIT 1")
	}
	err = s.query(ctx, "read usage", "SELECT count() > 0 FROM ("+strings.Join(parts, " UNION ALL ")+")",
		func(rows interface{ Scan(...any) error }) error { return rows.Scan(&found) })
	return found, err
}
