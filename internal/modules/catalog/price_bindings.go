package catalog

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/catalogrev"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/parking"
)

// UpdatePSPLinks resolves input labels once and atomically replaces normalized
// bindings. A captured psp_id is authoritative through a label rename/archive.
func (s *PriceService) UpdatePSPLinks(ctx context.Context, priceID uuid.UUID, links map[string]map[string]string) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		locked, err := q.LockPriceForBindingUpdate(ctx, gen.LockPriceForBindingUpdateParams{MerchantID: mid.UUID(), PriceID: priceID})
		if err != nil {
			return err
		}
		// Each link removed or written advances the price's key.
		written, err := q.DeletePricePSPBindings(ctx, gen.DeletePricePSPBindingsParams{MerchantID: mid.UUID(), PriceID: priceID})
		if err != nil {
			return err
		}
		seen := map[uuid.UUID]bool{}
		var bound []boundRef
		for key, values := range links {
			cfg := make(map[string]string, len(values))
			for k, value := range values {
				cfg[k] = value
			}
			var pspID *uuid.UUID
			if raw := strings.TrimSpace(cfg[models.RailKeyPSPID]); raw != "" {
				id, err := uuid.Parse(raw)
				if err != nil || id == uuid.Nil {
					return fmt.Errorf("invalid PSP identity for price binding %q", key)
				}
				pspID = &id
			} else if id, err := uuid.Parse(key); err == nil {
				pspID = &id
			}
			rail := strings.TrimSpace(cfg[models.RailKeyRail])
			if rail == "" {
				return fmt.Errorf("price binding %q requires rail", key)
			}
			accounts, err := q.ResolvePriceBindingPSP(ctx, gen.ResolvePriceBindingPSPParams{MerchantID: mid.UUID(), Rail: rail, PspKey: key, PspID: pspID})
			if err != nil {
				return fmt.Errorf("resolve price binding %q: %w", key, err)
			}
			if len(accounts) != 1 {
				return fmt.Errorf("price binding %q must resolve exactly one PSP account, got %d; provide psp_id", key, len(accounts))
			}
			account := accounts[0]
			if seen[account.ID] {
				return fmt.Errorf("duplicate price binding for PSP %s", account.ID)
			}
			seen[account.ID] = true
			pop := func(key string) *string {
				value := strings.TrimSpace(cfg[key])
				delete(cfg, key)
				if value == "" {
					return nil
				}
				return &value
			}
			params := gen.InsertPricePSPBindingParams{MerchantID: mid.UUID(), PriceID: priceID, PspID: account.ID,
				PlanID: pop(models.RailKeyPlanID), PriceRef: pop(models.RailKeyStripePriceID),
				RecurringBillingOptionID: pop(models.RailKeyCCBillRecurringBillingOption), PlanPda: pop("plan_pda"), FlexID: pop(models.RailKeyCCBillFlexID)}
			delete(cfg, models.RailKeyPSPID)
			delete(cfg, models.RailKeyRail)
			params.Configuration, err = models.ToJSONB(cfg)
			if err != nil {
				return err
			}
			if err := checkBinding(ctx, q, params); err != nil {
				return fmt.Errorf("store price binding %q: %w", key, err)
			}
			n, err := q.InsertPricePSPBinding(ctx, params)
			if err != nil {
				return fmt.Errorf("store price binding %q: %w", key, err)
			}
			written += n
			for _, ref := range []*string{params.PriceRef, params.PlanID} {
				if ref != nil {
					bound = append(bound, boundRef{account.ID, *ref})
				}
			}
		}
		if written > 0 {
			steps := make([]catalogrev.PriceKey, written)
			for i := range steps {
				steps[i] = catalogrev.PriceKey{ProductID: locked.ProductID, Key: locked.Key}
			}
			if err := catalogrev.StepPriceKeys(ctx, q, mid.UUID(), steps); err != nil {
				return err
			}
			if err := catalogrev.Authored(ctx, q, mid.UUID()); err != nil {
				return err
			}
		}
		// The subscriptions parked on a ref this binds converge again; the
		// finding resolves with the mapping. Sorted: one lock order.
		slices.SortFunc(bound, func(a, b boundRef) int {
			return cmp.Or(bytes.Compare(a.psp[:], b.psp[:]), strings.Compare(a.ref, b.ref))
		})
		txdb := s.db.NewWithPgxTx(tx)
		for _, b := range bound {
			if _, err := parking.Wake(ctx, txdb, b.psp, billing.ParkPriceUnmapped, b.ref); err != nil {
				return err
			}
			if _, err := parking.SyncPriceFinding(ctx, q, mid.UUID(), b.psp, b.ref, false); err != nil {
				return err
			}
		}
		return nil
	})
}

type boundRef struct {
	psp uuid.UUID
	ref string
}

// checkBinding refuses a PSP link its price cannot take: our prices link only
// published Solana plans, a provider's price links its one provider's object,
// named as that rail names it.
func checkBinding(ctx context.Context, q *gen.Queries, b gen.InsertPricePSPBindingParams) error {
	basis, err := q.GetPriceBindingBasis(ctx, gen.GetPriceBindingBasisParams{MerchantID: b.MerchantID, PriceID: b.PriceID, PspID: b.PspID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // no price: the insert writes nothing
	}
	if err != nil {
		return err
	}
	rail := ""
	if basis.BindingRail != nil {
		rail = *basis.BindingRail
	}
	providerRail := rail == "nmi" || rail == "stripe" || rail == "ccbill"
	set := func(v *string) bool { return v != nil }
	switch {
	case basis.ProviderOwned != providerRail || basis.BindingRail == nil:
		return fmt.Errorf("price %s cannot bind a %s object: our prices bind only Solana plans, provider prices only their provider's object", b.PriceID, rail)
	case basis.ProviderOwned && basis.BoundElsewhere:
		return fmt.Errorf("provider price %s binds one PSP", b.PriceID)
	case basis.ProviderOwned && (set(b.PlanPda) ||
		rail == "nmi" && (!set(b.PlanID) || set(b.PriceRef) || set(b.FlexID) || set(b.RecurringBillingOptionID)) ||
		rail == "stripe" && (!set(b.PriceRef) || set(b.PlanID) || set(b.FlexID) || set(b.RecurringBillingOptionID)) ||
		rail == "ccbill" && (set(b.PlanID) || set(b.PriceRef) || !set(b.FlexID) && !set(b.RecurringBillingOptionID))):
		return fmt.Errorf("provider price %s must name its provider object on %s", b.PriceID, rail)
	case !basis.ProviderOwned && (set(b.PriceRef) || set(b.FlexID) || set(b.RecurringBillingOptionID) || set(b.PlanID) && !set(b.PlanPda)):
		return fmt.Errorf("our price %s binds only a published Solana plan", b.PriceID)
	}
	return nil
}
