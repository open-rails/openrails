package money

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"

	"github.com/google/uuid"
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

// moneyTransactionFromTransfer derives the public MoneyTransaction DTO from an
// immutable ledger transfer. Money out of the customer is negative; UpdatedAt
// == CreatedAt.
func moneyTransactionFromTransfer(r gen.BillingLedgerTransfer) *models.MoneyTransaction {
	amount := r.Amount
	txType := r.TransferType
	switch r.TransferType {
	case "credit_spend", "spend", "capture":
		amount = -amount
		txType = "withdrawal"
	case "owed_accrual":
		txType = "owed_accrual"
	case "owed_payment", "owed_repayment":
		amount = -amount
	case "credit_expire", "expire":
		amount = -amount
		txType = "expiry"
	case "credit_revoke", "credit_refund":
		amount = -amount
	case "usage_reversed":
		// Back to a lot's balance, or (no lot) less owed.
		if r.CreditGrantID == nil {
			amount = -amount
		}
	}
	// Every ledger transfer is posted.
	status := "posted"
	var customerID uuid.UUID
	if r.CustomerID != nil {
		customerID = *r.CustomerID
	}
	return &models.MoneyTransaction{
		ID:              r.ID,
		MerchantID:      r.MerchantID,
		CustomerID:      customerID,
		Currency:        r.Currency,
		Invoker:         derefStr(r.InvokerID),
		Resource:        r.Resource,
		Amount:          amount,
		TransactionType: txType,
		Status:          status,
		Source:          r.Source,
		SourceID:        &r.SourceID,
		InvoiceID:       r.InvoiceID,
		CreatedAt:       r.CreatedAt,
		UpdatedAt:       r.CreatedAt,
	}
}

// balanceTransactionFromTransfer is a customer's view of one ledger transfer:
// its type, and its amount signed as the change to the balance (to what is
// owed, for owed_ types).
func balanceTransactionFromTransfer(r gen.BillingLedgerTransfer) billing.BalanceTransaction {
	txType, amount := billing.BalanceTransactionType(r.TransferType), r.Amount
	switch r.TransferType {
	case "credit_refund":
		txType, amount = billing.BalanceTransactionRefund, -amount
	case "credit_refund_restore":
		txType = billing.BalanceTransactionRefundReversed
	case "credit_refund_funding":
		// A refund owes again the debt its lot's units repaid (repaid_owed);
		// undoing it repays that debt again.
		txType = billing.BalanceTransactionOwedReopened
		if r.Source != "repaid_owed" {
			txType, amount = billing.BalanceTransactionOwedRepayment, -amount
		}
	case "credit_spend":
		txType, amount = billing.BalanceTransactionSpend, -amount
	case "credit_expire":
		txType, amount = billing.BalanceTransactionExpire, -amount
	case "credit_revoke":
		txType, amount = billing.BalanceTransactionRevoke, -amount
	case "credit_reinstate":
		// A won dispute reinstating what its chargeback took reads as its restore.
		txType = billing.BalanceTransactionReinstate
		if strings.HasPrefix(r.Source, "revoked_credit_reinstate:") {
			txType = billing.BalanceTransactionRefundReversed
		}
	case "owed_payment", "owed_writeoff", "owed_repayment":
		amount = -amount
	case "usage_reversed":
		// A spend given back to its lot, or (no lot) usage owed taken back.
		txType = billing.BalanceTransactionSpend
		if r.CreditGrantID == nil {
			txType, amount = billing.BalanceTransactionOwedAccrual, -amount
		}
	}
	out := billing.BalanceTransaction{
		ID: billing.BalanceTransactionID(r.ID), Currency: catalog.Currency(r.Currency), Type: txType, Amount: amount,
		Invoker: r.InvokerID, Resource: r.Resource, Source: r.Source, SourceID: r.SourceID, CreatedAt: r.CreatedAt,
	}
	if r.CustomerID != nil {
		out.CustomerID = billing.CustomerID(*r.CustomerID)
	}
	if r.CreditGrantID != nil {
		grant := billing.CreditGrantID(*r.CreditGrantID)
		out.CreditGrantID = &grant
	}
	return out
}

func settingsFromGen(r gen.BillingMoneySetting) *models.MoneyAccount {
	return &models.MoneyAccount{
		MerchantID:           r.MerchantID,
		CustomerID:           r.CustomerID,
		Currency:             r.Currency,
		BillingMode:          r.BillingMode,
		DefaultPaymentMethod: r.DefaultPaymentMethodID,
		CreditLimitAmount:    r.CreditLimitAmount,
		TrustLevel:           r.Tier,
		CollectionRevokedAt:  r.CollectionRevokedAt,
		CreatedAt:            r.CreatedAt,
		UpdatedAt:            r.UpdatedAt,
	}
}
