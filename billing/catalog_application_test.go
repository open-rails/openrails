package billing_test

import (
	"testing"

	"github.com/open-rails/openrails/billing"
)

// The receipt names each object changed and each that failed, with why.
func TestCatalogApplicationReceiptString(t *testing.T) {
	pro := "pro"
	receipt := &billing.CatalogApplicationReceipt{
		ApplicationID: "cap_1", BaseRevision: 3, AppliedRevision: 5,
		Changes: []billing.CatalogChange{
			{Object: billing.CatalogObjectProduct, Key: "pro", Fields: []string{"display_name", "entitlements_spec"}, Revision: 4},
			{Object: billing.CatalogObjectPrice, Key: "monthly", ProductKey: &pro, Fields: []string{"unit_amount"}, Revision: 2},
		},
		Failed: []billing.CatalogFailure{
			{Object: billing.CatalogObjectPrice, Key: "quarterly", ProductKey: &pro, Message: "no Solana PSP configured"},
			{Object: billing.CatalogObjectMeter, Key: "tokens", Message: "meter_in_use"},
		},
		Warnings: []billing.CatalogWarning{
			{Key: "monthly", ProductKey: pro, Message: "Solana plan not published"},
		},
	}
	want := `cap_1: catalog revision 3 -> 5
  changed product pro (display_name, entitlements_spec), now revision 4
  changed price monthly of product pro (unit_amount), now revision 2
  applied price monthly of product pro with warning: Solana plan not published
  failed price quarterly of product pro: no Solana PSP configured
  failed meter tokens: meter_in_use
2 object(s) did not apply; the rest of the document did. Fix the file and apply it again.
`
	if got := receipt.String(); got != want {
		t.Fatalf("receipt =\n%s\nwant\n%s", got, want)
	}
	unchanged := &billing.CatalogApplicationReceipt{ApplicationID: "cap_2", BaseRevision: 5, AppliedRevision: 5}
	if got, want := unchanged.String(), "cap_2: catalog revision 5, nothing changed\n"; got != want {
		t.Fatalf("unchanged receipt = %q, want %q", got, want)
	}
	warned := &billing.CatalogApplicationReceipt{
		ApplicationID: "cap_3", BaseRevision: 5, AppliedRevision: 6,
		Warnings: []billing.CatalogWarning{
			{Key: "monthly", ProductKey: pro, Message: "Solana plan not published"},
		},
	}
	if got, want := warned.String(), "cap_3: catalog revision 5 -> 6\n  applied price monthly of product pro with warning: Solana plan not published\n"; got != want {
		t.Fatalf("warned receipt = %q, want %q", got, want)
	}
}
