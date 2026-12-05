package ledger

import (
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

// A grant's source id filters as a WalletGrant shows it: a bought grant's
// payment reference finds the bare id it is stored as, and a caller's key
// is itself.
func TestSourceIDFiltersAsShown(t *testing.T) {
	payment := uuid.Must(uuid.NewV7())
	shown := *sourceRef(Purchase, ptr(payment.String()))
	if shown != billing.PaymentID(payment).String() {
		t.Fatalf("a bought grant shows %q, want its payment's reference", shown)
	}
	if got := storedSourceID(shown); got != payment.String() {
		t.Errorf("filtering by %q reads %q, want the stored %q", shown, got, payment.String())
	}
	if got := storedSourceID("promo-2026"); got != "promo-2026" {
		t.Errorf("a caller's key reads %q", got)
	}
}
