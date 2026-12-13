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
