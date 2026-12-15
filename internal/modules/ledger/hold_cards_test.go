package ledger

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/ratecard"
)

func TestViewCardsFromRatingCurrencyFreeDynamicPrice(t *testing.T) {
	reg, err := currency.NewRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	priceID := billing.PriceID("price_dyn_1")
	cards, bounds, err := viewCardsFromRating(reg, []ratingCard{
		{
			PriceID:       priceID,
			Currency:      "",
			MeterKey:      "ai_tokens",
			EventType:     "ai.generate",
			ValueProperty: "tokens",
			Aggregation:   catalog.AggregationSum,
			Price:         ratecard.RatePrice{Model: catalog.ModelDynamic},
		},
	})
	if err != nil {
		t.Fatalf("viewCardsFromRating currency-free dynamic price failed: %v", err)
	}
	if len(cards) != 1 {
		t.Fatalf("len(cards) = %d, want 1", len(cards))
	}
	if cards[0].Currency != "" || cards[0].Price.Model != catalog.ModelDynamic {
		t.Fatalf("unexpected card: %+v", cards[0])
	}
	if len(bounds) != 0 {
		t.Fatalf("dynamic price emitted bounds: %+v", bounds)
	}

	// Non-dynamic card with empty currency must still fail lookup.
	if _, _, err := viewCardsFromRating(reg, []ratingCard{
		{
			PriceID:  billing.PriceID("price_per_unit_1"),
			Currency: "",
			MeterKey: "ai_tokens",
			Price:    ratecard.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &ratecard.PerUnitPrice{UnitAmount: 100}},
		},
	}); err == nil {
		t.Fatal("non-dynamic currency-free card succeeded, want error")
	}

	// Merchant-unit exclusion for currency-free dynamic prices remains intact.
	p := &usagePricing{
		cards: map[string][]pricedCard{
			"ai.generate": {{ratingCard: ratingCard{
				PriceID:   priceID,
				Currency:  "",
				MeterKey:  "ai_tokens",
				EventType: "ai.generate",
				Price:     ratecard.RatePrice{Model: catalog.ModelDynamic},
			}}},
		},
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	if usdCards, err := p.cardsFor(uuid.New(), "ai.generate", "USD", now); err != nil || len(usdCards) != 1 {
		t.Fatalf("cardsFor USD = (%d, %v), want 1 card", len(usdCards), err)
	}
	if _, err := p.cardsFor(uuid.New(), "ai.generate", "credits", now); err == nil {
		t.Fatal("cardsFor merchant unit succeeded for currency-free dynamic price, want usage_not_priced")
	}
}

func TestCorrectionThrottleDeltas(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 30, 0, 0, time.UTC)
	rolling := admissionstate.Throttle{Meter: "calls", WindowSeconds: 7 * 86400}
	fixed := admissionstate.Throttle{Meter: "daily", Fixed: true, WindowSeconds: 86400}
	rate := admissionstate.Throttle{Meter: "pace", Rate: true, WindowSeconds: 60}

	// Void active rolling + active fixed, ignoring rate and turned fixed windows.
	before := []admissionstate.Count{
		{Throttle: rolling, At: now.Add(-2 * 24 * time.Hour), Units: 5},
		{Throttle: fixed, At: now.Add(-10 * time.Minute), Units: 3},
		{Throttle: rate, At: now, Units: 4},
	}
	deltas := correctionThrottleDeltas(now, "corr:rev1", before, nil)
	if len(deltas) != 2 {
		t.Fatalf("void deltas = %+v, want 2 (rolling + fixed, no rate)", deltas)
	}
	if deltas[0].Throttle != rolling || deltas[0].Units != -5 || deltas[0].ID != "corr:rev1" {
		t.Fatalf("deltas[0] = %+v", deltas[0])
	}
	if deltas[1].Throttle != fixed || deltas[1].Units != -3 || deltas[1].ID != "corr:rev1" {
		t.Fatalf("deltas[1] = %+v", deltas[1])
	}

	// Turned fixed window produces no delta.
	oldFixed := []admissionstate.Count{{Throttle: fixed, At: now.Add(-25 * time.Hour), Units: 3}}
	if got := correctionThrottleDeltas(now, "corr:old", oldFixed, nil); len(got) != 0 {
		t.Fatalf("turned fixed window deltas = %+v, want empty", got)
	}

	// Upward amend in same bucket produces net positive delta; moving bucket
	// produces negative delta in old bucket and positive delta in new bucket.
	after := []admissionstate.Count{
		{Throttle: rolling, At: now.Add(-2 * 24 * time.Hour), Units: 8},
		{Throttle: fixed, At: now.Add(-5 * time.Minute), Units: 1},
	}
	amendDeltas := correctionThrottleDeltas(now, "corr:rev2", before, after)
	if len(amendDeltas) != 2 || amendDeltas[0].Units != 3 || amendDeltas[1].Units != -2 {
		t.Fatalf("amend deltas = %+v, want [+3, -2]", amendDeltas)
	}

	// Applying same revisionID twice to admissionstate is idempotent.
	store := admissionstate.New(nil)
	m, c := uuid.New(), uuid.New()
	if err := store.Count(t.Context(), m, c, now, []admissionstate.Count{
		{Throttle: rolling, At: now.Add(-2 * 24 * time.Hour), Units: 5, ID: "ev1"},
		{Throttle: fixed, At: now.Add(-10 * time.Minute), Units: 3, ID: "ev1"},
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.Count(t.Context(), m, c, now, amendDeltas); err != nil {
			t.Fatal(err)
		}
	}
	rd, err := store.Read(t.Context(), now, []admissionstate.ReadRequest{{
		Merchant:   m,
		Customer:   c,
		SkipHolds:  true,
		Throttles:  []admissionstate.Throttle{rolling, fixed},
		Capacities: []int64{100, 100},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if rd[0].Levels[0].Used != 8 || rd[0].Levels[1].Used != 1 {
		t.Fatalf("levels after idempotent amend = %+v, want rolling=8 fixed=1", rd[0].Levels)
	}
}

func TestViewCardsFromRatingCustomerPriceOverride(t *testing.T) {
	reg, err := currency.NewRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	overrideID := billing.CustomerPriceOverrideID(uuid.MustParse("01900000-0000-7000-8000-000000000099"))
	cards, bounds, err := viewCardsFromRating(reg, []ratingCard{
		{
			Version:                 overrideID.UUID(),
			CustomerPriceOverrideID: overrideID,
			Currency:                "USD",
			MeterKey:                "tokens",
			EventType:               "llm",
			ValueProperty:           "tokens",
			Aggregation:             catalog.AggregationSum,
			Filter:                  map[string][]string{"model": {"gpt-4"}},
			Price:                   ratecard.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &ratecard.PerUnitPrice{UnitAmount: 10_000, DivideBy: 1}},
		},
	})
	if err != nil {
		t.Fatalf("viewCardsFromRating override failed: %v", err)
	}
	if len(cards) != 1 || len(bounds) != 1 {
		t.Fatalf("got %d cards, %d bounds; want 1, 1", len(cards), len(bounds))
	}
	if cards[0].PriceID != "" {
		t.Fatalf("override card must not populate PriceID, got %q", cards[0].PriceID)
	}
	if cards[0].CustomerPriceOverrideID != overrideID {
		t.Fatalf("CustomerPriceOverrideID = %s, want %s", cards[0].CustomerPriceOverrideID, overrideID)
	}
}
