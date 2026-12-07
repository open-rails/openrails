package ledger

import (
	"encoding/json"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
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

// walletTransactionFrom is a customer's view of one wallet movement: its
// type, its amount signed as the change to the wallet, and the balance after.
func walletTransactionFrom(reg currency.Registry, r gen.BillingWalletTransaction) (billing.CreditTransaction, error) {
	w := moneyutil.Wire{Reg: reg}
	out := billing.CreditTransaction{
		ID: billing.CreditTransactionID(r.ID), CustomerID: billing.CustomerID(r.CustomerID), Currency: catalog.Currency(r.Currency),
		Type: billing.CreditTransactionType(r.Type), Amount: w.Amount(r.Amount, r.Currency), EndingBalance: w.Amount(r.EndingBalance, r.Currency), CreditGrantID: billing.CreditGrantID(r.GrantID),
		Invoker: r.Invoker, Resource: r.Resource, Source: r.Source, SourceID: r.SourceID, CreatedAt: r.CreatedAt,
	}
	if r.InvoiceID != nil {
		invoice := billing.InvoiceID(*r.InvoiceID)
		out.InvoiceID = &invoice
	}
	return out, w.Err
}

func settingsFromGen(r gen.BillingReceivable) *models.ReceivableTerms {
	return &models.ReceivableTerms{
		MerchantID:  r.MerchantID,
		CustomerID:  r.CustomerID,
		Currency:    r.Currency,
		BillingMode: billingMode(r),
		CreditLimit: ownCreditLimit(r),
		CreatedAt:   r.CreatedAt,
		UpdatedAt:   r.UpdatedAt,
	}
}

// billingMode is a receivable's billing mode: prepaid until a settings write
// chooses one.
func billingMode(r gen.BillingReceivable) string {
	if r.BillingMode == nil {
		return BillingModePrepaid
	}
	return *r.BillingMode
}

// ownCreditLimit is the receivable's own credit line, 0 when it follows its
// policy.
func ownCreditLimit(r gen.BillingReceivable) int64 {
	if r.CreditLimit == nil {
		return 0
	}
	return *r.CreditLimit
}
