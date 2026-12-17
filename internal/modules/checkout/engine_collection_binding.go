package checkout

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/rails"
)

// engineCustodianID is the vault an engine collection is addressed to: a
// neutral vault, whose proxy carries the charge; none for a PSP's own.
func engineCustodianID(method gen.BillingPaymentMethod) uuid.UUID {
	if method.PspID != nil {
		return uuid.Nil
	}
	return method.CardVaultID
}

// engineCollectionBinding checks psp, the account the charge goes through,
// against the card and freezes a custodian card's binding.
func engineCollectionBinding(ctx context.Context, reg *custodians.Registry, q *gen.Queries, custody *merchants.Service, method gen.BillingPaymentMethod, psp uuid.UUID, deployment string) (custodians.FrozenBinding, error) {
	if err := payments.MayCharge(ctx, q, method, psp); err != nil {
		return nil, err
	}
	account, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: method.MerchantID, ID: psp})
	if err != nil {
		return nil, err
	}
	custodian, ok := custodians.Of(method.Custodian)
	if (!ok || custodian.Bound()) && account.Rail != method.Rail {
		return nil, errors.New("engine account is mismatched")
	}
	binding, err := payments.FreezeCustodianBinding(ctx, reg, q, custody, method, psp, deployment)
	if err != nil {
		return nil, err
	}
	if err := payments.ValidateEngineInstrumentWith(reg, account.Rail, payments.FreezeInstrument(method, psp), binding); err != nil {
		return nil, err
	}
	return binding, nil
}

func prepareEngineNMICharge(ctx context.Context, resolver *MerchantCollectionAdapterBuilder, method gen.BillingPaymentMethod, psp uuid.UUID, binding custodians.FrozenBinding) (rails.RecurringCharger, error) {
	if resolver == nil {
		return nil, errors.New("engine NMI collection is unavailable")
	}
	if err := payments.MayCharge(ctx, resolver.DB.Gen(ctx), method, psp); err != nil {
		return nil, err
	}
	custodian, ok := resolver.custodiansRegistry().Lookup(method.Custodian)
	if !ok || !custodian.Reaches(models.RailNMI) {
		return nil, errors.New("engine NMI custody unsupported")
	}
	if !custodian.Bound() {
		return resolver.ResolveCustodianProxyCharge(ctx, method, psp, binding)
	}
	if method.Custodian != models.CustodianNMI {
		return nil, errors.New("engine NMI custody unsupported")
	}
	engine, ok := rails.As[rails.RecurringEngineAdapter](resolver.Rails, models.RailNMI)
	if !ok {
		return nil, errors.New("engine NMI account unavailable")
	}
	target := rails.PSPTarget{
		MerchantID: billing.MerchantID(method.MerchantID),
		ID:         psp,
		Rail:       models.RailNMI,
	}
	return engine.PrepareRecurringCharge(ctx, target, models.DerefStr(method.RailCustomerRef), models.DerefStr(method.RailMethodRef))
}
