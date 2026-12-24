package ledger

import (
	"slices"
	"testing"

	"github.com/open-rails/openrails/internal/db/gen"
)

func TestPurchasedCreditClaims(t *testing.T) {
	tax := int64(1_000_000)
	known := gen.ListPurchasedCreditReversalsRow{Amount: -6_000_000, TaxReversedAmount: &tax}
	unknown := gen.ListPurchasedCreditReversalsRow{Amount: -6_000_000}
	halfWithdrawn := known
	halfWithdrawn.Withdrawn = 5_000_000
	grant := gen.BillingCreditGrant{Amount: 10_000_000, PaidAmount: 10_000_000}
	invoice := gen.BillingInvoice{Currency: "USD", Total: 12_000_000, TaxAmount: 2_000_000}
	for _, tc := range []struct {
		name   string
		rows   []gen.ListPurchasedCreditReversalsRow
		want   int64
		claims []int64
	}{
		{"recorded tax", []gen.ListPurchasedCreditReversalsRow{known}, 5_000_000, []int64{5_000_000}},
		{"observed without tax", []gen.ListPurchasedCreditReversalsRow{unknown}, 5_000_000, []int64{5_000_000}},
		{"full reversal after one withdrawal", []gen.ListPurchasedCreditReversalsRow{halfWithdrawn, unknown}, 5_000_000, []int64{0, 5_000_000}},
		{"credit returned after full reversal", []gen.ListPurchasedCreditReversalsRow{known, unknown}, 10_000_000, []int64{5_000_000, 5_000_000}},
		{"already withdrawn", []gen.ListPurchasedCreditReversalsRow{halfWithdrawn}, 0, []int64{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims, got := purchasedCreditClaims(grant, tc.rows, invoice)
			if got != tc.want {
				t.Fatalf("credit shortfall = %d, want %d", got, tc.want)
			}
			if !slices.Equal(claims, tc.claims) {
				t.Fatalf("per-refund claims = %v, want %v", claims, tc.claims)
			}
		})
	}
}

func TestCreditFunding(t *testing.T) {
	line := gen.BillingInvoiceLine{
		Amount: 13_200, DiscountAmount: 1_200, TaxInclusiveAmount: 2_000,
	}
	if got := creditFunding(line); got != 10_000 {
		t.Fatalf("paid basis = %d, want 10000", got)
	}
	line.TaxAmount, line.TaxInclusiveAmount = 2_400, 0
	if got := creditFunding(line); got != 12_000 {
		t.Fatalf("paid basis = %d, want 12000", got)
	}
}
