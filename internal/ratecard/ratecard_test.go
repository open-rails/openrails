package ratecard

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

func TestPriceWireRoundTripMultiDimMatrix(t *testing.T) {
	wire := catalog.RatePrice{
		Model: catalog.ModelPerUnit,
		PerUnit: &catalog.PerUnitPrice{
			DivideBy: 1000,
			Round:    catalog.RoundUp,
			Matrix: &catalog.Matrix{
				Dimensions: []string{"model", "region"},
				Cells: map[string]catalog.MatrixCell{
					"gpt-4o|us-east": {UnitAmount: "0.005", MaximumAmount: "100"},
					"gpt-4o|*":       {UnitAmount: "0.008"},
				},
			},
		},
	}

	native, err := PriceFromWire(wire, 6)
	require.NoError(t, err)
	require.Equal(t, []string{"model", "region"}, native.PerUnit.Matrix.Dimensions)
	require.Equal(t, int64(5_000), native.PerUnit.Matrix.Cells["gpt-4o|us-east"].UnitAmount)
	require.Equal(t, int64(100_000_000), native.PerUnit.Matrix.Cells["gpt-4o|us-east"].MaximumAmount)
	require.Equal(t, int64(8_000), native.PerUnit.Matrix.Cells["gpt-4o|*"].UnitAmount)

	// Mutating wire slice does not alias native slice.
	wire.PerUnit.Matrix.Dimensions[0] = "mutated"
	require.Equal(t, "model", native.PerUnit.Matrix.Dimensions[0])

	back := PriceToWire(native, 6)
	require.Equal(t, []string{"model", "region"}, back.PerUnit.Matrix.Dimensions)
	require.Equal(t, catalog.Decimal("0.005"), back.PerUnit.Matrix.Cells["gpt-4o|us-east"].UnitAmount)
	require.Equal(t, catalog.Decimal("100"), back.PerUnit.Matrix.Cells["gpt-4o|us-east"].MaximumAmount)
	require.Equal(t, catalog.Decimal("0.008"), back.PerUnit.Matrix.Cells["gpt-4o|*"].UnitAmount)

	// Mutating native slice does not alias returned wire slice.
	native.PerUnit.Matrix.Dimensions[1] = "mutated"
	require.Equal(t, "region", back.PerUnit.Matrix.Dimensions[1])
}
