package money

import (
	"encoding/json"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// Mapping helpers between sqlc-generated row types (internal/db/gen) and the
// domain models this service returns: gen types never leak out of the package.

func fromJSONBC[T any](b []byte, dst *T, col string) error {
	if len(b) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return fmt.Errorf("money: decode %s: %w", col, err)
	}
	return nil
}

func toJSONBC[M ~map[string]V, V any](m M) ([]byte, error) {
	if m == nil {
		return nil, nil
	}
	return json.Marshal(m)
}

// moneyTransactionFrom is the MoneyTransaction view of a balance movement:
// money out of the customer is negative; UpdatedAt == CreatedAt.
func moneyTransactionFrom(r gen.BillingBalanceTransaction) *models.MoneyTransaction {
	amount, txType := r.Amount, r.Type
	switch r.Type {
	case "spend":
		if r.Amount < 0 {
			txType = "withdrawal"
		}
	case "expire":
		txType = "expiry"
	case "refund":
		txType = "credit_refund"
	case "owed_accrual", "owed_payment", "owed_writeoff", "owed_reopened":
		amount = r.Owed
	}
	return &models.MoneyTransaction{
		ID:              r.ID,
		MerchantID:      r.MerchantID,
		CustomerID:      r.CustomerID,
		Currency:        r.Currency,
		Invoker:         derefStr(r.Invoker),
		Resource:        r.Resource,
		Amount:          amount,
		TransactionType: txType,
		Status:          "posted",
		Source:          r.Source,
		SourceID:        &r.SourceID,
		InvoiceID:       r.InvoiceID,
		CreatedAt:       r.CreatedAt,
		UpdatedAt:       r.CreatedAt,
	}
}

// balanceTransactionFrom is a customer's view of one balance movement: its
// type, and its amount signed as the change to the balance (to what is owed,
// for owed_ types; both for owed_repayment).
func balanceTransactionFrom(r gen.BillingBalanceTransaction) billing.BalanceTransaction {
	amount := r.Amount
	switch r.Type {
	case "owed_accrual", "owed_payment", "owed_writeoff", "owed_reopened":
		amount = r.Owed
	}
	out := billing.BalanceTransaction{
		ID: billing.BalanceTransactionID(r.ID), CustomerID: billing.CustomerID(r.CustomerID), Currency: catalog.Currency(r.Currency),
		Type: billing.BalanceTransactionType(r.Type), Amount: amount,
		Invoker: r.Invoker, Resource: r.Resource, Source: r.Source, SourceID: r.SourceID, CreatedAt: r.CreatedAt,
	}
	if r.LotID != nil {
		grant := billing.CreditGrantID(*r.LotID)
		out.CreditGrantID = &grant
	}
	return out
}

func settingsFromGen(r gen.BillingMoneyAccount) *models.MoneyAccount {
	return &models.MoneyAccount{
		MerchantID:           r.MerchantID,
		CustomerID:           r.CustomerID,
		Currency:             r.Currency,
		BillingMode:          billingMode(r),
		DefaultPaymentMethod: r.DefaultPaymentMethodID,
		CreditLimitAmount:    ownCreditLimit(r),
		TrustLevel:           r.AssignedTier,
		CollectionRevokedAt:  r.CollectionRevokedAt,
		CreatedAt:            r.CreatedAt,
		UpdatedAt:            r.UpdatedAt,
	}
}

// billingMode is an account's billing mode: prepaid until a settings write
// chooses one.
func billingMode(r gen.BillingMoneyAccount) string {
	if r.BillingMode == nil {
		return BillingModePrepaid
	}
	return *r.BillingMode
}

// ownCreditLimit is the account's own credit line, 0 when it follows its
// policy.
func ownCreditLimit(r gen.BillingMoneyAccount) int64 {
	if r.CreditLimitAmount == nil {
		return 0
	}
	return *r.CreditLimitAmount
}
