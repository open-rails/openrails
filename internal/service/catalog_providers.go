package service

import (
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// OpenRails writes no provider catalog: our prices are billed by OpenRails
// (with Solana Plan PDAs minted lazily at subscribe time), and provider prices
// are read from their provider.

// ErrPriceNotSellable refuses a price none of its methods can sell.
var ErrPriceNotSellable = apperr.New(http.StatusBadRequest, billing.CodePriceNotSellable, "no PSP can sell this price")
