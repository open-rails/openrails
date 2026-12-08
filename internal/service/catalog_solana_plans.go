package service

import (
	"strings"

	"github.com/open-rails/openrails/billing"
)

// solanaPlanRefusal is why a recurring price of ours cannot sell on Solana, ""
// when it can: a recurring, USD, positive fixed price within the delegation
// program's 1-year period bound. On-chain Plan PDAs are minted lazily at
// subscribe time rather than during catalog writes.
func solanaPlanRefusal(req billing.CreatePriceParams) string {
	switch {
	case req.BillingIntervalHours == nil:
		return ""
	case *req.BillingIntervalHours <= 0 || *req.BillingIntervalHours > 8760:
		return "a Solana plan requires a billing interval between 1 and 8760 hours"
	case !strings.EqualFold(string(req.Currency), "USD"):
		return "a recurring Solana price bills in USD (USDC); SOL and other currencies sell one-time only"
	case !req.UnitAmount.Valid() || req.UnitAmount.Sign() <= 0:
		return "a Solana plan needs a positive amount"
	case req.CustomerAmount != nil || req.Quantity != nil:
		return "a Solana plan bills one fixed amount"
	}
	return ""
}
