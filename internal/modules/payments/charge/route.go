package charge

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
)

// ErrNoRoute: no single live PSP of the card's rail reaches the custodian
// holding it.
var ErrNoRoute = errors.New("no single PSP can charge this card")

// RoutePSP picks the PSP a charge on method goes through when no obligation
// names one: the PSP holding a PSP-held card, else the one live PSP of its
// rail that reaches its custodian.
func RoutePSP(ctx context.Context, custody *merchants.Service, method gen.BillingPaymentMethod) (uuid.UUID, error) {
	return route(ctx, custody, method.MerchantID, method.Rail, method.Custodian, method.PspID, method.CustodianID)
}

// RouteCard is RoutePSP for a card already read.
func RouteCard(ctx context.Context, custody *merchants.Service, merchantID uuid.UUID, card *models.PaymentMethod) (uuid.UUID, error) {
	custodian := models.CustodianPSP
	if card.CustodianHeld() {
		custodian = card.Custodian
	}
	return route(ctx, custody, merchantID, string(card.Rail), custodian, card.PspID, card.CustodianID)
}

func route(ctx context.Context, custody *merchants.Service, merchantID uuid.UUID, rail, custodian string, pspID, custodianID *uuid.UUID) (uuid.UUID, error) {
	if custodian == models.CustodianPSP {
		if pspID == nil {
			return uuid.Nil, ErrNoRoute
		}
		return *pspID, nil
	}
	if custodianID == nil || custody == nil {
		return uuid.Nil, ErrNoRoute
	}
	psps, err := custody.CustodianRoutePSPs(ctx, billing.MerchantID(merchantID), rail, *custodianID)
	if err != nil {
		return uuid.Nil, err
	}
	if len(psps) != 1 {
		return uuid.Nil, ErrNoRoute
	}
	return psps[0], nil
}
