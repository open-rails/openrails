package payments

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ErrPSPCannotCharge refuses a charge through a PSP the card's record does not
// let charge it, before any provider call: a card in a PSP's own vault is
// charged by that PSP alone.
var ErrPSPCannotCharge = apperr.New(http.StatusConflict, billing.CodePaymentMethodPSPMismatch, "the card's vault does not let this PSP charge it; add the card on this PSP")

// ErrNoRoute: no single live PSP of the card's rail reaches the custodian
// holding it.
var ErrNoRoute = errors.New("no single PSP can charge this card")

// MayCharge answers from card's record whether psp may charge it: the PSP
// whose own vault holds it alone, else any PSP of the merchant, archived or
// not, on a rail its neutral vault reaches and in the vault's money class.
// Routing, renewals, dunning, retries and card moves ask it; any other PSP is
// refused with ErrPSPCannotCharge, a failed read is returned as it is.
func MayCharge(ctx context.Context, q *gen.Queries, card gen.BillingPaymentMethod, psp uuid.UUID) error {
	if card.PspID != nil {
		if *card.PspID != psp {
			return fmt.Errorf("%w: card %s is in PSP %s's own vault, not %s's", ErrPSPCannotCharge, card.ID, *card.PspID, psp)
		}
		return nil
	}
	vault, custodian, err := loadNeutralVault(ctx, q, card)
	if err != nil {
		return err
	}
	row, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: card.MerchantID, ID: psp})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err != nil || !reaches(vault, custodian, row) {
		return fmt.Errorf("%w: card %s's %s vault is not reached by PSP %s", ErrPSPCannotCharge, card.ID, card.Custodian, psp)
	}
	return nil
}

// MayChargeCard is MayCharge for a card already read.
func MayChargeCard(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, card *models.PaymentMethod, psp uuid.UUID) error {
	return MayCharge(ctx, q, gen.BillingPaymentMethod{ID: card.ID, MerchantID: merchantID, PspID: card.PspID, Custodian: card.Custodian, CardVaultID: card.CustodianID}, psp)
}

func loadNeutralVault(ctx context.Context, q *gen.Queries, card gen.BillingPaymentMethod) (gen.BillingCardVault, custodians.Custodian, error) {
	custodian, ok := custodians.Of(card.Custodian)
	if !ok || custodian.Bound() {
		return gen.BillingCardVault{}, nil, fmt.Errorf("%w: card %s names no PSP and no neutral vault", ErrPSPCannotCharge, card.ID)
	}
	vault, err := q.GetCustodian(ctx, gen.GetCustodianParams{MerchantID: card.MerchantID, ID: card.CardVaultID})
	if err != nil {
		return gen.BillingCardVault{}, nil, err
	}
	return vault, custodian, nil
}

func reaches(vault gen.BillingCardVault, custodian custodians.Custodian, psp gen.BillingPsp) bool {
	return vault.Environment != nil && custodian.Reaches(models.Rail(psp.Rail)) && config.EnvironmentClass(psp.Rail, psp.Environment) == *vault.Environment
}

// CardCustody resolves the live PSPs on a rail that reach a neutral custodian.
type CardCustody interface {
	CustodianRoutePSPs(ctx context.Context, id billing.MerchantID, rail string, custodianID uuid.UUID) ([]uuid.UUID, error)
}

// RoutePSP picks the PSP a charge on method goes through when no obligation
// names one: the PSP whose own vault holds it, else the one live PSP of its
// rail that names its vault for new cards.
func RoutePSP(ctx context.Context, custody CardCustody, method gen.BillingPaymentMethod) (uuid.UUID, error) {
	return route(ctx, custody, method.MerchantID, method.Rail, method.PspID, method.CardVaultID)
}

// RoutePSPCandidates returns all live PSPs that can charge method in priority
// order: the card's bound PSP for native vaults, or all live PSPs reaching its
// neutral vault (starting with the card's original rail, then other reachable
// card rails).
func RoutePSPCandidates(ctx context.Context, custody CardCustody, method gen.BillingPaymentMethod) ([]uuid.UUID, error) {
	if method.PspID != nil {
		return []uuid.UUID{*method.PspID}, nil
	}
	if custody == nil {
		return nil, ErrNoRoute
	}
	custodian, ok := custodians.Of(method.Custodian)
	if !ok || custodian.Bound() {
		return nil, ErrNoRoute
	}
	railsOrder := []string{method.Rail}
	for _, r := range []models.Rail{models.RailNMI, models.RailStripe} {
		rs := string(r)
		if rs != method.Rail && custodian.Reaches(r) {
			railsOrder = append(railsOrder, rs)
		}
	}
	seen := make(map[uuid.UUID]bool)
	var out []uuid.UUID
	mid := billing.MerchantID(method.MerchantID)
	for _, rail := range railsOrder {
		psps, err := custody.CustodianRoutePSPs(ctx, mid, rail, method.CardVaultID)
		if err != nil {
			return nil, err
		}
		for _, id := range psps {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	if len(out) == 0 {
		return nil, ErrNoRoute
	}
	return out, nil
}

// RouteCard is RoutePSP for a card already read.
func RouteCard(ctx context.Context, custody CardCustody, merchantID uuid.UUID, card *models.PaymentMethod) (uuid.UUID, error) {
	return route(ctx, custody, merchantID, string(card.Rail), card.PspID, card.CustodianID)
}

func route(ctx context.Context, custody CardCustody, merchantID uuid.UUID, rail string, pspID *uuid.UUID, custodianID uuid.UUID) (uuid.UUID, error) {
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
