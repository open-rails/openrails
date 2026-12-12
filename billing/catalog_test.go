package billing

import (
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

func intPtr(v int) *int { return &v }

func TestBuyerPricesDeduplicatesCCBillStandIns(t *testing.T) {
	hours720 := intPtr(720)
	hours360 := intPtr(360)

	ownCard := Price{
		Key:      "pro-monthly",
		Kind:     catalog.PriceFixed,
		Currency: "USD",
		FixedPriceTerms: &FixedPriceTerms{
			UnitAmount:           "10.00",
			BillingIntervalHours: hours720,
			AccessDurationHours:  hours720,
		},
	}
	ccbillStandIn := Price{
		Key:      "pro-ccbill",
		Kind:     catalog.PriceFixed,
		Currency: "USD",
		FixedPriceTerms: &FixedPriceTerms{
			UnitAmount:           "10.00",
			BillingIntervalHours: hours720,
		},
		Provider: &PriceProvider{
			PSP:                   "ccbill",
			Rail:                  RailCCBill,
			AccessDurationDefault: true,
			IDs:                   map[string]string{"flex_id": "secret-flex"},
		},
	}
	ccbillDistinct := Price{
		Key:      "pro-ccbill-biweekly",
		Kind:     catalog.PriceFixed,
		Currency: "USD",
		FixedPriceTerms: &FixedPriceTerms{
			UnitAmount:           "6.00",
			BillingIntervalHours: hours360,
			AccessDurationHours:  hours360,
		},
		Provider: &PriceProvider{
			PSP:  "ccbill",
			Rail: RailCCBill,
			IDs:  map[string]string{"flex_id": "distinct-flex"},
		},
	}
	stripeProvider := Price{
		Key:      "pro-stripe-legacy",
		Kind:     catalog.PriceFixed,
		Currency: "USD",
		FixedPriceTerms: &FixedPriceTerms{
			UnitAmount:           "10.00",
			BillingIntervalHours: hours720,
		},
		Provider: &PriceProvider{
			PSP:  "stripe",
			Rail: RailStripe,
		},
	}

	got := BuyerPrices([]Price{ownCard, ccbillStandIn, ccbillDistinct, stripeProvider})
	if len(got) != 2 {
		t.Fatalf("expected 2 buyer prices, got %d: %+v", len(got), got)
	}
	if got[0].Key != "pro-monthly" || got[1].Key != "pro-ccbill-biweekly" {
		t.Fatalf("unexpected buyer prices: %q, %q", got[0].Key, got[1].Key)
	}
	if len(got[1].Provider.IDs) != 0 {
		t.Fatalf("expected provider IDs stripped, got %+v", got[1].Provider.IDs)
	}

	// An archived own price or a Solana-only own price must NOT hide a live CCBill price.
	archivedOwn := ownCard
	archivedOwn.Archived = true
	gotArchived := BuyerPrices([]Price{archivedOwn, ccbillStandIn})
	if len(gotArchived) != 2 {
		t.Fatalf("archived own price should not hide live CCBill price, got %d", len(gotArchived))
	}

	solanaOnly := ownCard
	solanaOnly.FixedPriceTerms = &FixedPriceTerms{
		UnitAmount:           "10.00",
		BillingIntervalHours: hours720,
		AccessDurationHours:  hours720,
		SellVia:              []catalog.SellVia{catalog.SellViaSolana},
	}
	gotSolana := BuyerPrices([]Price{solanaOnly, ccbillStandIn})
	if len(gotSolana) != 2 {
		t.Fatalf("solana-only own price should not hide live CCBill price, got %d", len(gotSolana))
	}

	// Same terms on different products must BOTH be kept.
	prodA := ProductID(uuid.New())
	prodB := ProductID(uuid.New())
	ownA := ownCard
	ownA.ProductID = prodA
	ccbillA := ccbillStandIn
	ccbillA.ProductID = prodA
	ccbillB := ccbillStandIn
	ccbillB.Key = "other-ccbill"
	ccbillB.ProductID = prodB

	gotMulti := BuyerPrices([]Price{ownA, ccbillA, ccbillB})
	if len(gotMulti) != 2 {
		t.Fatalf("expected ownA and ccbillB (different product) kept, got %d: %+v", len(gotMulti), gotMulti)
	}
	if gotMulti[0].Key != "pro-monthly" || gotMulti[1].Key != "other-ccbill" {
		t.Fatalf("unexpected multi-product buyer prices: %q, %q", gotMulti[0].Key, gotMulti[1].Key)
	}

	// BuyerPrices must strip internal subscriber counts and MRR.
	mrr := catalog.Decimal("199.90")
	withSubs := ownCard
	withSubs.Subscribers = &PriceSubscribers{Active: 10, PastDue: 2, MRR: &mrr}
	gotStripped := BuyerPrices([]Price{withSubs})
	if len(gotStripped) != 1 || gotStripped[0].Subscribers != nil {
		t.Fatalf("expected BuyerPrices to strip Subscribers, got %+v", gotStripped)
	}
}
