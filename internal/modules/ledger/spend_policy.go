package ledger

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
)

// Billing modes.
const (
	BillingModePrepaid = "prepaid"
	BillingModeArrears = "arrears"
)

// GetAccountSettings returns the stored settings for (customer, currency), or the
// implicit prepaid policy when none exists (never nil, never an error for a
// missing row).
func (s *Service) GetAccountSettings(ctx context.Context, customer billing.CustomerID, currency string) (*models.ReceivableTerms, error) {
	return s.getAccountSettings(ctx, customer, currency)
}

// getAccountSettings is the currency-aware form.
func (s *Service) getAccountSettings(ctx context.Context, customer billing.CustomerID, currency string) (*models.ReceivableTerms, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("money service not initialized")
	}
	cur := normalizeCurrency(currency)
	tid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	tenantID := tid.UUID()
	// A merchant's unit is prepaid, with no credit line: its settings are
	// the defaults.
	if IsMerchantUnit(cur) {
		return &models.ReceivableTerms{MerchantID: tenantID, CustomerID: customer.UUID(), Currency: cur, BillingMode: BillingModePrepaid}, nil
	}
	// Account settings require a registered billing currency.
	if err := RequireBillingCurrency(cur); err != nil {
		return nil, err
	}
	row, err := s.db.Gen(ctx).GetReceivable(ctx, gen.GetReceivableParams{
		MerchantID: tenantID, CustomerID: customer.UUID(), Currency: cur,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		row, err = gen.BillingReceivable{MerchantID: tenantID, CustomerID: customer.UUID(), Currency: cur}, nil
	}
	if err != nil {
		return nil, err
	}
	return s.usagePolicySettings(ctx, row)
}
