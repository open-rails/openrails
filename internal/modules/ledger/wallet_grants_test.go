package ledger

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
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

func TestIssueValidateAllowsClosedLoopRealCurrencyAndUnits(t *testing.T) {
	base := Issue{
		Customer: uuid.Must(uuid.NewV7()),
		Currency: "USD",
		Amount:   10_000_000,
		Funding:  Grant,
		Source:   "support",
		Invoker:  "staff",
	}
	require.NoError(t, base.validate(), "closed-loop USD billing credit grant is allowed")

	unitGrant := base
	unitGrant.Currency = "TOKENS"
	require.NoError(t, unitGrant.validate(), "merchant-unit grant is allowed")

	badCurrency := base
	badCurrency.Currency = "not-a-currency!"
	require.Error(t, badCurrency.validate())
}

func TestWalletAvailableClampAndEstimatedUnbilledDue(t *testing.T) {
	// Real currency: $5 balance, $8 pending + $2 accrued -> available clamps to 0, estimated unbilled due = $5.
	bal := models.MoneyBalance{Balance: 5_000_000, Pending: 8_000_000, Accrued: 2_000_000}
	require.Equal(t, int64(0), max(bal.Available(), 0))
	require.Equal(t, int64(5_000_000), max(satSub(bal.Unposted(), bal.Balance), 0))

	// Virtual unit with overdraft: 100 balance, 30 overdraft, 20 pending -> available = 50.
	unitBal := models.MoneyBalance{Balance: 100, Overdraft: 30, Pending: 20}
	require.Equal(t, int64(50), max(unitBal.Available(), 0))

	// Virtual unit overdraft exceeds balance -> clamps to 0 (never negative).
	overdrawn := models.MoneyBalance{Balance: 0, Overdraft: 40, Pending: 10}
	require.Equal(t, int64(0), max(overdrawn.Available(), 0))
}
