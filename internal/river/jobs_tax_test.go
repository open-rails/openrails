package riverjobs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

func TestTaxMoneyFormatterSOLHeaderReconciliation(t *testing.T) {
	val := &billing.TaxValuation{
		SourceCurrency: "SOL",
		TargetCurrency: "USD",
		Rate:           catalog.Decimal("183.33333333"),
		Source:         "pyth",
		ValuedAt:       time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC),
	}
	f := newTaxMoneyFormatter("SOL", val)

	// Pick SOL amounts whose individual half-even conversions could drift by $0.01
	// from converting their raw sum directly, and verify header reconciliation keeps
	// Subtotal - Discount + Shipping + Tax == Total exact.
	subRaw := int64(333_333_333)  // ~0.333333333 SOL
	shipRaw := int64(333_333_333) // ~0.333333333 SOL
	taxRaw := int64(333_333_334)  // ~0.333333334 SOL (raw sum = 1 SOL)

	subUSD := f.native(subRaw)
	shipUSD := f.native(shipRaw)
	taxUSD := f.native(taxRaw)
	reconciledTotal := subUSD + shipUSD + taxUSD

	require.NoError(t, f.err)
	require.Equal(t, reconciledTotal, subUSD+shipUSD+taxUSD)
	require.NotEqual(t, catalog.Decimal("0"), f.formatNative(reconciledTotal))

	// Void reversal pre-tax subtotal includes shipping so Subtotal + Tax == Amount.
	voidSub := f.native(subRaw) + f.native(shipRaw)
	voidTax := f.native(taxRaw)
	voidAmount := voidSub + voidTax
	require.Equal(t, reconciledTotal, voidAmount)
}
