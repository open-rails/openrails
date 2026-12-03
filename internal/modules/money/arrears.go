package money

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// ensureSettingsRowTx gives the customer's account in currency the given
// billing mode when no settings write chose one. No-op when one did.
func (s *MoneyService) ensureSettingsRowTx(ctx context.Context, q *gen.Queries, tenantID, customerID uuid.UUID, currency, mode string, now time.Time) error {
	// money_accounts references the customers row; this is the shared choke
	// point for settings writes.
	if err := ensureCustomer(ctx, q, tenantID, customerID); err != nil {
		return err
	}
	inserted, err := q.ChooseMoneyAccountBillingMode(ctx, gen.ChooseMoneyAccountBillingModeParams{
		MerchantID: tenantID, CustomerID: customerID, Currency: normalizeCurrency(currency),
		BillingMode: mode, Now: now,
	})
	if err != nil || inserted == 0 || mode != BillingModeArrears {
		return err
	}
	// The new credit terms can change the balance thresholds.
	return db.MarkBalanceChanged(ctx, q, tenantID, customerID, normalizeCurrency(currency))
}

// GetOutstandingOwed returns the customer's arrears exposure in currency, read
// O(1) from their balance row. The balance, not invoices, is the exposure
// source: every invoice line already has an owed_accrual leg.
func (s *MoneyService) GetOutstandingOwed(ctx context.Context, customer billing.CustomerID, currency string) (int64, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("money service not initialized")
	}
	if customer.IsZero() {
		return 0, fmt.Errorf("customer required")
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	cur := normalizeCurrency(currency)
	if IsMerchantUnit(cur) {
		return 0, nil // nothing is owed in a merchant's unit
	}
	if err := RequireBillingCurrency(cur); err != nil {
		return 0, err
	}
	var owed int64
	err = s.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		var e error
		owed, e = s.balances(s.db.Gen(ctx), tid.UUID()).Owed(ctx, customer.UUID(), cur)
		return e
	})
	return owed, err
}

func optionalString(v string) *string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	return &v
}
