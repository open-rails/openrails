package billing_test

import (
	"testing"

	"github.com/open-rails/openrails/billing"
)

// The receipt identifies each skipped object and the revisions involved.
func TestCatalogApplicationReceiptString(t *testing.T) {
	pro := "pro"
	expected, current := int64(1), int64(3)
	receipt := &billing.CatalogApplicationReceipt{
		ApplicationID: "cap_1", BaseRevision: 3, AppliedRevision: 5,
		Changes: []billing.CatalogChange{
			{Object: billing.CatalogObjectProduct, Key: "pro", Fields: []string{"display_name", "entitlements_spec"}, Revision: 4},
			{Object: billing.CatalogObjectPrice, Key: "monthly", ProductKey: &pro, Fields: []string{"unit_amount"}, Revision: 2},
		},
		Conflicts: []billing.CatalogConflict{
			{Object: billing.CatalogObjectPrice, Key: "yearly", ProductKey: &pro, ExpectedRevision: &expected, CurrentRevision: &current},
			{Object: billing.CatalogObjectMeter, Key: "tokens", CurrentRevision: &current},
		},
		Warnings: []billing.CatalogWarning{
			{Key: "quarterly", ProductKey: pro, Refused: true, Message: "no Solana PSP configured"},
			{Key: "monthly", ProductKey: pro, Message: "Solana plan not published"},
		},
	}
	want := `cap_1: catalog revision 3 -> 5
  changed product pro (display_name, entitlements_spec), now revision 4
  changed price monthly of product pro (unit_amount), now revision 2
  price yearly of product pro skipped (expected revision 1, current revision 3)
  meter tokens skipped (expected revision omitted, current revision 3)
  refused price quarterly of product pro: no Solana PSP configured
  applied price monthly of product pro with warning: Solana plan not published
2 object(s) skipped: revisions differ. Read the live catalog and reapply the intended changes.
1 price(s) refused and left out; the rest of the document applied. Fix the file and apply it again.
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
