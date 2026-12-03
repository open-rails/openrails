package nmi

import (
	"math"
	"strings"

	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// TransactionAction is one Query API action of a transaction.
type TransactionAction struct {
	Type, Success, Amount string
}

// SaleReversed reports whether a transaction's approved sale was taken back:
// voided (condition canceled, or an approved void) or refunded in full. A
// reversed sale executed but paid nothing, so it is never payment evidence.
func SaleReversed(condition string, actions []TransactionAction) bool {
	if strings.EqualFold(strings.TrimSpace(condition), "canceled") {
		return true
	}
	var sold, refunded int64
	for _, a := range actions {
		if strings.TrimSpace(a.Success) != "1" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(a.Type)) {
		case "void":
			return true
		case "sale":
			if amt := amountCents(a.Amount); amt > 0 {
				sold += amt
			}
		case "refund", "credit":
			amt := amountCents(a.Amount)
			if amt < 0 {
				if amt == math.MinInt64 {
					continue
				}
				amt = -amt
			}
			refunded += amt
		}
	}
	return sold > 0 && refunded >= sold
}

// amountCents parses a Query API decimal amount ("9.99", "-9.99"); unparseable is 0.
func amountCents(s string) int64 {
	cents, err := moneyutil.DecimalToRailMinor("USD", s)
	if err != nil {
		return 0
	}
	return int64(cents)
}
