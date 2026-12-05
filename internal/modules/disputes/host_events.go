package disputes

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
)

func recordDisputeEvent(ctx context.Context, q *gen.Queries, kind billing.HostEventType, row gen.BillingDispute, at time.Time, dedupeKey string) error {
	payload := hostevents.Dispute{
		DisputeID:  billing.DisputeID(row.ID),
		CustomerID: (*billing.CustomerID)(row.CustomerID),
		PaymentID:  (*billing.PaymentID)(row.PaymentID),
		Kind:       billing.DisputeKind(row.Kind),
		Status:     billing.DisputeStatus(row.Status),
		Reason:     billing.DisputeReason(row.Reason),
		Network:    billing.CardNetwork(row.Network),
		ClosedAt:   row.ClosedAt,
	}
	var amount *int64
	var cur *string
	if row.Amount != nil && row.Currency != nil && *row.Currency != "" {
		a, c := *row.Amount, *row.Currency
		amount, cur = &a, &c
		payload.Amount = &a
		payload.Currency = catalog.Currency(c)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := hostevents.Record(ctx, q, hostevents.Fact{
		MerchantID:  row.MerchantID,
		EventType:   string(kind),
		SubjectType: "dispute",
		SubjectID:   row.ID,
		Amount:      amount,
		Currency:    cur,
		OccurredAt:  at.UTC(),
		Data:        raw,
		DedupeKey:   dedupeKey,
	}); err != nil {
		return fmt.Errorf("dispute %s: %s: %w", row.ID, kind, err)
	}
	return nil
}

func disputeChanged(before, after gen.BillingDispute) bool {
	return before.Kind != after.Kind ||
		before.Status != after.Status ||
		before.Reason != after.Reason ||
		before.Network != after.Network ||
		!sameUUID(before.PaymentID, after.PaymentID) ||
		!sameUUID(before.CustomerID, after.CustomerID) ||
		!sameInt64(before.Amount, after.Amount) ||
		!sameStr(before.Currency, after.Currency)
}

func sameUUID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameInt64(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameStr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
