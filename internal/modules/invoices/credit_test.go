package invoices

import (
	"testing"

	"github.com/open-rails/openrails/internal/db/gen"
)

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
