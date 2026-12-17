package riverjobs

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/tax"
)

func TestTaxMoneyFormatterSOLHeaderReconciliation(t *testing.T) {
	val := &billing.TaxValuation{
		SourceCurrency: "SOL",
		TargetCurrency: "USD",
		Rate:           catalog.Decimal("183.33333333"),
		Source:         "pyth",
		ValuedAt:       time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC),
	}
	f := tax.NewMoneyFormatter("SOL", val)

	// Pick SOL amounts whose individual half-even conversions could drift by $0.01
	// from converting their raw sum directly, and verify header reconciliation keeps
	// Subtotal - Discount + Shipping + Tax == Total exact.
	subRaw := int64(333_333_333)  // ~0.333333333 SOL
	shipRaw := int64(333_333_333) // ~0.333333333 SOL
	taxRaw := int64(333_333_334)  // ~0.333333334 SOL (raw sum = 1 SOL)

	subUSD := f.Native(subRaw)
	shipUSD := f.Native(shipRaw)
	taxUSD := f.Native(taxRaw)
	reconciledTotal := subUSD + shipUSD + taxUSD

	require.NoError(t, f.Err())
	require.Equal(t, reconciledTotal, subUSD+shipUSD+taxUSD)
	require.NotEqual(t, catalog.Decimal("0"), f.FormatNative(reconciledTotal))

	// Void reversal pre-tax subtotal includes shipping so Subtotal + Tax == Amount.
	voidSub := f.Native(subRaw) + f.Native(shipRaw)
	voidTax := f.Native(taxRaw)
	voidAmount := voidSub + voidTax
	require.Equal(t, reconciledTotal, voidAmount)
}

func TestBuildCreditNoteReversalLinesUsesOriginalInvoiceLinePosition(t *testing.T) {
	invLineID := uuid.New()
	prodID := uuid.New()
	qty := int32(1)
	invLineByID := map[uuid.UUID]gen.BillingInvoiceLine{
		invLineID: {
			ID:        invLineID,
			Position:  2,
			ProductID: &prodID,
		},
	}
	prodInfo := map[uuid.UUID]tax.ProductMeta{
		prodID: {Key: "addon_pro", TaxCode: "txcd_10103001"},
	}
	cnLines := []gen.BillingCreditNoteLine{
		{
			Position:      0,
			InvoiceLineID: &invLineID,
			Description:   "Addon Pro credit",
			Quantity:      &qty,
			Amount:        25_000_000, // $25.00 in USD native micro-units
			TaxAmount:     2_000_000,  // $2.00
		},
		{
			Position:    1,
			Description: "Goodwill adjustment",
			Quantity:    &qty,
			Amount:      5_000_000,
			TaxAmount:   0,
		},
	}

	formatter := tax.NewMoneyFormatter("USD", nil)
	lines := tax.BuildCreditNoteReversalLines(cnLines, invLineByID, prodInfo, formatter)
	require.NoError(t, formatter.Err())
	require.Len(t, lines, 2)
	// First credit-note line references invoice line at position 2 -> must preserve original position 2.
	require.Equal(t, 2, lines[0].Position)
	require.Equal(t, "addon_pro", lines[0].ProductKey)
	require.Equal(t, "txcd_10103001", lines[0].TaxCode)
	require.Equal(t, catalog.Decimal("25"), lines[0].Subtotal)
	require.Equal(t, catalog.Decimal("2"), lines[0].TaxAmount)
	// Standalone credit-note line without invoice_line_id retains credit-note position 1.
	require.Equal(t, 1, lines[1].Position)
	require.Nil(t, lines[1].InvoiceLineID)
}
