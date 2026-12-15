package catalogrules

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/ratecard"
)

func TestValidateUsagePriceRejectsTieredFlatAmount(t *testing.T) {
	ten := 10 * catalog.Unit
	hundred := 100 * catalog.Unit

	cases := []struct {
		name    string
		price   ratecard.RatePrice
		wantErr bool
	}{
		{
			name: "graduated zero flat descending",
			price: ratecard.RatePrice{
				Model: catalog.ModelTiered,
				Tiered: &ratecard.TieredPrice{
					Mode: catalog.TierModeGraduated,
					Tiers: []ratecard.RateTier{
						{UpTo: &ten, UnitAmount: 100},
						{UnitAmount: 50},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "graduated zero flat rising",
			price: ratecard.RatePrice{
				Model: catalog.ModelTiered,
				Tiered: &ratecard.TieredPrice{
					Mode: catalog.TierModeGraduated,
					Tiers: []ratecard.RateTier{
						{UpTo: &ten, UnitAmount: 50},
						{UnitAmount: 100},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "graduated first tier flat amount rejected",
			price: ratecard.RatePrice{
				Model: catalog.ModelTiered,
				Tiered: &ratecard.TieredPrice{
					Mode: catalog.TierModeGraduated,
					Tiers: []ratecard.RateTier{
						{UpTo: &ten, UnitAmount: 10_000, FlatAmount: 10_000_000},
						{UnitAmount: 5_000},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "graduated zero unit with flat amount rejected",
			price: ratecard.RatePrice{
				Model: catalog.ModelTiered,
				Tiered: &ratecard.TieredPrice{
					Mode: catalog.TierModeGraduated,
					Tiers: []ratecard.RateTier{
						{UpTo: &ten, UnitAmount: 0, FlatAmount: 10_000_000},
						{UnitAmount: 500},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "graduated later tier flat amount rejected",
			price: ratecard.RatePrice{
				Model: catalog.ModelTiered,
				Tiered: &ratecard.TieredPrice{
					Mode: catalog.TierModeGraduated,
					Tiers: []ratecard.RateTier{
						{UpTo: &ten, UnitAmount: 100},
						{UpTo: &hundred, UnitAmount: 50, FlatAmount: 1_000},
						{UnitAmount: 25},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "volume zero flat discount accepted",
			price: ratecard.RatePrice{
				Model: catalog.ModelTiered,
				Tiered: &ratecard.TieredPrice{
					Mode: catalog.TierModeVolume,
					Tiers: []ratecard.RateTier{
						{UpTo: &ten, UnitAmount: 100},
						{UnitAmount: 50},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "volume flat amount rejected",
			price: ratecard.RatePrice{
				Model: catalog.ModelTiered,
				Tiered: &ratecard.TieredPrice{
					Mode: catalog.TierModeVolume,
					Tiers: []ratecard.RateTier{
						{UpTo: &ten, UnitAmount: 100, FlatAmount: 500},
						{UnitAmount: 50},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "volume rising unit amount rejected",
			price: ratecard.RatePrice{
				Model: catalog.ModelTiered,
				Tiered: &ratecard.TieredPrice{
					Mode: catalog.TierModeVolume,
					Tiers: []ratecard.RateTier{
						{UpTo: &ten, UnitAmount: 50},
						{UnitAmount: 100},
					},
				},
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateUsagePrice("metered price", &tc.price)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateMatrixAndDimensions(t *testing.T) {
	matrixPrice := func(dims []string, cells map[string]ratecard.MatrixCell) ratecard.RatePrice {
		return ratecard.RatePrice{
			Model:   catalog.ModelPerUnit,
			PerUnit: &ratecard.PerUnitPrice{Matrix: &ratecard.Matrix{Dimensions: dims, Cells: cells}},
		}
	}

	t.Run("valid matrices", func(t *testing.T) {
		p1 := matrixPrice([]string{" model "}, map[string]ratecard.MatrixCell{"gpt-4o": {UnitAmount: 5}})
		require.NoError(t, ValidateRatePrice("p1", &p1))
		require.Equal(t, []string{"model"}, p1.PerUnit.Matrix.Dimensions)

		p2 := matrixPrice([]string{"model", "region"}, map[string]ratecard.MatrixCell{
			"gpt-4o|us-east": {UnitAmount: 5, MaximumAmount: 100},
			"gpt-4o|*":       {UnitAmount: 8},
			`a\|b|c\\d`:      {UnitAmount: 10},
		})
		require.NoError(t, ValidateRatePrice("p2", &p2))

		dims8 := []string{"d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8"}
		p8 := matrixPrice(dims8, map[string]ratecard.MatrixCell{"a|b|c|d|e|f|g|h": {UnitAmount: 1}})
		require.NoError(t, ValidateRatePrice("p8", &p8))
	})

	t.Run("invalid matrices", func(t *testing.T) {
		cases := []struct {
			name    string
			price   ratecard.RatePrice
			wantErr string
		}{
			{
				name:    "no dimensions",
				price:   matrixPrice(nil, map[string]ratecard.MatrixCell{"a": {UnitAmount: 1}}),
				wantErr: "at least one dimension",
			},
			{
				name:    "more than max dimensions",
				price:   matrixPrice([]string{"d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8", "d9"}, map[string]ratecard.MatrixCell{"a|b|c|d|e|f|g|h|i": {UnitAmount: 1}}),
				wantErr: "at most 8 dimensions",
			},
			{
				name:    "empty dimension name",
				price:   matrixPrice([]string{"model", "  "}, map[string]ratecard.MatrixCell{"a|b": {UnitAmount: 1}}),
				wantErr: "non-empty",
			},
			{
				name:    "duplicate dimension name",
				price:   matrixPrice([]string{"model", " model "}, map[string]ratecard.MatrixCell{"a|b": {UnitAmount: 1}}),
				wantErr: `duplicate matrix dimension "model"`,
			},
			{
				name:    "no cells",
				price:   matrixPrice([]string{"model"}, nil),
				wantErr: "at least one cell",
			},
			{
				name:    "wrong cell arity too few",
				price:   matrixPrice([]string{"model", "region"}, map[string]ratecard.MatrixCell{"gpt-4o": {UnitAmount: 1}}),
				wantErr: "has 1 dimension values, want 2",
			},
			{
				name:    "wrong cell arity too many",
				price:   matrixPrice([]string{"model"}, map[string]ratecard.MatrixCell{"gpt-4o|us-east": {UnitAmount: 1}}),
				wantErr: "has 2 dimension values, want 1",
			},
			{
				name:    "empty cell segment",
				price:   matrixPrice([]string{"model", "region"}, map[string]ratecard.MatrixCell{"gpt-4o|": {UnitAmount: 1}}),
				wantErr: "empty segment",
			},
			{
				name:    "trailing lone backslash",
				price:   matrixPrice([]string{"model"}, map[string]ratecard.MatrixCell{`gpt-4o\`: {UnitAmount: 1}}),
				wantErr: "trailing escape",
			},
			{
				name:    "invalid escape sequence",
				price:   matrixPrice([]string{"model"}, map[string]ratecard.MatrixCell{`gpt-4o\x`: {UnitAmount: 1}}),
				wantErr: "invalid escape",
			},
			{
				name:    "negative unit amount",
				price:   matrixPrice([]string{"model"}, map[string]ratecard.MatrixCell{"gpt-4o": {UnitAmount: -1}}),
				wantErr: "must be >= 0",
			},
			{
				name:    "negative maximum amount",
				price:   matrixPrice([]string{"model"}, map[string]ratecard.MatrixCell{"gpt-4o": {UnitAmount: 1, MaximumAmount: -1}}),
				wantErr: "must be >= 0",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := ValidateRatePrice("metered price", &tc.price)
				require.ErrorContains(t, err, tc.wantErr)
			})
		}
	})

	t.Run("ValidateDimensions checks all matrix dimensions", func(t *testing.T) {
		meterDims := map[string]string{"model": "model", "region": "$.meta.region"}
		okPrice := matrixPrice([]string{"model", "region"}, map[string]ratecard.MatrixCell{"gpt-4o|us-east": {UnitAmount: 1}})
		require.NoError(t, ValidateDimensions("price", meterDims, nil, &okPrice))

		badPrice := matrixPrice([]string{"model", "tier"}, map[string]ratecard.MatrixCell{"gpt-4o|pro": {UnitAmount: 1}})
		err := ValidateDimensions("price", meterDims, nil, &badPrice)
		require.ErrorContains(t, err, `matrix dimension "tier" is not one of the meter's dimensions`)
	})
}
