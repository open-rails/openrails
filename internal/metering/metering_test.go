package metering

import (
	"errors"
	"testing"
	"time"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestUnitsAndMeasure(t *testing.T) {
	m := Meter{Key: "tokens", EventType: "llm", ValueProperty: "tokens", Aggregation: catalog.AggregationSum}
	meters := map[string]Meter{"tokens": m}
	def := Definition{Key: "monthly_tokens", Meter: "tokens"}

	got, err := Units(def, meters, Usage{EventType: "llm", Properties: map[string]any{"tokens": 5}})
	if err != nil {
		t.Fatalf("Units unexpected error: %v", err)
	}
	if got != 5*catalog.Unit {
		t.Fatalf("Units = %d, want %d", got, 5*catalog.Unit)
	}

	got, err = Units(def, meters, Usage{EventType: "other", Properties: map[string]any{"tokens": 5}})
	if err != nil || got != 0 {
		t.Fatalf("Units mismatched event = (%d, %v), want (0, nil)", got, err)
	}

	card := catalog.MeteredPrice{
		Meter: "tokens",
		MeteredTerms: catalog.MeteredTerms{
			Pricing: catalog.RatePrice{
				Model: catalog.ModelPerUnit,
				PerUnit: &catalog.PerUnitPrice{
					Matrix: &catalog.Matrix{
						Dimensions: []string{"model"},
						Cells:      map[string]catalog.MatrixCell{"gpt": {UnitAmount: "1"}},
					},
				},
			},
		},
	}
	q, cell, counted, err := Measure(m, card, Usage{EventType: "llm", Properties: map[string]any{"tokens": 3, "model": "gpt"}})
	if err != nil || !counted || cell != "gpt" || q != 3*catalog.Unit {
		t.Fatalf("Measure = (%d, %q, %v, %v), want (%d, gpt, true, nil)", q, cell, counted, err, 3*catalog.Unit)
	}
	_, _, _, err = Measure(m, card, Usage{EventType: "llm", Properties: map[string]any{"tokens": 3, "model": "unknown"}})
	if err == nil {
		t.Fatal("Measure expected error for unpriced matrix cell")
	}
	wrapped := UnderUsage(err)
	var coded *apperr.Error
	if !errors.As(wrapped, &coded) || coded.Param != "usage.properties.model" {
		t.Fatalf("UnderUsage param = %v, want usage.properties.model", wrapped)
	}
}

func TestMeasureMultiDimensionMatrix(t *testing.T) {
	m := Meter{
		Key:           "tokens",
		EventType:     "llm",
		ValueProperty: "tokens",
		Aggregation:   catalog.AggregationSum,
		Dimensions:    map[string]string{"model": "model", "region": "$.meta.region"},
	}
	card := catalog.MeteredPrice{
		Meter: "tokens",
		MeteredTerms: catalog.MeteredTerms{
			Pricing: catalog.RatePrice{
				Model: catalog.ModelPerUnit,
				PerUnit: &catalog.PerUnitPrice{
					Matrix: &catalog.Matrix{
						Dimensions: []string{"model", "region"},
						Cells: map[string]catalog.MatrixCell{
							"gpt-4o|us-east": {UnitAmount: "1"},
							"gpt-4o|*":       {UnitAmount: "2"},
							"*|eu-west":      {UnitAmount: "3"},
						},
					},
				},
			},
		},
	}

	// Exact 2D match.
	q, cell, counted, err := Measure(m, card, Usage{
		EventType:  "llm",
		Properties: map[string]any{"tokens": 4, "model": "gpt-4o", "meta": map[string]any{"region": "us-east"}},
	})
	if err != nil || !counted || cell != "gpt-4o|us-east" || q != 4*catalog.Unit {
		t.Fatalf("exact Measure = (%d, %q, %v, %v), want (%d, gpt-4o|us-east, true, nil)", q, cell, counted, err, 4*catalog.Unit)
	}

	// Left-to-right tie-break: "gpt-4o|*" beats "*|eu-west".
	q, cell, counted, err = Measure(m, card, Usage{
		EventType:  "llm",
		Properties: map[string]any{"tokens": 2, "model": "gpt-4o", "meta": map[string]any{"region": "eu-west"}},
	})
	if err != nil || !counted || cell != "gpt-4o|*" || q != 2*catalog.Unit {
		t.Fatalf("tie-break Measure = (%d, %q, %v, %v), want (%d, gpt-4o|*, true, nil)", q, cell, counted, err, 2*catalog.Unit)
	}

	// Missing region falls back to "gpt-4o|*".
	_, cell, counted, err = Measure(m, card, Usage{
		EventType:  "llm",
		Properties: map[string]any{"tokens": 1, "model": "gpt-4o"},
	})
	if err != nil || !counted || cell != "gpt-4o|*" {
		t.Fatalf("missing-dim wildcard Measure = (%q, %v, %v), want (gpt-4o|*, true, nil)", cell, counted, err)
	}

	// Unpriced combination returns usage_not_priced naming first dimension when both present.
	_, _, _, err = Measure(m, card, Usage{
		EventType:  "llm",
		Properties: map[string]any{"tokens": 1, "model": "claude", "meta": map[string]any{"region": "ap-south"}},
	})
	var coded *apperr.Error
	if !errors.As(err, &coded) || coded.Code != "usage_not_priced" || coded.Param != "properties.model" {
		t.Fatalf("unpriced Measure err = %v, want usage_not_priced on properties.model", err)
	}

	// Unpriced with missing second dimension points Param to the missing field.
	_, _, _, err = Measure(m, card, Usage{
		EventType:  "llm",
		Properties: map[string]any{"tokens": 1, "model": "claude"},
	})
	if !errors.As(err, &coded) || coded.Code != "usage_not_priced" || coded.Param != "properties.meta.region" {
		t.Fatalf("missing second dim err = %v, want usage_not_priced on properties.meta.region", err)
	}
}

func TestRateLevel(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if got := RateLevel(60, 60, 60, at, at.Add(30*time.Second)); got != 30 {
		t.Fatalf("RateLevel half window = %d, want 30", got)
	}
	if got := RateLevel(60, 60, 60, at, at.Add(60*time.Second)); got != 0 {
		t.Fatalf("RateLevel full window = %d, want 0", got)
	}
	if got := RateLevel(100, 60, 60, at, at.Add(2*time.Minute)); got != 40 {
		t.Fatalf("RateLevel capped drain = %d, want 40", got)
	}
	if got := RateLevel(30, 60, 60, at, at.Add(-time.Second)); got != 30 {
		t.Fatalf("RateLevel backwards time = %d, want 30", got)
	}
}
