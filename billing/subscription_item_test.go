package billing

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSubscriptionItemIDWire(t *testing.T) {
	raw := uuid.MustParse("01960000-0000-7000-8000-000000000042")
	id := SubscriptionItemID(raw)

	if id.IsZero() {
		t.Fatalf("expected non-zero id")
	}
	if id.UUID() != raw {
		t.Fatalf("UUID() = %v, want %v", id.UUID(), raw)
	}
	want := "si_01960000-0000-7000-8000-000000000042"
	if got := id.String(); got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
	parsed, err := ParseSubscriptionItemID(want)
	if err != nil {
		t.Fatalf("ParseSubscriptionItemID(%q): %v", want, err)
	}
	if parsed != id {
		t.Fatalf("parsed = %v, want %v", parsed, id)
	}

	b, err := json.Marshal(id)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(b) != `"`+want+`"` {
		t.Fatalf("JSON = %s, want %q", b, want)
	}
	var round SubscriptionItemID
	if err := json.Unmarshal(b, &round); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if round != id {
		t.Fatalf("round-trip = %v, want %v", round, id)
	}

	var zero SubscriptionItemID
	if !zero.IsZero() || zero.String() != "" {
		t.Fatalf("zero id should be empty, got %q", zero.String())
	}
	if err := json.Unmarshal([]byte(`""`), &round); err != nil {
		t.Fatalf("Unmarshal empty: %v", err)
	}
	if !round.IsZero() {
		t.Fatalf("expected zero id after unmarshaling empty string")
	}

	for _, bad := range []string{
		raw.String(),
		"sub_" + raw.String(),
		"si_00000000-0000-0000-0000-000000000000",
		"si_not-a-uuid",
	} {
		if _, err := ParseSubscriptionItemID(bad); err == nil {
			t.Fatalf("ParseSubscriptionItemID(%q) succeeded, want error", bad)
		}
	}
}

func TestSubscriptionItemsJSONAndConstant(t *testing.T) {
	if MaxSubscriptionItems != 25 {
		t.Fatalf("MaxSubscriptionItems = %d, want 25", MaxSubscriptionItems)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	itemID := SubscriptionItemID(uuid.MustParse("01960000-0000-7000-8000-000000000001"))
	prodID := ProductID(uuid.MustParse("01960000-0000-7000-8000-000000000002"))
	qty := 3
	sub := Subscription{
		ID:        SubscriptionID(uuid.MustParse("01960000-0000-7000-8000-000000000003")),
		ProductID: prodID,
		Items: []SubscriptionItem{{
			ID:        itemID,
			Position:  0,
			IsPrimary: true,
			ProductID: prodID,
			Quantity:  &qty,
			ScheduledChange: &ScheduledItemChange{
				Remove:      false,
				Quantity:    &qty,
				EffectiveAt: now.Add(24 * time.Hour),
				CreatedAt:   now,
			},
			CreatedAt: now,
			UpdatedAt: now,
		}},
		CreatedAt: now,
		UpdatedAt: now,
	}
	raw, err := json.Marshal(sub)
	if err != nil {
		t.Fatalf("Marshal Subscription: %v", err)
	}
	var decoded Subscription
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal Subscription: %v", err)
	}
	if len(decoded.Items) != 1 || decoded.Items[0].ID != itemID || !decoded.Items[0].IsPrimary {
		t.Fatalf("unexpected decoded items: %+v", decoded.Items)
	}
	if decoded.Items[0].ScheduledChange == nil || decoded.Items[0].ScheduledChange.Quantity == nil || *decoded.Items[0].ScheduledChange.Quantity != 3 {
		t.Fatalf("unexpected scheduled change: %+v", decoded.Items[0].ScheduledChange)
	}

	line := InvoiceLine{
		ID:                 InvoiceLineID(uuid.MustParse("01960000-0000-7000-8000-000000000004")),
		SubscriptionItemID: &itemID,
	}
	lineJSON, err := json.Marshal(line)
	if err != nil {
		t.Fatalf("Marshal InvoiceLine: %v", err)
	}
	var decodedLine InvoiceLine
	if err := json.Unmarshal(lineJSON, &decodedLine); err != nil {
		t.Fatalf("Unmarshal InvoiceLine: %v", err)
	}
	if decodedLine.SubscriptionItemID == nil || *decodedLine.SubscriptionItemID != itemID {
		t.Fatalf("unexpected SubscriptionItemID: %+v", decodedLine.SubscriptionItemID)
	}
}
