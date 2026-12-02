package charge

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ErrPSPCannotCharge refuses a charge through a PSP the card's record does not
// let charge it, before any provider call: a card in a PSP's own vault is
// charged by that PSP alone.
var ErrPSPCannotCharge = apperr.New(http.StatusConflict, billing.CodePaymentMethodPSPMismatch, "the card's vault does not let this PSP charge it; add the card on this PSP")

// ErrNoRoute: no single live PSP of the card's rail reaches the custodian
// holding it.
var ErrNoRoute = errors.New("no single PSP can charge this card")

// Chargers are the PSPs that may charge card, from its record: the PSP whose
// own vault holds it, else every PSP of the merchant, archived or not, on a
// rail its neutral vault reaches and in the vault's money class. Routing,
// renewals, dunning, retries and card moves ask it (MayCharge).
func Chargers(ctx context.Context, q *gen.Queries, card gen.BillingPaymentMethod) ([]uuid.UUID, error) {
	if card.PspID != nil {
		return []uuid.UUID{*card.PspID}, nil
	}
	vault, custodian, err := neutralVault(ctx, q, card)
	if err != nil {
		return nil, err
	}
	psps, err := q.ListPSPsForMerchant(ctx, card.MerchantID)
	if err != nil {
		return nil, err
	}
	var out []uuid.UUID
	for _, psp := range psps {
		if reaches(vault, custodian, psp) {
			out = append(out, psp.ID)
		}
	}
	return out, nil
}

// MayCharge refuses, with ErrPSPCannotCharge, a charge of card through a PSP
// Chargers does not name.
func MayCharge(ctx context.Context, q *gen.Queries, card gen.BillingPaymentMethod, psp uuid.UUID) error {
	if card.PspID != nil {
		if *card.PspID != psp {
			return fmt.Errorf("%w: card %s is in PSP %s's own vault, not %s's", ErrPSPCannotCharge, card.ID, *card.PspID, psp)
		}
		return nil
	}
	vault, custodian, err := neutralVault(ctx, q, card)
	if err != nil {
		return err
	}
	row, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: card.MerchantID, ID: psp})
	if err != nil || !reaches(vault, custodian, row) {
		return fmt.Errorf("%w: card %s's %s vault is not reached by PSP %s", ErrPSPCannotCharge, card.ID, card.Custodian, psp)
	}
	return nil
}

// MayChargeCard is MayCharge for a card already read.
func MayChargeCard(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, card *models.PaymentMethod, psp uuid.UUID) error {
	return MayCharge(ctx, q, gen.BillingPaymentMethod{ID: card.ID, MerchantID: merchantID, PspID: card.PspID, Custodian: card.Custodian, CustodianID: card.CustodianID}, psp)
}

func neutralVault(ctx context.Context, q *gen.Queries, card gen.BillingPaymentMethod) (gen.BillingCustodian, custodians.Custodian, error) {
	custodian, ok := custodians.Of(card.Custodian)
	if !ok || custodian.Bound() {
		return gen.BillingCustodian{}, nil, fmt.Errorf("%w: card %s names no PSP and no neutral vault", ErrPSPCannotCharge, card.ID)
	}
	vault, err := q.GetCustodian(ctx, gen.GetCustodianParams{MerchantID: card.MerchantID, ID: card.CustodianID})
	if err != nil {
		return gen.BillingCustodian{}, nil, err
	}
	return vault, custodian, nil
}

func reaches(vault gen.BillingCustodian, custodian custodians.Custodian, psp gen.BillingPsp) bool {
	return vault.Environment != nil && custodian.Reaches(models.Rail(psp.Rail)) && config.EnvironmentClass(psp.Rail, psp.Environment) == *vault.Environment
}

// RoutePSP picks the PSP a charge on method goes through when no obligation
// names one: the PSP whose own vault holds it, else the one live PSP of its
// rail that names its vault for new cards.
func RoutePSP(ctx context.Context, custody *merchants.Service, method gen.BillingPaymentMethod) (uuid.UUID, error) {
	return route(ctx, custody, method.MerchantID, method.Rail, method.PspID, method.CustodianID)
}

// RouteCard is RoutePSP for a card already read.
func RouteCard(ctx context.Context, custody *merchants.Service, merchantID uuid.UUID, card *models.PaymentMethod) (uuid.UUID, error) {
	return route(ctx, custody, merchantID, string(card.Rail), card.PspID, card.CustodianID)
}

func route(ctx context.Context, custody *merchants.Service, merchantID uuid.UUID, rail string, pspID *uuid.UUID, custodianID uuid.UUID) (uuid.UUID, error) {
	if pspID != nil {
		return *pspID, nil
	}
	if custody == nil {
		return uuid.Nil, ErrNoRoute
	}
	psps, err := custody.CustodianRoutePSPs(ctx, billing.MerchantID(merchantID), rail, custodianID)
	if err != nil {
		return uuid.Nil, err
	}
	if len(psps) != 1 {
		return uuid.Nil, ErrNoRoute
	}
	return psps[0], nil
}

// Proxied reports a kind whose card reaches the gateway through a neutral
// vault's proxy, so the gateway holds no vault for it.
func Proxied(kind string) bool {
	c, ok := custodians.Of(kind)
	return ok && !c.Bound()
}

// PSPVaultInstrument freezes a new card the charge through psp stores in that
// PSP's own vault.
func PSPVaultInstrument(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID) (FrozenInstrument, error) {
	vault, err := q.GetPSPVault(ctx, gen.GetPSPVaultParams{MerchantID: merchantID, PspID: psp})
	if err != nil {
		return FrozenInstrument{}, fmt.Errorf("PSP %s has no card vault: %w", psp, err)
	}
	return FrozenInstrument{PSPID: psp, Custodian: vault.Kind, CustodianID: vault.ID}, nil
}
